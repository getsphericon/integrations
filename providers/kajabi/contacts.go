package kajabi

import (
	"context"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
)

const contactsPageSize = 100

type contact struct {
	Name       string
	Email      string
	Phone      string `json:"phone_number"`
	Subscribed bool
}

// optOutFilters select the contacts whose refusal Kajabi holds. A bounce and a spam mark are no
// refusal of the person's, and the false flag alone says the same of one who never answered.
var optOutFilters = [...]string{"filter[opted_out_in_last]", "filter[manually_unsubscribed_in_last]"}

// Every day Kajabi can have recorded.
const allDays = "36500"

// position is the checkpoint: the next page of the contacts, and for each opt-out filter the page of
// its list to go on from.
type position [1 + len(optOutFilters)]int

func readPosition(checkpoint []byte) (position, bool) {
	var p position
	for i := range p {
		p[i] = 1
	}
	if len(checkpoint) == 0 {
		return p, true
	}
	parts := strings.Split(string(checkpoint), ":")
	if len(parts) != len(p) {
		return p, false
	}
	for i, part := range parts {
		number, err := strconv.Atoi(part)
		if err != nil || number < 1 {
			return p, false
		}
		p[i] = number
	}
	return p, true
}

func (p position) checkpoint() []byte {
	parts := make([]string, len(p))
	for i, number := range p {
		parts[i] = strconv.Itoa(number)
	}
	return []byte(strings.Join(parts, ":"))
}

// contactsPage reads a page of the site's contacts in the order they were created, so that a new one
// moves nobody between pages.
func (a *Adapter) contactsPage(ctx context.Context, token, site, filter string, number int) (listing, v1.CheckIssue, error) {
	query := pageQuery(number, contactsPageSize)
	query.Set("filter[site_id]", site)
	query.Set("sort", "created_at")
	if filter != "" {
		query.Set(filter, allDays)
	}
	var page listing
	_, issue, err := a.read(ctx, token, "/v1/contacts", query, &page)
	return page, issue, err
}

// createdAt is when the contact was created.
func createdAt(row resource) (time.Time, bool) {
	var dated struct {
		CreatedAt string `json:"created_at"`
	}
	if row.attributes(&dated) != nil {
		return time.Time{}, false
	}
	return moment(dated.CreatedAt)
}

// optedOut adds to ids the contacts of a filter's list created up to until. The list is in the order
// of all contacts, so it is walked beside them. It returns the page to go on from.
func (a *Adapter) optedOut(ctx context.Context, token, site, filter string, from int, until time.Time, ids map[string]bool) (int, v1.CheckIssue, error) {
	next := 0
	for number := from; number < from+maxPages; number++ {
		page, issue, err := a.contactsPage(ctx, token, site, filter, number)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return 0, issue, err
		}
		for _, row := range page.Data {
			ids[row.ID] = true
		}
		end := page.Links.Next == "" || len(page.Data) == 0
		var newest time.Time
		if !end {
			var ok bool
			if newest, ok = createdAt(page.Data[len(page.Data)-1]); !ok {
				return 0, issue, errResponse
			}
		}
		if next == 0 && (end || !newest.Before(until)) {
			next = number
		}
		if end || newest.After(until) {
			return next, issue, nil
		}
	}
	return 0, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, errResponse
}

// ReadImportPage reads one page of the site's contacts, each once. Those who opted out are told apart
// from those who never answered by the lists of the opt-out filters. Kajabi lists no changes of a
// period, so every read is of all contacts.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	window := req.GetWindow()
	if req.GetStreamId() != contactsStream || window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	at, ok := readPosition(req.GetCheckpoint())
	if !ok {
		return nil, errResponse
	}
	token, issue, err := a.authorize(ctx, req.GetCredentials())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	site := req.GetAccountId()
	if issue, err := a.bound(ctx, token, site); err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	page, issue, err := a.contactsPage(ctx, token, site, "", at[0])
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	refused := map[string]bool{}
	if len(page.Data) != 0 {
		until, ok := createdAt(page.Data[len(page.Data)-1])
		if !ok {
			return nil, errResponse
		}
		for i, filter := range optOutFilters {
			at[i+1], issue, err = a.optedOut(ctx, token, site, filter, at[i+1], until, refused)
			if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
				return &v1.ReadImportPageResponse{Issue: issue}, err
			}
		}
	}
	out := &v1.ReadImportPageResponse{Complete: page.Links.Next == "" || len(page.Data) == 0}
	if !out.Complete {
		at[0]++
		out.Checkpoint = at.checkpoint()
	}
	for _, row := range page.Data {
		var person contact
		if !recordID.MatchString(row.ID) || row.attributes(&person) != nil {
			return nil, errResponse
		}
		if other := row.related("site"); other != "" && other != site {
			continue
		}
		phone := phonenumber.Pick(person.Phone)
		if person.Email == "" && phone == "" {
			out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{
				ExternalId: row.ID, Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID,
			}}})
			continue
		}
		first, last, _ := strings.Cut(strings.TrimSpace(person.Name), " ")
		customer := &v1.Customer{ExternalId: row.ID, Email: person.Email, Phone: phone, FirstName: first, LastName: strings.TrimSpace(last)}
		// One who is subscribed now has come back since any opt-out.
		switch {
		case person.Email == "":
		case person.Subscribed:
			customer.EmailSubscription = &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED}
		case refused[row.ID]:
			customer.EmailSubscription = &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED}
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: customer}})
	}
	return out, nil
}
