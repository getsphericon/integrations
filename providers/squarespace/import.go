package squarespace

import (
	"context"
	"net/url"
	"regexp"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	contactPageSize = 200

	// The states of an order money was received for. The list leaves out the last three unless asked.
	paymentStates = "PAID,REFUNDED,PARTIALLY_PAID,REFUND_PENDING,REFUND_FAILED"
	timeLayout    = "2006-01-02T15:04:05.000Z"

	invalid         = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
	unrepresentable = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE
)

var (
	currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)
	decimal      = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)
)

func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	key := keyOf(req.GetAccount().GetCredentials().GetValues())
	if key == "" {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	if req.GetStreamId() != contactsStream && req.GetStreamId() != ordersStream {
		return unsupported(), nil
	}
	site, issue, err := a.website(ctx, key)
	if err == nil && issue == nil && site != req.GetAccount().GetId() {
		issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	}
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	if req.GetStreamId() == contactsStream {
		return a.readContacts(ctx, key, req)
	}
	return a.readOrders(ctx, key, req)
}

func unsupported() *v1.ReadImportPageResponse {
	return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}
}

type pagination struct {
	Next   bool   `json:"hasNextPage"`
	Cursor string `json:"nextPageCursor"`
}

// paged is what every page of contacts or orders has. Their lists are not required: the documentation
// does not say how an empty one is answered.
type paged struct {
	Pagination *pagination `exchange:"required"`
}

// finish sets the page's checkpoint to the next page's cursor, or marks it the last one.
func (p pagination) finish(out *v1.ReadImportPageResponse, current []byte) error {
	if !p.Next {
		out.Complete = true
		return nil
	}
	if p.Cursor == "" || p.Cursor == string(current) {
		return errResponse
	}
	out.Checkpoint = []byte(p.Cursor)
	return nil
}

type contactRecord struct {
	ID        string
	FirstName string
	LastName  string
	Locale    string
	Email     struct {
		Address   string `json:"email"`
		Marketing *struct {
			Accepts  bool      `json:"acceptsMarketing"`
			JoinedOn time.Time `json:"joinedOn"`
			LeftOn   time.Time `json:"leftOn"`
		} `json:"acceptsMarketing"`
	} `json:"primaryEmail"`
}

// subscription reports the site's record of marketing consent. A contact who never joined answers
// false too.
func (r contactRecord) subscription() *v1.EmailSubscription {
	marketing := r.Email.Marketing
	switch {
	case marketing == nil:
		return nil
	case marketing.Accepts && !marketing.JoinedOn.IsZero():
		return &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED, RecordedAt: timestamppb.New(marketing.JoinedOn)}
	case !marketing.Accepts && !marketing.LeftOn.IsZero():
		return &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED, RecordedAt: timestamppb.New(marketing.LeftOn)}
	case !marketing.Accepts && !marketing.JoinedOn.IsZero():
		// Was on the list and is not now, with no time of leaving.
		return &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED}
	}
	return nil
}

func (a *Adapter) readContacts(ctx context.Context, key string, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	query := url.Values{"pageSize": {strconv.Itoa(contactPageSize)}}
	if checkpoint := req.GetCheckpoint(); len(checkpoint) != 0 {
		query.Set("cursor", string(checkpoint))
	}
	var reply struct {
		Contacts []contactRecord
		paged
	}
	issue, err := a.call(ctx, key, "/v1/contacts", query, &reply)
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	out := &v1.ReadImportPageResponse{}
	for _, row := range reply.Contacts {
		if row.ID == "" {
			return nil, errResponse
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
			ExternalId: row.ID, Email: row.Email.Address, FirstName: row.FirstName, LastName: row.LastName, Locale: row.Locale,
			EmailSubscription: row.subscription(),
		}}})
	}
	if err := reply.Pagination.finish(out, req.GetCheckpoint()); err != nil {
		return nil, err
	}
	return out, nil
}
