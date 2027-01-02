package square

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/webhooks"
	"github.com/samber/lo"
)

const (
	signatureHeader = "X-Square-Hmacsha256-Signature"

	orderReference   = "order"
	paymentReference = "payment"
)

// A point of sale announces a sale by its payment, and says nothing of an order it made.
var eventTypes = []string{"order.created", "order.updated", "payment.created", "payment.updated", "refund.created", "refund.updated"}

var recordID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,192}$`)

type notification struct {
	Merchant string `json:"merchant_id"`
	Type     string
	ID       string `json:"event_id"`
	Data     struct {
		ID     string
		Object struct {
			Created struct {
				ID string `json:"order_id"`
			} `json:"order_created"`
			Updated struct {
				ID string `json:"order_id"`
			} `json:"order_updated"`
			Payment struct{ ID, Status string }
			Refund  struct {
				Payment string `json:"payment_id"`
				Status  string
			}
		}
	}
}

// VerifyCallback checks the signature over the subscription's address and the body, and names what
// the event is about. Square signs no time, so a repeated delivery is known by its event id alone.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	outcome := func(outcome v1.CallbackOutcome) (*v1.VerifyCallbackResponse, error) {
		return &v1.VerifyCallbackResponse{Outcome: outcome}, nil
	}
	if !signed(req, req.GetSettings()[keySetting]) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	var event notification
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &event) != nil || event.Type == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	object := event.Data.Object
	kind, id, ignored := "", "", ""
	switch event.Type {
	case "order.created", "order.updated":
		kind, id = orderReference, object.Created.ID+object.Updated.ID
		if id == "" {
			id = event.Data.ID
		}
	case "payment.created", "payment.updated":
		kind, id = paymentReference, object.Payment.ID
		if object.Payment.Status != completed {
			ignored = "the payment is not completed"
		}
	case "refund.created", "refund.updated":
		kind, id = paymentReference, object.Refund.Payment
		switch {
		case object.Refund.Status != completed:
			ignored = "the refund is not completed"
		case id == "":
			ignored = "the refund is linked to no payment"
		}
	default:
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED)
	}
	if event.ID == "" || event.Merchant == "" || (ignored == "" && !recordID.MatchString(id)) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	events := &v1.BusinessEvents{NotificationReferences: []*v1.NotificationReference{{
		// The merchant is all a later read cannot tell.
		Kind: kind, Id: id, DeliveryId: event.ID, Facts: []byte(event.Merchant),
	}}}
	if ignored != "" {
		events = &v1.BusinessEvents{DeliveryId: event.ID, Operations: []*v1.EventSourceResult{ignoreOperation(ignored)}}
	}
	return &v1.VerifyCallbackResponse{
		Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result:  &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: events},
	}, nil
}

func signed(req *v1.VerifyCallbackRequest, key string) bool {
	var sent []byte
	var found int
	for _, header := range req.GetHeaders() {
		if strings.EqualFold(header.GetName(), signatureHeader) {
			for _, value := range header.GetValues() {
				sent, found = value, found+1
			}
		}
	}
	if key == "" || found != 1 || req.GetUrl() == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte(req.GetUrl()))
	_, _ = mac.Write(req.GetBody())
	return hmac.Equal(sent, []byte(base64.StdEncoding.EncodeToString(mac.Sum(nil))))
}

func ignoreOperation(reason string) *v1.EventSourceResult {
	return &v1.EventSourceResult{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}}
}

func operations(items ...*v1.EventSourceResult) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{
		Operations: &v1.NotificationOperations{Items: items},
	}}
}

// ResolveNotification reads the order an event named, or the one of its payment, as the import reads
// it. A return is an order of its own, which names the order whose refund it is.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	reference := req.GetReference()
	id := reference.GetId()
	if (reference.GetKind() != orderReference && reference.GetKind() != paymentReference) || !recordID.MatchString(id) {
		return nil, errResponse
	}
	failed := func(issue *v1.Issue, err error) (*v1.ResolveNotificationResponse, error) {
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	}
	s, ok := sellerOf(req.GetAccount().GetCredentials().GetValues())
	if !ok {
		return failed(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil)
	}
	// The application's subscription can carry events of other sellers who authorized it.
	if s.prefix+string(reference.GetFacts()) != req.GetAccount().GetId() {
		return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{
			Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED,
		}}, nil
	}
	if issue, err := a.bound(ctx, s, req.GetAccount().GetId()); err != nil || issue != nil {
		return failed(issue, err)
	}
	notFound := &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{
		Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND,
	}}
	if reference.GetKind() == paymentReference {
		var reply struct{ Payment paymentRecord }
		gone, issue, err := a.one(ctx, s, "/v2/payments/", id, &reply)
		if gone {
			return notFound, nil
		}
		if err != nil || issue != nil {
			return failed(issue, err)
		}
		if id = reply.Payment.OrderID; id == "" {
			return operations(ignoreOperation("the payment has no order")), nil
		}
	}
	row, gone, issue, err := a.order(ctx, s, id)
	if gone {
		return notFound, nil
	}
	if err != nil || issue != nil {
		return failed(issue, err)
	}
	read := a.reading(s)
	sold, issue, err := read.orders(ctx, row.sources())
	if err != nil || issue != nil {
		return failed(issue, err)
	}
	found, issue, err := read.report(ctx, append([]orderRecord{row}, sold...))
	if err != nil || issue != nil {
		return failed(issue, err)
	}
	var items []*v1.EventSourceResult
	var reason string
	for _, one := range found {
		switch {
		case one.awaiting:
			return failed(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, nil)
		case one.order != nil:
			items = append(items, &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: one.order}})
		case reason == "":
			reason = one.ignored
		}
	}
	if len(items) == 0 {
		if reason == "" {
			reason = "the order cannot be recorded"
		}
		return operations(ignoreOperation(reason)), nil
	}
	return operations(items...), nil
}

type subscription struct {
	ID         string   `json:"id,omitempty"`
	Name       string   `json:"name,omitempty"`
	Enabled    bool     `json:"enabled"`
	EventTypes []string `json:"event_types,omitempty"`
	URL        string   `json:"notification_url,omitempty"`
	APIVersion string   `json:"api_version,omitempty"`
	Key        string   `json:"signature_key,omitempty"`
}

const subscriptions = "/v2/webhooks/subscriptions"

// SetTopicSubscription keeps one enabled subscription of the application at the address, with the
// present events, or none. An existing one is written again, which turns a disabled one back on.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	answered := func(issue *v1.Issue, err error) (*v1.TopicSubscriptionResponse, error) {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	if req.GetTopicId() != ordersTopic {
		return answered(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}, nil)
	}
	s, ok := sellerOf(req.GetAccount().GetCredentials().GetValues())
	if !ok {
		return answered(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil)
	}
	if issue, err := a.bound(ctx, s, req.GetAccount().GetId()); err != nil || issue != nil {
		return answered(issue, err)
	}
	wanted := subscription{Name: "Sphericon", Enabled: true, EventTypes: eventTypes, URL: req.GetUrl(), APIVersion: apiVersion}
	call := func(ctx context.Context, method, path string, query url.Values, input, output any) (exchange.Answer, error) {
		status, issue, err := a.call(ctx, s, method, path, query, input, output)
		return exchange.Answer{Status: status, Issue: issue}, err
	}
	return webhooks.Reconcile(ctx, webhooks.Subscription{Address: req.GetUrl(), Active: req.GetActive()}, webhooks.Service{
		List: func(ctx context.Context, cursor string) ([]webhooks.Hook, string, exchange.Answer, error) {
			query := url.Values{"include_disabled": {"true"}, "limit": {"100"}}
			if cursor != "" {
				query.Set("cursor", cursor)
			}
			var page struct {
				Subscriptions []subscription
				Cursor        string
			}
			answer, err := call(ctx, http.MethodGet, subscriptions, query, nil, &page)
			hooks := lo.FilterMap(page.Subscriptions, func(row subscription, _ int) (webhooks.Hook, bool) {
				return webhooks.Hook{ID: row.ID, Address: row.URL, State: webhooks.Outdated}, recordID.MatchString(row.ID)
			})
			return hooks, page.Cursor, answer, err
		},
		Create: func(ctx context.Context, hook webhooks.Hook) (webhooks.Hook, exchange.Answer, error) {
			var reply struct{ Subscription subscription }
			answer, err := call(ctx, http.MethodPost, subscriptions, nil, map[string]any{
				"idempotency_key": rand.Text(), "subscription": wanted,
			}, &reply)
			if key := reply.Subscription.Key; key != "" {
				hook.Settings = map[string]string{keySetting: key}
			} else if answer.Issue == nil {
				answer.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
			}
			return hook, answer, err
		},
		Update: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			return call(ctx, http.MethodPut, subscriptions+"/"+hook.ID, nil, map[string]any{"subscription": wanted}, nil)
		},
		Delete: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			return call(ctx, http.MethodDelete, subscriptions+"/"+hook.ID, nil, nil, nil)
		},
		// The list leaves the key out.
		Settings: func(ctx context.Context, id string) (map[string]string, exchange.Answer, error) {
			var reply struct{ Subscription subscription }
			answer, err := call(ctx, http.MethodGet, subscriptions+"/"+id, nil, nil, &reply)
			if reply.Subscription.Key == "" {
				return nil, answer, err
			}
			return map[string]string{keySetting: reply.Subscription.Key}, answer, err
		},
	})
}
