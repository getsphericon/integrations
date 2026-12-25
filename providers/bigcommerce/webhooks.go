package bigcommerce

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const (
	// secretHeader is a header of the webhook's own, which BigCommerce sends back with every delivery.
	secretHeader    = "X-Webhook-Secret"
	orderReference  = "order"
	webhooksPerPage = 250
)

// BigCommerce has no topic for a paid order. These see every order created already paid or paid
// later, and every later change of it, a refund included.
var orderScopes = []string{"store/order/created", "store/order/updated", "store/order/refund/created"}

var orderID = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)

// VerifyCallback names the order a webhook is about: the body says nothing else of it.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	outcome := func(outcome v1.CallbackOutcome) (*v1.VerifyCallbackResponse, error) {
		return &v1.VerifyCallbackResponse{Outcome: outcome}, nil
	}
	secret := req.GetSettings()[webhookSecret]
	if secret == "" || subtle.ConstantTimeCompare([]byte(header(req, secretHeader)), []byte(secret)) != 1 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	if req.GetMethod() != http.MethodPost {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	var input struct {
		Scope string
		// Another scope names its record by a string.
		Data struct{ ID json.RawMessage }
	}
	if json.Unmarshal(req.GetBody(), &input) != nil || input.Scope == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	if !slices.Contains(orderScopes, input.Scope) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED)
	}
	if !orderID.MatchString(string(input.Data.ID)) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	// The payload's hash is the same for every change of an order, so it is the whole body, with its
	// time, that tells one delivery from another.
	sum := sha256.Sum256(req.GetBody())
	return &v1.VerifyCallbackResponse{
		Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result: &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
			NotificationReferences: []*v1.NotificationReference{{
				Kind: orderReference, Id: string(input.Data.ID), DeliveryId: "order:" + hex.EncodeToString(sum[:]),
			}},
		}},
	}, nil
}

func header(req *v1.VerifyCallbackRequest, name string) string {
	var value string
	var found bool
	for _, h := range req.GetHeaders() {
		if strings.EqualFold(h.GetName(), name) {
			if found || len(h.GetValues()) != 1 {
				return ""
			}
			value, found = string(h.GetValues()[0]), true
		}
	}
	return value
}

// ResolveNotification reads the order a webhook named, as the import reads it.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	reference := req.GetReference()
	if reference.GetKind() != orderReference || !orderID.MatchString(reference.GetId()) {
		return nil, errResponse
	}
	failed := func(issue v1.CheckIssue, err error) (*v1.ResolveNotificationResponse, error) {
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	}
	s, ok := storeOf(req.GetCredentials())
	if !ok {
		return failed(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil)
	}
	notFound := &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{
		Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND,
	}}
	var row orderRecord
	status, issue, err := a.call(ctx, s, http.MethodGet, "/v2/orders/"+reference.GetId(), nil, nil, &row)
	if err == nil && status == http.StatusNotFound {
		return notFound, nil
	}
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return failed(issue, err)
	}
	if strconv.FormatInt(row.ID, 10) != reference.GetId() {
		return nil, errResponse
	}
	if !row.wasPaid() {
		return ignore("the order was not paid"), nil
	}
	var ids []string
	if row.wasRefunded() {
		ids = []string{reference.GetId()}
	}
	refunds, gone, issue, err := a.refunds(ctx, s, ids)
	if gone {
		return notFound, nil
	}
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return failed(issue, err)
	}
	lines, gone, issue, err := a.lines(ctx, s, row.ID)
	if gone {
		return notFound, nil
	}
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return failed(issue, err)
	}
	order, _ := row.normalized(lines, refunds[row.ID])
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
	ID          int64
	Scope       string
	Destination string
}

// SetTopicSubscription keeps one active webhook of each order scope at the address, sending the
// present secret, or none. The store lists only the webhooks of this API account. A present one is
// written again each time, which also turns back on one the store turned off.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	answer := func(issue v1.CheckIssue, err error) (*v1.TopicSubscriptionResponse, error) {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	if req.GetTopicId() != ordersTopic {
		return answer(v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED, nil)
	}
	s, ok := storeOf(req.GetCredentials())
	if !ok {
		return answer(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil)
	}
	secret := req.GetVerificationSettings()[webhookSecret]
	if req.GetActive() && secret == "" {
		return answer(v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, nil)
	}
	present := make(map[string]int64)
	var stale []int64
	for page, totalPages := 1, 1; page <= totalPages; page++ {
		var reply struct {
			Data []webhook
			Meta struct {
				Pagination struct {
					TotalPages int `json:"total_pages"`
				}
			}
		}
		query := url.Values{"limit": {strconv.Itoa(webhooksPerPage)}, "page": {strconv.Itoa(page)}}
		_, issue, err := a.call(ctx, s, http.MethodGet, "/v3/hooks", query, nil, &reply)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return answer(issue, err)
		}
		totalPages = min(reply.Meta.Pagination.TotalPages, 20)
		for _, hook := range reply.Data {
			if hook.Destination != req.GetUrl() {
				continue
			}
			if req.GetActive() && present[hook.Scope] == 0 && slices.Contains(orderScopes, hook.Scope) {
				present[hook.Scope] = hook.ID
				continue
			}
			stale = append(stale, hook.ID)
		}
	}
	if req.GetActive() {
		for _, scope := range orderScopes {
			method, path := http.MethodPost, "/v3/hooks"
			if id := present[scope]; id != 0 {
				method, path = http.MethodPut, "/v3/hooks/"+strconv.FormatInt(id, 10)
			}
			values := map[string]any{
				"scope": scope, "destination": req.GetUrl(), "is_active": true,
				"headers": map[string]string{secretHeader: secret},
			}
			status, issue, err := a.call(ctx, s, method, path, nil, values, nil)
			// Removed since the list was read.
			if method == http.MethodPut && status == http.StatusNotFound {
				status, issue, err = a.call(ctx, s, http.MethodPost, "/v3/hooks", nil, values, nil)
			}
			if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
				return answer(writeIssue(status, issue), err)
			}
		}
	}
	for _, id := range stale {
		status, issue, err := a.call(ctx, s, http.MethodDelete, "/v3/hooks/"+strconv.FormatInt(id, 10), nil, nil, nil)
		if err != nil || (issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && status != http.StatusNotFound) {
			return answer(writeIssue(status, issue), err)
		}
	}
	return answer(v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil)
}

// writeIssue reads the answer to a change made with a token that has just listed the webhooks: the
// store refuses an address it will not post to.
func writeIssue(status int, issue v1.CheckIssue) v1.CheckIssue {
	if status == http.StatusBadRequest || status == http.StatusUnprocessableEntity {
		return v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	}
	return issue
}
