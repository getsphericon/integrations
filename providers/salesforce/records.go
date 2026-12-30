package salesforce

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
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	pageSize       = 100
	maxValueLength = 512
	// maxPageBytes ends a page of records with many filled fields within one answer of the executor.
	maxPageBytes = 3 << 19
	// lateChanges is how far before a period its read of people starts. Salesforce stamps a change before it is
	// committed, so a long transaction shows it only after the period it belongs to was read.
	lateChanges = 10 * time.Minute

	modifiedField = "SystemModstamp"
	optOutField   = "HasOptedOutOfEmail"
	momentLayout  = "2006-01-02T15:04:05.000Z"
	// answeredLayout is how Salesforce writes a moment in its answers.
	answeredLayout = "2006-01-02T15:04:05.000-0700"
)

// object is a kind of record people are kept in. A converted lead goes on as a contact, so it is not
// read as a lead.
type object struct {
	stream, title, name, where string
	fields                     []string
	// columns are what a page's query selects beside the id and the time of the last change.
	columns []string
	// late is how far before a period its read starts, since Salesforce stamps a change before it is committed.
	late time.Duration
}

var (
	objects = []object{
		{stream: "contacts", title: "Contacts", name: "Contact", late: lateChanges, fields: []string{"Title", "Department", "LeadSource", "OwnerId", "AccountId"}},
		{stream: "leads", title: "Leads", name: "Lead", late: lateChanges, where: "IsConverted = false", fields: []string{"Title", "Company", "Industry", "Status", "LeadSource", "OwnerId"}},
	}

	recordID     = regexp.MustCompile(`^[a-zA-Z0-9]{15,18}$`)
	propertyName = regexp.MustCompile(`^[a-zA-Z0-9_]{1,40}$`)
	// readableTypes are the types of the custom fields that hold one plain value.
	readableTypes = []string{"string", "picklist", "multipicklist", "textarea", "email", "phone", "url", "date", "datetime", "boolean", "int", "double", "currency", "percent"}
)

type record map[string]any

func (r record) text(name string) string {
	value, _ := r[name].(string)
	return value
}

// position is the last record read. Records are read in the order of the moment they changed and of
// their ids, so a record that changes during the read moves to the end and hides no other.
type position struct {
	At string `json:"at,omitempty"`
	ID string `json:"id"`
	// Partial is the opportunity after it of whose history a page held only the first Told changes.
	Partial string `json:"partial,omitempty"`
	Told    int    `json:"told,omitempty"`
}

type field struct {
	Name, Type         string
	Length             int
	Custom, Calculated bool
	DefaultValue       any
}

// imported tells whether the field holds one plain value, short enough to select people by.
func (f field) imported() bool {
	return f.Custom && propertyName.MatchString(f.Name) && slices.Contains(readableTypes, f.Type) &&
		(f.Type != "textarea" || f.Length <= maxValueLength)
}

// recordsConsent tells whether a checked box can be the person's answer. Salesforce's own checkboxes
// mean something else, and a formula or a box checked by default says it of people nobody asked.
func (f field) recordsConsent() bool {
	return f.Custom && f.Type == "boolean" && !f.Calculated && f.DefaultValue != true && f.DefaultValue != "true"
}

