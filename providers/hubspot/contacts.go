package hubspot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	contactsPath = "/crm/objects/2026-09/contacts"
	// pageSize is what one batch read takes when it asks for the history of a property.
	pageSize = 50

	optOutProperty   = "hs_email_optout"
	modifiedProperty = "lastmodifieddate"
	// maxValueLength leaves a page of long texts within what one answer of the executor carries.
	maxValueLength = 1024
)

var (
	// contactProperties are HubSpot's own properties every read asks for.
	contactProperties = []string{"email", "phone", "mobilephone", "firstname", "lastname", "hs_language", optOutProperty}
	// ownFields are HubSpot's own properties imported beside the account's custom ones.
	ownFields = []property{{Name: "lifecyclestage", Type: "enumeration"}, {Name: "hubspot_owner_id", Type: "enumeration"}}

	propertyName    = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,40}$`)
	phoneSeparators = strings.NewReplacer(" ", "", "\u00a0", "", "-", "", "(", "", ")", "", ".", "")
	phoneNumber     = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
)

type property struct {
	Name, Type     string
	HubspotDefined bool
}

type paging struct {
	Next struct{ After string }
}

type contactList struct {
	Results []contact
	Paging  paging
}

type contact struct {
	ID                    string
	Properties            map[string]*string
	PropertiesWithHistory map[string][]struct {
		Value     string
		Timestamp time.Time
	}
}

func (c contact) text(name string) string {
	if value := c.Properties[name]; value != nil {
		return *value
	}
	return ""
}

func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	key := req.GetCredentials()[keySetting]
	if key == "" {
		return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS}, nil
	}
	out := &v1.ReadImportPageResponse{}
	var ids []string
	var issue v1.CheckIssue
	var err error
	if window := req.GetWindow(); window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		ids, issue, err = a.changedContacts(ctx, key, window, req.GetCheckpoint(), out)
	} else {
		ids, issue, err = a.allContacts(ctx, key, req.GetCheckpoint(), out)
	}
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	if len(ids) == 0 {
		return out, nil
	}
	fields, issue, err := a.importedFields(ctx, key)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	contacts, issue, err := a.readContacts(ctx, key, ids, fields)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	subscriptions, issue, err := a.subscriptions(ctx, key, strings.TrimSpace(req.GetParameters()[subscriptionType]), contacts)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	for i, row := range contacts {
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
			ExternalId: row.ID, Email: row.text("email"), Phone: row.phone(),
			FirstName: row.text("firstname"), LastName: row.text("lastname"), Locale: row.text("hs_language"),
			Properties: row.fields(fields), EmailSubscription: subscriptions[i],
		}}})
	}
	return out, nil
}

// allContacts lists a page of the account's contacts in the order of their ids.
func (a *Adapter) allContacts(ctx context.Context, key string, checkpoint []byte, out *v1.ReadImportPageResponse) ([]string, v1.CheckIssue, error) {
	query := url.Values{"limit": {strconv.Itoa(pageSize)}}
	if len(checkpoint) != 0 {
		query.Set("after", string(checkpoint))
	}
	var page contactList
	issue, err := a.read(ctx, key, http.MethodGet, contactsPath+"?"+query.Encode(), nil, &page)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return nil, issue, err
	}
	next := page.Paging.Next.After
	if next != "" && next == string(checkpoint) {
		return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
	}
	out.Checkpoint, out.Complete = []byte(next), next == ""
	return page.ids(), v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

func (l contactList) ids() []string {
	ids := make([]string, 0, len(l.Results))
	for _, row := range l.Results {
		ids = append(ids, row.ID)
	}
	return ids
}

// changePosition is where a read of changes goes on: from the moment of the last contact read. After
// pages through contacts changed at that one moment. Paging by offset alone would skip a contact
// whenever one read before it changes again and leaves the period, and ends at 10,000 contacts.
type changePosition struct {
	From  int64  `json:"from"`
	After string `json:"after,omitempty"`
}

type searchFilter struct {
	PropertyName string `json:"propertyName"`
	Operator     string `json:"operator"`
	Value        string `json:"value"`
}

type searchRequest struct {
	FilterGroups []searchFilters `json:"filterGroups"`
	Sorts        []searchSort    `json:"sorts"`
	Properties   []string        `json:"properties"`
	Limit        int             `json:"limit"`
	After        string          `json:"after,omitempty"`
}

type searchFilters struct {
	Filters []searchFilter `json:"filters"`
}

type searchSort struct {
	PropertyName string `json:"propertyName"`
	Direction    string `json:"direction"`
}

// changedContacts lists a page of the contacts last changed in the window's period, oldest first.
func (a *Adapter) changedContacts(ctx context.Context, key string, window *v1.ImportReadWindow, checkpoint []byte, out *v1.ReadImportPageResponse) ([]string, v1.CheckIssue, error) {
	from, fromErr := time.Parse(time.RFC3339Nano, window.GetUpdatedFrom())
	until, untilErr := time.Parse(time.RFC3339Nano, window.GetUpdatedUntil())
	if fromErr != nil || untilErr != nil || !from.Before(until) {
		return nil, v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED, nil
	}
	position := changePosition{From: from.UnixMilli()}
	if len(checkpoint) != 0 && json.Unmarshal(checkpoint, &position) != nil {
		return nil, v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED, nil
	}
	var page contactList
	issue, err := a.read(ctx, key, http.MethodPost, contactsPath+"/search", searchRequest{
		FilterGroups: []searchFilters{{Filters: []searchFilter{
			{PropertyName: modifiedProperty, Operator: "GTE", Value: strconv.FormatInt(position.From, 10)},
			{PropertyName: modifiedProperty, Operator: "LT", Value: strconv.FormatInt(until.UnixMilli(), 10)},
		}}},
		Sorts:      []searchSort{{PropertyName: modifiedProperty, Direction: "ASCENDING"}},
		Properties: []string{modifiedProperty}, Limit: pageSize, After: position.After,
	}, &page)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return nil, issue, err
	}
	next := page.Paging.Next.After
	if next == "" || len(page.Results) == 0 {
		out.Complete = true
		return page.ids(), v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	}
	last, err := time.Parse(time.RFC3339Nano, page.Results[len(page.Results)-1].text(modifiedProperty))
	if err != nil || last.UnixMilli() < position.From || next == position.After {
		return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
	}
	following := changePosition{From: last.UnixMilli()}
	if following.From == position.From {
		following.After = next
	}
	out.Checkpoint, err = json.Marshal(following)
	return page.ids(), v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, err
}

// importedFields are the properties imported as custom fields: the account's own and ownFields.
// HubSpot leaves sensitive properties out unless they are asked for.
func (a *Adapter) importedFields(ctx context.Context, key string) ([]property, v1.CheckIssue, error) {
	var definitions struct{ Results []property }
	issue, err := a.read(ctx, key, http.MethodGet, "/crm/properties/2026-09/contacts", nil, &definitions)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return nil, issue, err
	}
	fields := ownFields[:len(ownFields):len(ownFields)]
	for _, definition := range definitions.Results {
		if !definition.HubspotDefined && propertyName.MatchString(definition.Name) {
			fields = append(fields, definition)
		}
	}
	return fields, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

func (a *Adapter) readContacts(ctx context.Context, key string, ids []string, fields []property) ([]contact, v1.CheckIssue, error) {
	type input struct {
		ID string `json:"id"`
	}
	request := struct {
		Inputs                []input  `json:"inputs"`
		Properties            []string `json:"properties"`
		PropertiesWithHistory []string `json:"propertiesWithHistory"`
	}{Properties: append([]string(nil), contactProperties...), PropertiesWithHistory: []string{optOutProperty}}
	for _, id := range ids {
		if id == "" {
			return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
		}
		request.Inputs = append(request.Inputs, input{id})
	}
	for _, field := range fields {
		request.Properties = append(request.Properties, field.Name)
	}
	var page contactList
	issue, err := a.read(ctx, key, http.MethodPost, contactsPath+"/batch/read", request, &page)
	return page.Results, issue, err
}

// phone is the contact's number in international format. People type a CRM's numbers by hand, and a
// caller refuses a whole customer for a number it cannot read, so such a number is left out.
func (c contact) phone() string {
	for _, name := range []string{"phone", "mobilephone"} {
		if number := phoneSeparators.Replace(c.text(name)); phoneNumber.MatchString(number) {
			return number
		}
	}
	return ""
}

func (c contact) fields(definitions []property) map[string]*structpb.Value {
	values := make(map[string]*structpb.Value)
	for _, definition := range definitions {
		if value := definition.value(c.text(definition.Name)); value != nil {
			values["custom."+definition.Name] = value
		}
	}
	return values
}

func (p property) value(raw string) *structpb.Value {
	if raw == "" || len(raw) > maxValueLength {
		return nil
	}
	switch p.Type {
	case "string", "enumeration", "date", "datetime", "phone_number":
		return structpb.NewStringValue(raw)
	case "number":
		if number, err := strconv.ParseFloat(raw, 64); err == nil {
			return structpb.NewNumberValue(number)
		}
	case "bool":
		if flag, err := strconv.ParseBool(raw); err == nil {
			return structpb.NewBoolValue(flag)
		}
	}
	return nil
}
