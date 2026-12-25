package amocrm

import (
	"cmp"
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
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	// pageSize is under the 250 amoCRM serves, so that a page of contacts with many fields stays within
	// one answer of the executor.
	pageSize       = 100
	maxValueLength = 512
)

var notInName = regexp.MustCompile(`[^a-z0-9]+`)

type customField struct {
	ID     int64  `json:"field_id"`
	Name   string `json:"field_name"`
	Code   string `json:"field_code"`
	Type   string `json:"field_type"`
	Values []struct{ Value any }
}

type contact struct {
	ID            int64
	Name          string
	FirstName     string        `json:"first_name"`
	LastName      string        `json:"last_name"`
	AccountID     int64         `json:"account_id"`
	ResponsibleID int64         `json:"responsible_user_id"`
	UpdatedAt     int64         `json:"updated_at"`
	IsDeleted     bool          `json:"is_deleted"`
	Fields        []customField `json:"custom_fields_values"`
	Embedded      struct {
		Tags []struct{ Name string }
	} `json:"_embedded"`
}

// texts are the values of the fields with the code, in their order.
func (c contact) texts(code string) []string {
	var texts []string
	for _, field := range c.Fields {
		if field.Code != code {
			continue
		}
		for _, item := range field.Values {
			if text, ok := item.Value.(string); ok && strings.TrimSpace(text) != "" {
				texts = append(texts, strings.TrimSpace(text))
			}
		}
	}
	return texts
}

func (c contact) email() string { return cmp.Or(c.texts("EMAIL")...) }

// names are the contact's first and last name. amoCRM's forms often fill the full name alone, which is
// then the first name, unless it is an address or a number.
func (c contact) names() (first, last string) {
	if c.FirstName == "" && c.LastName == "" && !strings.ContainsAny(c.Name, "@0123456789") {
		return c.Name, ""
	}
	return c.FirstName, c.LastName
}

// position is where the next page starts: the page Page, after the contact Last that ended the page
// before it. A windowed read pages the contacts changed since From.
type position struct {
	From int64 `json:"f,omitempty"`
	Page int   `json:"p"`
	Last int64 `json:"i,omitempty"`
}

type contactPage struct {
	Links struct {
		Next struct{ Href string }
	} `json:"_links"`
	Embedded struct{ Contacts []contact } `json:"_embedded"`
}

// ReadImportPage reads every contact in the order of the ids, or those changed in a period in the order
// of the time they changed. The full read uses no filter, which an account may not have.
//
// amoCRM pages by number, so a contact that leaves an earlier page moves the later ones back, past a page
// already read. So each page but the first is read with the one before it, after it, which shows the move.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	unsupported := &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}
	if req.GetStreamId() != contactsStream {
		return unsupported, nil
	}
	at := position{Page: 1}
	var until int64
	if window := req.GetWindow(); window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		from, fromErr := time.Parse(time.RFC3339Nano, window.GetUpdatedFrom())
		end, untilErr := time.Parse(time.RFC3339Nano, window.GetUpdatedUntil())
		if fromErr != nil || untilErr != nil || !from.Before(end) {
			return unsupported, nil
		}
		// amoCRM keeps whole seconds, so the period is widened to them.
		at.From, until = from.Unix(), end.Add(time.Second-time.Nanosecond).Unix()
	}
	if checkpoint := req.GetCheckpoint(); len(checkpoint) != 0 {
		var next position
		if json.Unmarshal(checkpoint, &next) != nil || next.Page < 1 || next.From < at.From {
			return unsupported, nil
		}
		at = next
	}
	acc, ok := accountOf(req.GetCredentials())
	if !ok {
		return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS}, nil
	}
	if until > 0 {
		return a.readChanges(ctx, req.GetAccountId(), acc, at, until)
	}
	return a.readAll(ctx, req.GetAccountId(), acc, at)
}

// readAll reads a page of every contact. Ids only grow, so the contacts that moved to the page before are
// those after the last one read, and are taken from there.
func (a *Adapter) readAll(ctx context.Context, id string, acc account, at position) (*v1.ReadImportPageResponse, error) {
	query := url.Values{"order[id]": {"asc"}}
	page, issue, err := a.contacts(ctx, id, acc, query, at.Page)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	rows := page.Embedded.Contacts
	// Out of the order of the ids, contacts would be passed over unseen.
	if !slices.IsSortedFunc(rows, byID) {
		return nil, errResponse
	}
	complete := len(rows) == 0 || page.Links.Next.Href == ""
	next := position{Page: at.Page + 1, Last: at.Last}
	if at.Page > 1 {
		before, issue, err := a.contacts(ctx, id, acc, query, at.Page-1)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return &v1.ReadImportPageResponse{Issue: issue}, err
		}
		earlier := before.Embedded.Contacts
		if !slices.IsSortedFunc(earlier, byID) {
			return nil, errResponse
		}
		// Nothing there is as old as the last one read: more may have moved further back.
		if at.Page > 2 && (len(earlier) == 0 || earlier[0].ID > at.Last) {
			return answer(nil, position{Page: at.Page - 1, Last: at.Last})
		}
		if moved := after(earlier, at.Last); len(moved) != 0 {
			rows, complete, next.Page = moved, false, at.Page
		}
	}
	rows = after(rows, at.Last)
	if len(rows) != 0 {
		next.Last = rows[len(rows)-1].ID
	}
	if complete {
		return answer(rows, position{})
	}
	return answer(rows, next)
}

func byID(a, b contact) int { return cmp.Compare(a.ID, b.ID) }

// after are the contacts with a later id than last.
func after(rows []contact, last int64) []contact {
	for i, row := range rows {
		if row.ID > last {
			return rows[i:]
		}
	}
	return nil
}

