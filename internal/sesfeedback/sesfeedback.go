// Package sesfeedback reads what Amazon SES reports of the mail it sent, for the adapter of SES and for a plain
// SMTP relay that sends through it.
package sesfeedback

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/sns"
)

var (
	errCertificateUnavailable = errors.New("SES signing certificate unavailable")
	errUnreadable             = errors.New("verified SES event is unreadable")
)

// The settings of the Inbound adapters. Their names are the `adapter` setting VerifyCallback reads;
// a field marked `writeOnly` is a secret, and VerifyCallback reads it from the credentials under
// its name, with the value being retired under "previous" and the name capitalized.
const (
	snsSchema             = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["topic"],"properties":{"topic":{"type":"string","title":"SNS topic ARN","description":"The Amazon SNS topic your SES events are published to, in the form arn:aws:sns:<region>:<account>:<name>.","pattern":"^arn:aws[a-z-]*:sns:[a-z0-9-]+:\\d+:[A-Za-z0-9_-]+$"}}}`
	eventPublishingSchema = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["user","password"],"properties":{"user":{"type":"string","title":"User name","description":"The user name the events are posted with by HTTP basic auth.","minLength":1},"password":{"type":"string","title":"Password","description":"The password the events are posted with by HTTP basic auth.","writeOnly":true}}}`
)

// originHeaders are the headers SES echoes in its event, where a Test send's origin is read from.
var originHeaders = []*v1.EchoHeader{{Name: "X-SES-MESSAGE-TAGS", Value: "sphericon-origin={origin}"}}

// InboundAdapters are the ways SES hands its events over: in an SNS notification, and posted over HTTP by its
// event publishing.
func InboundAdapters() []*v1.InboundAdapter {
	return []*v1.InboundAdapter{
		{Name: "sns", SigningScheme: "sns-signature", SecretSchemaJson: snsSchema, OriginHeaders: originHeaders},
		{Name: "eventPublishing", SigningScheme: "basic-auth", SecretSchemaJson: eventPublishingSchema, OriginHeaders: originHeaders},
	}
}

// RequestHeaders are those VerifyCallback reads.
func RequestHeaders() []string { return []string{"Authorization"} }

// Reader verifies and reads a callback of SES.
type Reader struct{ sns *sns.Verifier }

func New(verifier *sns.Verifier) *Reader { return &Reader{sns: verifier} }

// VerifyCallback does not look at the provider of the request, which is the caller's own.
func (r *Reader) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if len(req.GetBody()) > 1<<20 {
		return callback(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	// The Inbound adapter the sender reads with is named by the setting `adapter`.
	switch req.GetSettings()["adapter"] {
	case "sns":
		var msg sns.Message
		if err := json.Unmarshal(req.GetBody(), &msg); err != nil {
			return callback(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
		}
		if err := r.sns.Verify(ctx, &msg, req.GetSettings()["topic"]); err != nil {
			if errors.Is(err, sns.ErrCertificateUnavailable) {
				return nil, errCertificateUnavailable
			}
			return callback(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
		}
		switch msg.Type {
		case "Notification":
			return checkedEvent(msg.MessageID, []byte(msg.Message)), nil
		case "SubscriptionConfirmation":
			return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, Result: &v1.VerifyCallbackResponse_ConfirmationUrl{ConfirmationUrl: msg.SubscribeURL}}, nil
		default:
			return callback(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED), nil
		}
	case "eventPublishing":
		if !authenticated(req) {
			return callback(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
		}
		var msg struct {
			ID     string          `json:"id"`
			Detail json.RawMessage `json:"detail"`
		}
		if err := json.Unmarshal(req.GetBody(), &msg); err != nil || msg.ID == "" || len(msg.Detail) == 0 {
			return callback(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
		}
		return checkedEvent(msg.ID, msg.Detail), nil
	default:
		return callback(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
}

func callback(outcome v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: outcome}
}

func authenticated(req *v1.VerifyCallbackRequest) bool {
	header := make(http.Header)
	for _, field := range req.GetHeaders() {
		if strings.EqualFold(field.GetName(), "Authorization") {
			for _, value := range field.GetValues() {
				header.Add("Authorization", string(value))
			}
		}
	}
	user, password, ok := (&http.Request{Header: header}).BasicAuth()
	if !ok || user == "" || password == "" {
		return false
	}
	credentials := req.GetAccount().GetCredentials().GetValues()
	userOK := subtle.ConstantTimeCompare([]byte(user), []byte(credentials["user"]))
	passwordOK := subtle.ConstantTimeCompare([]byte(password), []byte(credentials["password"])) |
		subtle.ConstantTimeCompare([]byte(password), []byte(credentials["previousPassword"]))
	return userOK&passwordOK == 1
}

type noticeBuilder struct {
	notices []*v1.DeliveryNotice
}

func (b *noticeBuilder) Notice(n *v1.DeliveryNotice) error {
	if n.GetEventId() == "" || len(n.GetEventId()) > 255 || len(b.notices) >= 100 {
		return errUnreadable
	}
	n.Destination = strings.ToLower(strings.TrimSpace(n.Destination))
	reason := []rune(strings.TrimSpace(n.GetEmail().GetReason()))
	n.Email.Reason = string(reason[:min(len(reason), 500)])
	b.notices = append(b.notices, n)
	return nil
}

func checkedEvent(id string, body []byte) *v1.VerifyCallbackResponse {
	result, err := readEvent(id, body)
	if err != nil {
		return callback(v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE)
	}
	return result
}
