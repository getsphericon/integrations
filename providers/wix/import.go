package wix

import (
	"context"
	"net/http"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const contactsQueryPath = "/contacts/v5/contacts/query"

type paging struct {
	Limit  int    `json:"limit"`
	Cursor string `json:"cursor,omitempty"`
}

type query struct {
	Filter map[string]any      `json:"filter,omitempty"`
	Sort   []map[string]string `json:"sort,omitempty"`
	Paging paging              `json:"cursorPaging"`
}

type queryRequest struct {
	Query query `json:"query"`
}

type searchRequest struct {
	Search query `json:"search"`
}

type cursorMetadata struct {
	Cursors struct{ Next string }
	HasNext bool
}

// contactsPage and ordersPage are what every page has. The lists are not required: the documentation
// does not say how an empty one is answered.
type contactsPage struct {
	PagingMetadata *cursorMetadata `exchange:"required"`
}

type ordersPage struct {
	Metadata *cursorMetadata `exchange:"required"`
}

// next is the cursor of the following page, empty after the last one.
func (m cursorMetadata) next(previous string) (string, bool) {
	if !m.HasNext {
		return "", true
	}
	return m.Cursors.Next, m.Cursors.Next != "" && m.Cursors.Next != previous
}

type period struct{ from, until, before time.Time }

// periodOf reads the bounds of a window. A period of changes is a second wider on each side, as Wix
// keeps milliseconds and a caller's clock may be finer.
func periodOf(window *v1.ImportReadWindow) (period, bool) {
	var p period
	for _, bound := range []struct {
		raw  string
		into *time.Time
		skew time.Duration
	}{
		{window.GetUpdatedFrom(), &p.from, -time.Second},
		{window.GetUpdatedUntil(), &p.until, time.Second},
		{window.GetOccurredBefore(), &p.before, 0},
	} {
		if bound.raw == "" {
			continue
		}
		parsed, err := time.Parse(time.RFC3339Nano, bound.raw)
		if err != nil {
			return period{}, false
		}
		*bound.into = parsed.UTC().Add(bound.skew)
	}
	return p, p.from.IsZero() == p.until.IsZero() && (p.from.IsZero() || p.from.Before(p.until))
}

// firstPage asks the server only for the lower bound of a period of changes: a record changed during
// the read then stays in the list, where an upper bound would drop it and shift the pages after it.
// The oldest records come first, so that new ones are added at the end.
func (p period) firstPage(size int) query {
	q := query{Sort: []map[string]string{{"fieldName": "createdDate", "order": "ASC"}}, Paging: paging{Limit: size}}
	filter := map[string]any{}
	if !p.from.IsZero() {
		filter["updatedDate"] = map[string]string{"$gte": p.from.Format(time.RFC3339Nano)}
	}
	if !p.before.IsZero() {
		filter["createdDate"] = map[string]string{"$lt": p.before.Add(time.Second).Format(time.RFC3339Nano)}
	}
	if len(filter) != 0 {
		q.Filter = filter
	}
	return q
}

// after tells whether a change is past the period, for the next one to read.
func (p period) after(updated time.Time) bool { return !p.until.IsZero() && updated.After(p.until) }

// page asks for the page of the checkpoint. A cursor carries the filter and the order of its first
// page.
func (p period) page(checkpoint []byte, size int) query {
	if len(checkpoint) != 0 {
		return query{Paging: paging{Limit: size, Cursor: string(checkpoint)}}
	}
	return p.firstPage(size)
}

type subscription struct {
	Status      string
	UpdatedDate string
}

type contact struct {
	ID          string
	UpdatedDate time.Time
	Locale      string
	Name        struct{ First, Last string }
	Email       struct {
		Email              string
		SubscriptionStatus subscription
	}
	Phone struct{ Phone, E164 string }
}

// emailSubscription is the person's answer as Wix keeps it. NOT_SET and PENDING are no answer.
func (s subscription) emailSubscription() *v1.EmailSubscription {
	out := &v1.EmailSubscription{}
	switch s.Status {
	case "SUBSCRIBED":
		out.State = v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED
	case "UNSUBSCRIBED":
		out.State = v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED
	default:
		return nil
	}
	if recorded, err := time.Parse(time.RFC3339Nano, s.UpdatedDate); err == nil {
		out.RecordedAt = timestamppb.New(recorded)
	}
	return out
}

func (a *Adapter) readContacts(ctx context.Context, s site, p period, checkpoint []byte) (*v1.ReadImportPageResponse, error) {
	var reply struct {
		Contacts []contact
		contactsPage
	}
	_, issue, err := a.call(ctx, s, http.MethodPost, contactsQueryPath, queryRequest{Query: p.page(checkpoint, contactPageSize)}, &reply)
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	next, ok := reply.PagingMetadata.next(string(checkpoint))
	if !ok {
		return nil, errResponse
	}
	if len(next) > maxCheckpoint {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	out := &v1.ReadImportPageResponse{Complete: next == "", Checkpoint: []byte(next)}
	for _, row := range reply.Contacts {
		if !guid.MatchString(row.ID) {
			return nil, errResponse
		}
		phone := phonenumber.Pick(row.Phone.E164, row.Phone.Phone)
		// A contact with neither names no one a message could reach.
		if (row.Email.Email == "" && phone == "") || p.after(row.UpdatedDate) {
			continue
		}
		customer := &v1.Customer{
			ExternalId: row.ID, Email: row.Email.Email, Phone: phone,
			FirstName: row.Name.First, LastName: row.Name.Last, Locale: row.Locale,
		}
		if row.Email.Email != "" {
			customer.EmailSubscription = row.Email.SubscriptionStatus.emailSubscription()
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: customer}})
	}
	return out, nil
}

// ReadImportPage reads the contacts, all or those changed in a period, and the paid orders of a
// Backfill or of a period of changes.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	s, ok := siteOf(req.GetAccount().GetCredentials().GetValues())
	if !ok || s.id != req.GetAccount().GetId() {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	p, ok := periodOf(req.GetWindow())
	switch {
	case !ok:
	case req.GetStreamId() == contactsStream:
		return a.readContacts(ctx, s, p, req.GetCheckpoint())
	case req.GetStreamId() == ordersStream && (!p.from.IsZero() || !p.before.IsZero()):
		return a.readOrders(ctx, s, p, req.GetCheckpoint())
	}
	return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
}
