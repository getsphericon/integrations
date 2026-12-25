package wix

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/golang-jwt/jwt/v5"
)

const (
	orderReference = "order"

	// Wix repeats a failed delivery for some two days, with the data of the time of the event.
	maxEventAge  = 72 * time.Hour
	maxClockSkew = 5 * time.Minute
)

// Wix has no event for a paid order. These see every order that is paid, at once or later, cancelled
// or refunded.
var orderEvents = []string{
	"wix.ecom.v1.order_approved",
	"wix.ecom.v1.order_payment_status_updated",
	"wix.ecom.v1.order_canceled",
	"wix.ecom.v1.order_transactions_refund_completed",
}

// publicKey reads the app's key as the dashboard shows it, as one line of it, or as base64 of it, the
// form Wix's SDK also takes.
func publicKey(typed string) *rsa.PublicKey {
	text := strings.TrimSpace(typed)
	if decoded, err := base64.StdEncoding.DecodeString(text); err == nil && strings.HasPrefix(string(decoded), "-----BEGIN") {
		text = string(decoded)
	}
	text = strings.ReplaceAll(strings.ReplaceAll(text, "-----BEGIN PUBLIC KEY-----", ""), "-----END PUBLIC KEY-----", "")
	der, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(strings.ReplaceAll(text, `\n`, " ")), ""))
	if err != nil {
		return nil
	}
	parsed, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil
	}
	key, _ := parsed.(*rsa.PublicKey)
	return key
}

// VerifyCallback checks the token Wix signed with the app's key and names the order it is about. The
// site is bound by ResolveNotification, which reads the order from the account's site: the token names
// only the app's installation, which no API key can tell from another.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	outcome := func(outcome v1.CallbackOutcome) (*v1.VerifyCallbackResponse, error) {
		return &v1.VerifyCallbackResponse{Outcome: outcome}, nil
	}
	key := publicKey(req.GetSettings()[publicKeySetting])
	if key == nil {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	var claims struct {
		Data string `json:"data"`
		jwt.RegisteredClaims
	}
	_, err := jwt.ParseWithClaims(strings.TrimSpace(string(req.GetBody())), &claims,
		func(*jwt.Token) (any, error) { return key, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()}), jwt.WithLeeway(maxClockSkew))
	if err != nil {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	if req.GetMethod() != http.MethodPost {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	var envelope struct{ EventType, Data string }
	if json.Unmarshal([]byte(claims.Data), &envelope) != nil || envelope.EventType == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	if !slices.Contains(orderEvents, envelope.EventType) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED)
	}
	var event struct {
		ID          string
		EntityID    string
		EventTime   time.Time
		ActionEvent struct {
			Body struct{ OrderID string }
		}
	}
	if json.Unmarshal([]byte(envelope.Data), &event) != nil || event.EventTime.IsZero() || !guid.MatchString(event.ID) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	// A token need not expire, so the time of the event bounds how long it is taken.
	if age := time.Since(event.EventTime); age > maxEventAge || age < -maxClockSkew {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	order := event.EntityID
	// The events of an order's payments name it in their body too.
	if event.ActionEvent.Body.OrderID != "" {
		order = event.ActionEvent.Body.OrderID
	}
	if !guid.MatchString(order) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	return &v1.VerifyCallbackResponse{
		Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result: &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
			NotificationReferences: []*v1.NotificationReference{{Kind: orderReference, Id: order, DeliveryId: "event:" + event.ID}},
		}},
	}, nil
}

// ResolveNotification reads the order a webhook named from the account's site, as the import reads it.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	reference := req.GetReference()
	if reference.GetKind() != orderReference || !guid.MatchString(reference.GetId()) {
		return nil, errResponse
	}
	failed := func(issue v1.CheckIssue, err error) (*v1.ResolveNotificationResponse, error) {
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	}
	s, ok := siteOf(req.GetCredentials())
	if !ok || s.id != req.GetAccountId() {
		return failed(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil)
	}
	var reply struct{ Order orderRecord }
	status, issue, err := a.call(ctx, s, http.MethodGet, orderPath+reference.GetId(), nil, &reply)
	// An order of another site is not found in this one.
	if err == nil && status == http.StatusNotFound {
		return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{
			Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND,
		}}, nil
	}
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return failed(issue, err)
	}
	row := reply.Order
	if row.ID != reference.GetId() {
		return nil, errResponse
	}
	if !row.wasPaid() {
		return ignore("the order was not paid"), nil
	}
	if row.BuyerInfo.Email == "" {
		return ignore("the order names no one"), nil
	}
	var ids []string
	if row.wasRefunded() {
		ids = []string{row.ID}
	}
	refunds, issue, err := a.refunds(ctx, s, ids)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return failed(issue, err)
	}
	if _, read := refunds[row.ID]; row.wasRefunded() && !read {
		return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{
			Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED,
		}}, nil
	}
	order, _ := row.normalized(refunds[row.ID])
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