func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	if req.GetStreamId() == opportunitiesStream {
		return a.readInOrganization(ctx, req, a.readOpportunities)
	}
	index := slices.IndexFunc(objects, func(o object) bool { return o.stream == req.GetStreamId() })
	if index < 0 {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	object := objects[index]
	statement, _, ok := pageQuery(object, pageSize, req.GetWindow(), req.GetCheckpoint())
	if !ok {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	return a.readInOrganization(ctx, req, func(ctx context.Context, s session, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
		return a.readRecords(ctx, s, req, object, statement)
	})
}

// readInOrganization reads with a session of the organization the records are kept under.
func (a *Adapter) readInOrganization(ctx context.Context, req *v1.ReadImportPageRequest,
	read func(context.Context, session, *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error),
) (*v1.ReadImportPageResponse, error) {
	s, issue, err := a.open(ctx, req.GetAccount().GetCredentials().GetValues())
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	// The token may open another organization than the one the records are kept under.
	if s.organization != req.GetAccount().GetId() {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	return read(ctx, s, req)
}

// readRecords is a page of the people of one kind.
func (a *Adapter) readRecords(ctx context.Context, s session, req *v1.ReadImportPageRequest, object object, statement string) (*v1.ReadImportPageResponse, error) {
	found, issue, err := a.query(ctx, s, statement)
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	if len(found) == 0 {
		return &v1.ReadImportPageResponse{Complete: true}, nil
	}
	consent := strings.TrimSpace(req.GetParameters()[consentField])
	names, imported, issue, err := a.fields(ctx, s, object, consent)
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	ids := make([]string, 0, len(found))
	for _, row := range found {
		ids = append(ids, row.text("Id"))
	}
	var records []record
	issue, err = a.read(ctx, s, http.MethodPost, "/composite/sobjects/"+object.name, map[string][]string{"ids": ids, "fields": names}, &records)
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	if len(records) != len(found) {
		return nil, errResponse
	}
	out := &v1.ReadImportPageResponse{Complete: len(found) < pageSize}
	last, size := len(found)-1, 0
	for i, row := range records {
		// A record deleted since the query is null.
		if row == nil {
			continue
		}
		operation := &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
			ExternalId: row.text("Id"), Email: row.text("Email"), Phone: phonenumber.Pick(row.text("Phone"), row.text("MobilePhone")),
			FirstName: row.text("FirstName"), LastName: row.text("LastName"), Properties: row.properties(imported), EmailSubscription: row.subscription(consent),
		}}}
		size += proto.Size(operation)
		if size > maxPageBytes && i > 0 {
			last, out.Complete = i-1, false
			break
		}
		out.Operations = append(out.Operations, operation)
	}
	if !out.Complete {
		if out.Checkpoint, err = nextPosition(req.GetWindow(), found[last]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// pageQuery asks for the next page: of every record in the order of ids, or of those changed in the
// window's period. It gives back the position the checkpoint holds.
func pageQuery(object object, limit int, window *v1.ImportReadWindow, checkpoint []byte) (string, position, bool) {
	var after position
	// A checkpoint names the last record read, unless the first one is read only in part.
	if len(checkpoint) != 0 && (json.Unmarshal(checkpoint, &after) != nil || after.Told < 0 ||
		!recordID.MatchString(after.ID) && (after.ID != "" || !recordID.MatchString(after.Partial))) {
		return "", position{}, false
	}
	var conditions []string
	if object.where != "" {
		conditions = append(conditions, object.where)
	}
	order := "Id"
	if changes(window) {
		from, fromErr := time.Parse(time.RFC3339Nano, window.GetUpdatedFrom())
		until, untilErr := time.Parse(time.RFC3339Nano, window.GetUpdatedUntil())
		if fromErr != nil || untilErr != nil || !from.Before(until) {
			return "", position{}, false
		}
		order = modifiedField + ", Id"
		conditions = append(conditions, modifiedField+" < "+until.UTC().Add(time.Millisecond-time.Nanosecond).Format(momentLayout))
		if after.ID == "" {
			conditions = append(conditions, modifiedField+" >= "+from.Add(-object.late).UTC().Format(momentLayout))
		} else {
			at, err := time.Parse(momentLayout, after.At)
			if err != nil {
				return "", position{}, false
			}
			moment := at.Format(momentLayout)
			conditions = append(conditions, modifiedField+" >= "+moment, "("+modifiedField+" > "+moment+" OR Id > '"+after.ID+"')")
		}
	} else if after.ID != "" {
		conditions = append(conditions, "Id > '"+after.ID+"'")
	}
	statement := "SELECT " + strings.Join(append([]string{"Id", modifiedField}, object.columns...), ", ") + " FROM " + object.name
	if len(conditions) != 0 {
		statement += " WHERE " + strings.Join(conditions, " AND ")
	}
	return statement + " ORDER BY " + order + " LIMIT " + strconv.Itoa(limit), after, true
}

func changes(window *v1.ImportReadWindow) bool {
	return window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != ""
}

func nextPosition(window *v1.ImportReadWindow, last record) ([]byte, error) {
	next, err := positionAt(window, last.text("Id"), last.text(modifiedField))
	if err != nil {
		return nil, err
	}
	return json.Marshal(next)
}

// positionAt is the position after the record of the id, last changed at the moment.
func positionAt(window *v1.ImportReadWindow, id, modified string) (position, error) {
	next := position{ID: id}
	if changes(window) {
		at, err := time.Parse(answeredLayout, modified)
		if err != nil {
			return position{}, errResponse
		}
		next.At = at.UTC().Format(momentLayout)
	}
	return next, nil
}

func (a *Adapter) query(ctx context.Context, s session, statement string) ([]record, *v1.Issue, error) {
	var page struct {
		Records []record `exchange:"required"`
	}
	issue, err := a.read(ctx, s, http.MethodGet, "/query?"+url.Values{"q": {statement}}.Encode(), nil, &page)
	if err != nil || issue != nil {
		return nil, issue, err
	}
	for _, row := range page.Records {
		if !recordID.MatchString(row.text("Id")) {
			return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
		}
	}
	return page.Records, nil, nil
}

// fields are the names to read and, of them, those imported as custom fields. Salesforce describes
// only what the user may read and refuses a read that names anything else.
func (a *Adapter) fields(ctx context.Context, s session, object object, consent string) (names, imported []string, issue *v1.Issue, err error) {
	var description struct {
		Fields []field `exchange:"required"`
	}
	issue, err = a.read(ctx, s, http.MethodGet, "/sobjects/"+object.name+"/describe", nil, &description)
	if err != nil || issue != nil {
		return nil, nil, issue, err
	}
	person := []string{"Id", "Email", "Phone", "MobilePhone", "FirstName", "LastName", optOutField}
	refusal, agreement := false, consent == ""
	for _, field := range description.Fields {
		refusal = refusal || field.Name == optOutField
		if field.Name == consent && field.recordsConsent() {
			names, agreement = append(names, consent), true
			continue
		}
		switch {
		case slices.Contains(object.fields, field.Name), field.imported():
			names, imported = append(names, field.Name), append(imported, field.Name)
		case slices.Contains(person, field.Name):
			names = append(names, field.Name)
		}
	}
	// Without the opt-out a person who refused email would come as one who never answered.
	if !refusal || !agreement {
		return nil, nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}, nil
	}
	return names, imported, nil, nil
}

func (r record) properties(names []string) map[string]*structpb.Value {
	properties := make(map[string]*structpb.Value)
	for _, name := range names {
		switch value := r[name].(type) {
		case string:
			if value != "" && len(value) <= maxValueLength {
				properties["custom."+name] = structpb.NewStringValue(value)
			}
		case float64:
			properties["custom."+name] = structpb.NewNumberValue(value)
		case bool:
			properties["custom."+name] = structpb.NewBoolValue(value)
		}
	}
	return properties
}

// subscription is what the record says of the person's answer, without its time: Salesforce keeps
// none. An unchecked box is no answer.
func (r record) subscription(consent string) *v1.EmailSubscription {
	refused, _ := r[optOutField].(bool)
	agreed, _ := r[consent].(bool)
	switch {
	case r.text("Email") == "":
		return nil
	case refused:
		return &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED}
	case agreed:
		return &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED}
	default:
		return nil
	}
}
