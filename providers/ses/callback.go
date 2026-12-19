package ses

import (
	"context"
	"crypto/subtle"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

var (
	errCertificateUnavailable = errors.New("SES signing certificate unavailable")
	errUnreadable             = errors.New("verified SES event is unreadable")
)

type certificateFunc func(context.Context, string) (*x509.Certificate, error)

func (f certificateFunc) Certificate(ctx context.Context, rawURL string) (*x509.Certificate, error) {
	return f(ctx, rawURL)
}

// WithCertificates injects a certificate source for controlled fixtures.
func (a *Adapter) WithCertificates(certs Certificates) *Adapter {
	copy := *a
	copy.certs = certs
	return &copy
}

func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if req.GetProviderId() != ID {
		return callback(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	if len(req.GetBody()) > 1<<20 {
		return callback(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	// The Inbound adapter the sender reads with is named by the setting `adapter`.
	switch req.GetSettings()["adapter"] {
	case "sns":
		var msg SNSMessage
		if err := json.Unmarshal(req.GetBody(), &msg); err != nil {
			return callback(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
		}
		certs := a.certs
		if certs == nil {
			certs = certificateFunc(a.fetchSNSCertificate)
		}
		if err := verifySNS(ctx, certs, &msg, req.GetSettings()["topic"]); err != nil {
			if errors.Is(err, errCertificateUnavailable) {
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
	credentials := req.GetCredentials()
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
