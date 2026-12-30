package woocommerce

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
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/webhooks"
	"github.com/getsphericon/integrations/webhookhmac"
)

const (
	signatureHeader = "X-WC-Webhook-Signature"
	topicHeader     = "X-WC-Webhook-Topic"
	webhooksPerPage = 100
)

// WooCommerce has no topic for a paid order. These two together see every order that becomes paid,
// one created already paid or paid later, and every later change of it, a refund or a cancellation
// included.
var orderTopics = []string{"order.created", "order.updated"}

var (
	signature = webhookhmac.Scheme{SignatureHeader: signatureHeader, Encoding: webhookhmac.Base64}
	// ping is what WooCommerce posts, unsigned, to the address of a new webhook.
	ping = regexp.MustCompile(`^webhook_id=[0-9]+$`)
)

func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	outcome := func(outcome v1.CallbackOutcome) (*v1.VerifyCallbackResponse, error) {
		return &v1.VerifyCallbackResponse{Outcome: outcome}, nil
	}
	// The ping has nothing to act on, and refusing it would show the member a broken webhook.
	if req.GetMethod() == http.MethodPost && ping.Match(req.GetBody()) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED)
	}
	// WooCommerce signs no time. A delivery sent again states the order as it was then, and the caller
	// records nothing of it twice.
	if !signature.Verify(req, req.GetSettings()[webhookSecret], time.Time{}) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	if req.GetMethod() != http.MethodPost {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	if !slices.Contains(orderTopics, header(req, topicHeader)) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED)
	}
	var row orderRecord
	if json.Unmarshal(req.GetBody(), &row) != nil || row.ID <= 0 || row.Status == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	// Failures in a row turn the webhook off, so an order that is not a paid fact, or one the contract
	// cannot hold, is not one. The import names the latter.
	if !row.wasPaid() {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED)
	}
	order, _, _ := row.normalized()
	if order == nil {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED)
	}
	// WooCommerce gives every delivery a new id, so what it carries identifies it.
	id, err := deliveryID(order)
	if err != nil {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE)
	}
	return &v1.VerifyCallbackResponse{
		Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result: &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
			Operations: []*v1.EventSourceResult{{Operation: &v1.EventSourceResult_Order{Order: order}}},
			DeliveryId: id,
		}},
	}, nil
}

func header(req *v1.VerifyCallbackRequest, name string) string {
	for _, h := range req.GetHeaders() {
		if strings.EqualFold(h.GetName(), name) && len(h.GetValues()) == 1 {
			return string(h.GetValues()[0])
		}
	}
	return ""
}

// SetTopicSubscription keeps one active webhook of each order topic at the address, signing with the
// present secret, or none. The store does not tell a webhook's secret, and turns a failing webhook
// off, so a present one is written again each time.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	if req.GetTopicId() != ordersTopic {
		return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	s, ok := storeOf(req.GetAccount().GetCredentials().GetValues())
	if !ok {
		return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	secret := req.GetVerificationSettings()[webhookSecret]
	if req.GetActive() && secret == "" {
		return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}}, nil
	}
	return webhooks.Reconcile(ctx, webhooks.Subscription{Address: req.GetUrl(), Active: req.GetActive(), Events: orderTopics}, webhooks.Service{
		List: webhooks.Pages(func(ctx context.Context, page int) ([]webhooks.Hook, bool, exchange.Answer, error) {
			var rows []struct {
				ID    int64
				Topic string
				URL   string `json:"delivery_url"`
			}
			answer, err := a.call(ctx, s, http.MethodGet, "/webhooks",
				url.Values{"per_page": {strconv.Itoa(webhooksPerPage)}, "page": {strconv.Itoa(page)}, "orderby": {"id"}, "order": {"asc"}}, nil, &rows)
			hooks := make([]webhooks.Hook, len(rows))
			for i, row := range rows {
				hooks[i] = webhooks.Hook{ID: strconv.FormatInt(row.ID, 10), Address: row.URL, Event: row.Topic, State: webhooks.Outdated}
			}
			return hooks, len(rows) == webhooksPerPage, answer, err
		}),
		Create: func(ctx context.Context, hook webhooks.Hook) (webhooks.Hook, exchange.Answer, error) {
			answer, err := a.call(ctx, s, http.MethodPost, "/webhooks", nil, map[string]string{
				"name": "Sphericon " + hook.Event, "secret": secret, "status": "active", "topic": hook.Event, "delivery_url": hook.Address,
			}, nil)
			return hook, answer, err
		},
		Update: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			return a.call(ctx, s, http.MethodPut, "/webhooks/"+hook.ID, nil, map[string]string{
				"name": "Sphericon " + hook.Event, "secret": secret, "status": "active",
			}, nil)
		},
		Delete: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			return a.call(ctx, s, http.MethodDelete, "/webhooks/"+hook.ID, url.Values{"force": {"true"}}, nil, nil)
		},
	})
}
