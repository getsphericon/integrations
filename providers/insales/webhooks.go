package insales

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/webhooks"
	"net/http"
	"net/url"
	"regexp"
	"strconv"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const (
	orderReference = "order"
	tokenParameter = "token"
)

// InSales has no topic for a paid order. These two see every order that becomes paid and every later
// change of it.
var orderTopics = []string{"orders/create", "orders/update"}

var orderID = regexp.MustCompile(`^[1-9][0-9]{0,17}$`)

// VerifyCallback checks the token of the address. InSales signs nothing, so the body gives only the id
// of an order, which is then read from the store.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	outcome := func(outcome v1.CallbackOutcome) (*v1.VerifyCallbackResponse, error) {
		return &v1.VerifyCallbackResponse{Outcome: outcome}, nil
	}
	secret := req.GetSettings()[tokenSetting]
	address, err := url.Parse(req.GetUrl())
	if err != nil || secret == "" || subtle.ConstantTimeCompare([]byte(address.Query().Get(tokenParameter)), []byte(secret)) != 1 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	var input struct{ ID json.RawMessage }
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &input) != nil || !orderID.MatchString(string(input.ID)) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	sum := sha256.Sum256(req.GetBody())
	return &v1.VerifyCallbackResponse{
		Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result: &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
			NotificationReferences: []*v1.NotificationReference{{
				Kind: orderReference, Id: string(input.ID), DeliveryId: "order:" + hex.EncodeToString(sum[:]),
			}},
		}},
	}, nil
}

// ResolveNotification reads the order a webhook named, as the import reads it.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	reference := req.GetReference()
	if reference.GetKind() != orderReference || !orderID.MatchString(reference.GetId()) {
		return nil, errResponse
	}
	s, issue := shopOf(req.GetAccount().GetCredentials().GetValues())
	if issue != nil {
		return &v1.ResolveNotificationResponse{Issue: issue}, nil
	}
	// The credentials must be of the connected store.
	if s.host != req.GetAccount().GetId() {
		return &v1.ResolveNotificationResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	var row orderRecord
	status, issue, err := a.call(ctx, s, http.MethodGet, "/admin/orders/"+reference.GetId()+".json", nil, nil, &row)
	if err == nil && status == http.StatusNotFound {
		return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{
			Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND,
		}}, nil
	}
	if err != nil || issue != nil {
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	}
	if strconv.FormatInt(row.ID, 10) != reference.GetId() {
		return nil, errResponse
	}
	if !row.wasPaid() {
		return ignore("the order was not paid"), nil
	}
	order, _, _ := row.normalized()
	if order == nil {
		// The import names it.
		return ignore("the order cannot be recorded"), nil
	}
	return operations(&v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: order}}), nil
}

func ignore(reason string) *v1.ResolveNotificationResponse {
	return operations(&v1.EventSourceResult{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}})
}

func operations(item *v1.EventSourceResult) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{
		Operations: &v1.NotificationOperations{Items: []*v1.EventSourceResult{item}},
	}}
}

// SetTopicSubscription keeps one webhook of each order topic to the address, with a secret token, or
// none.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	if req.GetTopicId() != ordersTopic {
		return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	s, issue := shopOf(req.GetAccount().GetCredentials().GetValues())
	if issue != nil {
		return &v1.TopicSubscriptionResponse{Issue: issue}, nil
	}
	// The credentials must be of the connected store.
	if s.host != req.GetAccount().GetId() {
		return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	want := webhooks.Subscription{
		Address: req.GetUrl(), Active: req.GetActive(), Events: orderTopics,
		Token: webhooks.Token{Name: tokenParameter, Secret: req.GetVerificationSettings()[tokenSetting]},
	}
	return webhooks.Reconcile(ctx, want, webhooks.Service{
		List: func(ctx context.Context, _ string) ([]webhooks.Hook, string, exchange.Answer, error) {
			var rows []struct {
				ID      int64
				Topic   string
				Address string
			}
			status, issue, err := a.call(ctx, s, http.MethodGet, "/admin/webhooks.json", nil, nil, &rows)
			hooks := make([]webhooks.Hook, len(rows))
			for i, row := range rows {
				hooks[i] = webhooks.Hook{ID: strconv.FormatInt(row.ID, 10), Address: row.Address, Event: row.Topic}
			}
			return hooks, "", exchange.Answer{Status: status, Issue: issue}, err
		},
		Create: func(ctx context.Context, hook webhooks.Hook) (webhooks.Hook, exchange.Answer, error) {
			status, issue, err := a.call(ctx, s, http.MethodPost, "/admin/webhooks.json", nil,
				map[string]any{"webhook": map[string]string{"address": hook.Address, "topic": hook.Event, "format_type": "json"}}, nil)
			return hook, exchange.Answer{Status: status, Issue: issue}, err
		},
		Delete: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			status, issue, err := a.call(ctx, s, http.MethodDelete, "/admin/webhooks/"+hook.ID+".json", nil, nil, nil)
			return exchange.Answer{Status: status, Issue: issue}, err
		},
	})
}
