package insales

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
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
	s, issue := shopOf(req.GetCredentials())
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ResolveNotificationResponse{Issue: issue}, nil
	}
	var row orderRecord
	status, issue, err := a.call(ctx, s, http.MethodGet, "/admin/orders/"+reference.GetId()+".json", nil, nil, &row)
	if err == nil && status == http.StatusNotFound {
		return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{
			Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND,
		}}, nil
	}
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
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

type webhook struct {
	ID      int64
	Topic   string
	Address string
}

// bare is an address without the token.
func bare(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return address
	}
	query := parsed.Query()
	query.Del(tokenParameter)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

// SetTopicSubscription keeps one webhook of each order topic to the address, with a secret token, or
// none. A webhook to the same address with another token is removed.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	answer := func(issue v1.CheckIssue, err error) (*v1.TopicSubscriptionResponse, error) {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	if req.GetTopicId() != ordersTopic {
		return answer(v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED, nil)
	}
	s, issue := shopOf(req.GetCredentials())
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return answer(issue, nil)
	}
	// The credentials must be of the connected store.
	if s.host != req.GetAccountId() {
		return answer(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil)
	}
	secret := req.GetVerificationSettings()[tokenSetting]
	if secret == "" && req.GetActive() {
		secret = rand.Text()
	}
	wanted, err := url.Parse(req.GetUrl())
	if err != nil {
		return nil, errResponse
	}
	query := wanted.Query()
	query.Set(tokenParameter, secret)
	wanted.RawQuery = query.Encode()
	var hooks []webhook
	_, issue, err = a.call(ctx, s, http.MethodGet, "/admin/webhooks.json", nil, nil, &hooks)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return answer(issue, err)
	}
	present := make(map[string]bool)
	for _, hook := range hooks {
		if bare(hook.Address) != bare(req.GetUrl()) {
			continue
		}
		if req.GetActive() && !present[hook.Topic] && hook.Address == wanted.String() && slices.Contains(orderTopics, hook.Topic) {
			present[hook.Topic] = true
			continue
		}
		status, issue, err := a.call(ctx, s, http.MethodDelete, "/admin/webhooks/"+strconv.FormatInt(hook.ID, 10)+".json", nil, nil, nil)
		if err != nil || (issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && status != http.StatusNotFound) {
			return answer(issue, err)
		}
	}
	if !req.GetActive() {
		return answer(v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil)
	}
	// The token comes beside an issue too, for a webhook that carries it may have been made.
	response := &v1.TopicSubscriptionResponse{VerificationSettings: map[string]string{tokenSetting: secret}}
	for _, topic := range orderTopics {
		if present[topic] {
			continue
		}
		values := map[string]any{"webhook": map[string]string{"address": wanted.String(), "topic": topic, "format_type": "json"}}
		status, issue, err := a.call(ctx, s, http.MethodPost, "/admin/webhooks.json", nil, values, nil)
		if err != nil {
			return nil, err
		}
		if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			// The store refuses an address it will not post to.
			if status == http.StatusBadRequest || status == http.StatusUnprocessableEntity {
				issue = v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
			}
			response.Issue = issue
			return response, nil
		}
	}
	return response, nil
}
