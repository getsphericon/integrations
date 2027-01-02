package hubspot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"github.com/samber/lo"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	contactsPath = "/crm/objects/2026-09/contacts"
	// pageSize keeps a page within one call of the executor: its time, when each contact's subscription
	// is read on its own, and its size, with long texts in many fields.
	pageSize = 25

	optOutProperty   = "hs_email_optout"
	modifiedProperty = "lastmodifieddate"
	// maxValueLength leaves out a text that is a note and not a field to select people by.
	maxValueLength = 1024
)

var (
	// contactProperties are HubSpot's own properties every read asks for.
	contactProperties = []string{"email", "phone", "mobilephone", "firstname", "lastname", "hs_language", optOutProperty}
	// ownFields are HubSpot's own properties imported beside the account's custom ones.
	ownFields = []property{{Name: "lifecyclestage", Type: "enumeration"}, {Name: "hubspot_owner_id", Type: "enumeration"}}

	propertyName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,40}$`)
)

type property struct {
	Name, Type     string
	HubspotDefined bool
}

type paging struct {
	Next struct{ After string }
}

type recordList struct {
	Results []record `exchange:"required"`
	Paging  paging
	// Errors are those of a batch read, which can succeed for some of its records.
	Errors []batchError
}

type batchError struct{ Category string }

// unread is why a batch read has to be made again, nil when all it could not read is gone.
func unread(errors []batchError) *v1.Issue {
	if slices.ContainsFunc(errors, func(one batchError) bool { return one.Category != "OBJECT_NOT_FOUND" }) {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
	return nil
}

type record struct {
	ID                    string
	Properties            map[string]*string
	PropertiesWithHistory map[string][]version
}

// version is a value a property had, and when it got it.
type version struct {
	Value     string
	Timestamp time.Time
}

func (c record) text(name string) string {
	if value := c.Properties[name]; value != nil {
		return *value
	}
	return ""
}

func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	key := req.GetAccount().GetCredentials().GetValues()[keySetting]
	if key == "" {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	if req.GetStreamId() == dealsStream {
		return a.readDeals(ctx, key, req)
	}
	out := &v1.ReadImportPageResponse{}
	ids, issue, err := a.page(ctx, key, contactRecords, req.GetWindow(), req.GetCheckpoint(), out)
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	if len(ids) == 0 {
		return out, nil
	}
	fields, issue, err := a.importedFields(ctx, key)
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	contacts, issue, err := a.readContacts(ctx, key, ids, fields)
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	subscriptions, issue, err := a.subscriptions(ctx, key, strings.TrimSpace(req.GetParameters()[subscriptionType]), contacts)
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	for i, row := range contacts {
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
			ExternalId: row.ID, Email: row.text("email"), Phone: phonenumber.Pick(row.text("phone"), row.text("mobilephone")),
			FirstName: row.text("firstname"), LastName: row.text("lastname"), Locale: row.text("hs_language"),
			Properties: row.fields(fields), EmailSubscription: subscriptions[i],
		}}})
	}
	return out, nil
}

// records are a kind of object the account is read by: where it is listed, and the property that keeps when a
// record was last changed.
type records struct {
	path, modified string
}

var contactRecords = records{contactsPath, modifiedProperty}

// page lists the ids of the next records: those changed in the window's period, or all of them.
func (a *Adapter) page(ctx context.Context, key string, of records, window *v1.ImportReadWindow, checkpoint []byte, out *v1.ReadImportPageResponse) ([]string, *v1.Issue, error) {
	if window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		return a.changed(ctx, key, of, window, checkpoint, out)
	}
	return a.all(ctx, key, of, checkpoint, out)
}

// all lists a page of the records in the order of their ids.
func (a *Adapter) all(ctx context.Context, key string, of records, checkpoint []byte, out *v1.ReadImportPageResponse) ([]string, *v1.Issue, error) {
	query := url.Values{"limit": {strconv.Itoa(pageSize)}}
	if len(checkpoint) != 0 {
		query.Set("after", string(checkpoint))
	}
	var page recordList
	answer, err := a.call(ctx, key, http.MethodGet, of.path+"?"+query.Encode(), nil, &page)
	if err != nil || answer.Issue != nil {
		return nil, answer.Issue, err
	}
	next := page.Paging.Next.After
	if next != "" && next == string(checkpoint) {
		return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
	}
	out.Checkpoint, out.Complete = []byte(next), next == ""
	return page.ids(), nil, nil
}

func (l recordList) ids() []string {
	return lo.Map(l.Results, func(row record, _ int) string { return row.ID })
}

// changePosition is where a read of changes goes on: from the moment of the last record read. After
// pages through records changed at that one moment. Paging by offset alone would skip a record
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

// changed lists a page of the records last changed in the window's period, oldest first.
func (a *Adapter) changed(ctx context.Context, key string, of records, window *v1.ImportReadWindow, checkpoint []byte, out *v1.ReadImportPageResponse) ([]string, *v1.Issue, error) {
	from, fromErr := time.Parse(time.RFC3339Nano, window.GetUpdatedFrom())
	until, untilErr := time.Parse(time.RFC3339Nano, window.GetUpdatedUntil())
	if fromErr != nil || untilErr != nil || !from.Before(until) {
		return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}, nil
	}
	position := changePosition{From: from.UnixMilli()}
	if len(checkpoint) != 0 && json.Unmarshal(checkpoint, &position) != nil {
		return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}, nil
	}
	var page recordList
	answer, err := a.call(ctx, key, http.MethodPost, of.path+"/search", searchRequest{
		FilterGroups: []searchFilters{{Filters: []searchFilter{
			{PropertyName: of.modified, Operator: "GTE", Value: strconv.FormatInt(position.From, 10)},
			{PropertyName: of.modified, Operator: "LT", Value: strconv.FormatInt(until.UnixMilli(), 10)},
		}}},
		Sorts:      []searchSort{{PropertyName: of.modified, Direction: "ASCENDING"}},
		Properties: []string{of.modified}, Limit: pageSize, After: position.After,
	}, &page)
	if err != nil || answer.Issue != nil {
		return nil, answer.Issue, err
	}
	next := page.Paging.Next.After
	if next == "" {
		out.Complete = true
		return page.ids(), nil, nil
	}
	if len(page.Results) == 0 {
		if next == position.After {
			return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
		}
		out.Checkpoint, err = json.Marshal(changePosition{From: position.From, After: next})
		return nil, nil, err
	}
	last, err := time.Parse(time.RFC3339Nano, page.Results[len(page.Results)-1].text(of.modified))
	if err != nil || last.UnixMilli() < position.From || !last.Before(until) || next == position.After {
		return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
	}
	following := changePosition{From: last.UnixMilli()}
	if following.From == position.From {
		following.After = next
	}
	out.Checkpoint, err = json.Marshal(following)
	return page.ids(), nil, err
}

// importedFields are the properties imported as custom fields: the account's own and ownFields.
// HubSpot leaves sensitive properties out unless they are asked for.
func (a *Adapter) importedFields(ctx context.Context, key string) ([]property, *v1.Issue, error) {
	var definitions struct {
		Results []property `exchange:"required"`
	}
	answer, err := a.call(ctx, key, http.MethodGet, "/crm/properties/2026-09/contacts", nil, &definitions)
	if err != nil || answer.Issue != nil {
		return nil, answer.Issue, err
	}
	fields := append(ownFields[:len(ownFields):len(ownFields)], lo.Filter(definitions.Results, func(definition property, _ int) bool {
		return !definition.HubspotDefined && propertyName.MatchString(definition.Name)
	})...)
	return fields, nil, nil
}

func (a *Adapter) readContacts(ctx context.Context, key string, ids []string, fields []property) ([]record, *v1.Issue, error) {
	properties := slices.Concat(contactProperties, lo.Map(fields, func(field property, _ int) string { return field.Name }))
	return a.batch(ctx, key, contactsPath, ids, properties, []string{optOutProperty})
}

type input struct {
	ID string `json:"id"`
	// After goes on with the associations of the record.
	After string `json:"after,omitempty"`
}

type batchRequest struct {
	Inputs                []input  `json:"inputs"`
	Properties            []string `json:"properties,omitempty"`
	PropertiesWithHistory []string `json:"propertiesWithHistory,omitempty"`
}

func inputs(ids []string) batchRequest {
	return batchRequest{Inputs: lo.Map(ids, func(id string, _ int) input { return input{ID: id} })}
}

// batch reads the records of the ids with their properties.
func (a *Adapter) batch(ctx context.Context, key, path string, ids, properties, history []string) ([]record, *v1.Issue, error) {
	if slices.Contains(ids, "") {
		return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
	}
	request := inputs(ids)
	request.Properties, request.PropertiesWithHistory = properties, history
	var page recordList
	answer, err := a.call(ctx, key, http.MethodPost, path+"/batch/read", request, &page)
	if err != nil || answer.Issue != nil {
		return nil, answer.Issue, err
	}
	return page.Results, unread(page.Errors), nil
}

func (c record) fields(definitions []property) map[string]*structpb.Value {
	return lo.FilterSliceToMap(definitions, func(definition property) (string, *structpb.Value, bool) {
		value := definition.value(c.text(definition.Name))
		return "custom." + definition.Name, value, value != nil
	})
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