// readChanges reads a page of the contacts changed since at.From, going on from the time of the last one
// read. A contact that changes during the read moves to the end, so it may come twice.
func (a *Adapter) readChanges(ctx context.Context, id string, acc account, at position, until int64) (*v1.ReadImportPageResponse, error) {
	query := url.Values{"order[updated_at]": {"asc"}, "filter[updated_at][to]": {strconv.FormatInt(until, 10)}}
	// amoCRM does not say whether the start is included, so the second before it is asked for too.
	if at.From > 0 {
		query.Set("filter[updated_at][from]", strconv.FormatInt(at.From-1, 10))
	}
	page, issue, err := a.contacts(ctx, id, acc, query, at.Page)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	rows := page.Embedded.Contacts
	last, previous := at.From, int64(0)
	for _, row := range rows {
		// The filter is an add-on of an account. Contacts from before the time asked for show that
		// it was not applied, and reading on would never end.
		if row.UpdatedAt < at.From-1 {
			return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED}, nil
		}
		// Out of order, the next page could not start at the last one's time.
		if row.UpdatedAt < previous {
			return nil, errResponse
		}
		previous, last = row.UpdatedAt, max(last, row.UpdatedAt)
	}
	// Pages of contacts changed within one second are passed by their number. One that left the set
	// moved the others back, and the second is read again from its first page.
	if at.Page > 1 {
		before, issue, err := a.contacts(ctx, id, acc, query, at.Page-1)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return &v1.ReadImportPageResponse{Issue: issue}, err
		}
		if earlier := before.Embedded.Contacts; len(earlier) == 0 || earlier[len(earlier)-1].ID != at.Last {
			return answer(nil, position{From: at.From, Page: 1})
		}
	}
	if len(rows) == 0 || page.Links.Next.Href == "" {
		return answer(rows, position{})
	}
	next := position{From: last, Page: 1}
	if last == at.From {
		next.Page, next.Last = at.Page+1, rows[len(rows)-1].ID
	}
	return answer(rows, next)
}

// contacts reads one page of the account's contacts, and makes sure they are of the connected account.
func (a *Adapter) contacts(ctx context.Context, id string, acc account, query url.Values, number int) (contactPage, v1.CheckIssue, error) {
	var page contactPage
	query.Set("limit", strconv.Itoa(pageSize))
	query.Set("page", strconv.Itoa(number))
	status, err := a.call(ctx, acc, http.MethodGet, "/api/v4/contacts?"+query.Encode(), nil, &page)
	if err != nil {
		return page, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, err
	}
	if issue := statusIssue(status); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return page, issue, nil
	}
	for _, row := range page.Embedded.Contacts {
		if row.ID <= 0 || row.AccountID <= 0 {
			return page, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
		}
		if strconv.FormatInt(row.AccountID, 10) != id {
			return page, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil
		}
	}
	return page, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// answer imports the rows and goes on at next, or is complete when next names no page.
func answer(rows []contact, next position) (*v1.ReadImportPageResponse, error) {
	out := &v1.ReadImportPageResponse{Complete: next.Page == 0}
	for _, row := range rows {
		if row.IsDeleted {
			continue
		}
		first, family := row.names()
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
			ExternalId: strconv.FormatInt(row.ID, 10), Email: row.email(), Phone: phonenumber.Pick(row.texts("PHONE")...),
			FirstName: first, LastName: family, Properties: row.properties(),
		}}})
	}
	if out.Complete {
		return out, nil
	}
	var err error
	if out.Checkpoint, err = json.Marshal(next); err != nil {
		return nil, errResponse
	}
	return out, nil
}

// fieldName is a field's code or label with its id, as two fields may share a label.
func (f customField) fieldName() string {
	name := strings.Trim(notInName.ReplaceAllString(strings.ToLower(cmp.Or(f.Code, f.Name)), "_"), "_")
	name = strings.TrimRight(name[:min(len(name), 24)], "_")
	return cmp.Or(name, "field") + "_" + strconv.FormatInt(f.ID, 10)
}

// value reads a field of one plain value or several, joined by commas. Objects, such as a file or an
// address in parts, are left out. So are dates: amoCRM gives them as Unix times without saying at what
// time of which zone a day starts, so the day cannot be told.
func (f customField) value() *structpb.Value {
	switch f.Type {
	case "birthday", "date", "date_time":
		return nil
	}
	var texts []string
	for _, item := range f.Values {
		switch value := item.Value.(type) {
		case string:
			if value != "" {
				texts = append(texts, value)
			}
		case float64:
			if len(f.Values) == 1 {
				return structpb.NewNumberValue(value)
			}
			texts = append(texts, strconv.FormatFloat(value, 'f', -1, 64))
		case bool:
			return structpb.NewBoolValue(value)
		}
	}
	if joined := strings.Join(texts, ", "); joined != "" && len(joined) <= maxValueLength {
		return structpb.NewStringValue(joined)
	}
	return nil
}

func (c contact) properties() map[string]*structpb.Value {
	properties := make(map[string]*structpb.Value)
	if c.ResponsibleID > 0 {
		properties["custom.owner_id"] = structpb.NewStringValue(strconv.FormatInt(c.ResponsibleID, 10))
	}
	var tags []string
	for _, tag := range c.Embedded.Tags {
		tags = append(tags, tag.Name)
	}
	if joined := strings.Join(tags, ", "); joined != "" && len(joined) <= maxValueLength {
		properties["custom.labels"] = structpb.NewStringValue(joined)
	}
	for _, field := range c.Fields {
		if field.Code == "EMAIL" || field.Code == "PHONE" || field.ID <= 0 {
			continue
		}
		if value := field.value(); value != nil {
			properties["custom."+field.fieldName()] = value
		}
	}
	return properties
}
