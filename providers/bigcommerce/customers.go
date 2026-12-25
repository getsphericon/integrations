package bigcommerce

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const customerPageSize = 50

// customerPosition is where a read of the customers stream stands: first the registered customers, by
// cursor, then the newsletter's subscribers, by page from the last one to the first.
type customerPosition struct {
	After       string `json:"a,omitempty"`
	Subscribers bool   `json:"s,omitempty"`
	Page        int    `json:"p,omitempty"`
}

func (a *Adapter) readCustomers(ctx context.Context, s store, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	var at customerPosition
	if checkpoint := req.GetCheckpoint(); len(checkpoint) != 0 && (json.Unmarshal(checkpoint, &at) != nil || at.Page < 0) {
		return nil, errResponse
	}
	query := url.Values{"limit": {strconv.Itoa(customerPageSize)}}
	window := req.GetWindow()
	if window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		from, until, ok := period(window)
		if !ok {
			return unsupported(), nil
		}
		query.Set("date_modified:min", from)
		query.Set("date_modified:max", until)
	}
	if at.Subscribers {
		return a.readSubscribers(ctx, s, query, at)
	}
	// A cursor keeps its place when customers are deleted during the read.
	if at.After != "" {
		query.Set("after", at.After)
	}
	var reply struct {
		Data []struct {
			ID        int64
			Email     string
			Phone     string
			FirstName string `json:"first_name"`
			LastName  string `json:"last_name"`
		}
		Meta struct {
			Cursor struct {
				End string `json:"end_cursor"`
			} `json:"cursor_pagination"`
		}
	}
	_, issue, err := a.call(ctx, s, http.MethodGet, "/v3/customers", query, nil, &reply)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	out := &v1.ReadImportPageResponse{}
	for _, row := range reply.Data {
		if row.ID <= 0 {
			return nil, errResponse
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
			ExternalId: strconv.FormatInt(row.ID, 10), Email: row.Email, Phone: phonenumber.Pick(row.Phone),
			FirstName: row.FirstName, LastName: row.LastName,
		}}})
	}
	next := customerPosition{Subscribers: true}
	if len(reply.Data) >= customerPageSize {
		end := reply.Meta.Cursor.End
		if end == "" || end == at.After {
			return nil, errResponse
		}
		next = customerPosition{After: end}
	}
	if out.Checkpoint, err = json.Marshal(next); err != nil {
		return nil, errResponse
	}
	return out, nil
}

// readSubscribers reads those who signed up to the newsletter on the storefront. The list keeps no
// refusal, and a sign-up at checkout can be a box the store ticked for the shopper, so only a
// storefront sign-up is an answer of the person's own. The pages are read from the last one, so that
// a subscriber who leaves the list during the read moves no unread one onto a read page.
func (a *Adapter) readSubscribers(ctx context.Context, s store, query url.Values, at customerPosition) (*v1.ReadImportPageResponse, error) {
	query.Set("source", "storefront")
	query.Set("sort", "id")
	query.Set("direction", "asc")
	query.Set("page", strconv.Itoa(max(at.Page, 1)))
	var reply struct {
		Data []struct {
			ID           int64
			Email        string
			FirstName    string `json:"first_name"`
			LastName     string `json:"last_name"`
			Source       string
			Consents     []string
			DateModified string `json:"date_modified"`
		}
		Meta struct {
			Pagination *struct {
				TotalPages int `json:"total_pages"`
			}
		}
	}
	_, issue, err := a.call(ctx, s, http.MethodGet, "/v3/customers/subscribers", query, nil, &reply)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	if reply.Meta.Pagination == nil {
		return nil, errResponse
	}
	out := &v1.ReadImportPageResponse{}
	next := customerPosition{Subscribers: true, Page: at.Page - 1}
	switch {
	case at.Page == 0 && reply.Meta.Pagination.TotalPages > 1:
		// The first answer only tells where the last page is.
		next.Page = reply.Meta.Pagination.TotalPages
		reply.Data = nil
	case at.Page <= 1:
		out.Complete = true
	}
	for _, row := range reply.Data {
		if row.Source != "storefront" || !slices.Contains(row.Consents, "marketing_newsletter") {
			continue
		}
		subscription := &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED}
		if modified, err := time.Parse(time.RFC3339, row.DateModified); err == nil {
			subscription.RecordedAt = timestamppb.New(modified)
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
			ExternalId: "subscriber-" + strconv.FormatInt(row.ID, 10), Email: row.Email,
			FirstName: row.FirstName, LastName: row.LastName, EmailSubscription: subscription,
		}}})
	}
	if !out.Complete {
		if out.Checkpoint, err = json.Marshal(next); err != nil {
			return nil, errResponse
		}
	}
	return out, nil
}

// period is the window's period of changes, a second wider on each side, as BigCommerce does not say
// whether its bounds are inclusive.
func period(window *v1.ImportReadWindow) (string, string, bool) {
	from, fromErr := time.Parse(time.RFC3339Nano, window.GetUpdatedFrom())
	until, untilErr := time.Parse(time.RFC3339Nano, window.GetUpdatedUntil())
	if fromErr != nil || untilErr != nil || !from.Before(until) {
		return "", "", false
	}
	return from.UTC().Truncate(time.Second).Add(-time.Second).Format(time.RFC3339),
		until.UTC().Truncate(time.Second).Add(time.Second).Format(time.RFC3339), true
}
