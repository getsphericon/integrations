package integrationstest

import (
	"context"
	"errors"
	"strings"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// Email is an offline email adapter that records sends and returns fixed delivery facts.
type Email struct {
	ID                  string
	schema              string
	sends               chan *v1.SendEmailRequest
	loseAcknowledgement bool
}

func NewEmail(id, schema string, loseAcknowledgement bool) *Email {
	return &Email{ID: id, schema: schema, sends: make(chan *v1.SendEmailRequest, 10), loseAcknowledgement: loseAcknowledgement}
}

func (p Email) Sends() <-chan *v1.SendEmailRequest { return p.sends }

var installedEmail = NewEmail("fixture-installation-mail",
	`{"type":"object","required":["mailbox"],"x-identity":["mailbox"],"x-sender-name":"byline","properties":{"mailbox":{"type":"string"},"byline":{"type":"string"}}}`, true)

// InstalledEmail returns the shared adapter used by the module replacement
// and its caller so the installation test can observe delivery attempts.
func InstalledEmail() *Email { return installedEmail }

func (p Email) Provider() integrations.Provider {
	return integrations.Provider{Manifest: p.Manifest(), Email: p, Callbacks: p, Connection: p}
}

func (p Email) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId: p.ID, DisplayName: "Fixture mail", SettingsVersion: 1, SettingsVersionsRead: []uint32{1}, Maturity: v1.Maturity_MATURITY_STABLE,
		RequestHeaders:    []string{"X-Fixture-Signature"},
		Capabilities:      []v1.Capability{v1.Capability_CAPABILITY_EMAIL_SEND},
		AccountSchemaJson: `{"type":"object","required":["key"],"properties":{"key":{"type":"string","writeOnly":true}}}`,
		UseSchemasJson:    map[string]string{v1.Capability_CAPABILITY_EMAIL_SEND.String(): p.schema},
		InboundAdapters: []*v1.InboundAdapter{{
			Name: "delivery-report", SigningScheme: "hmac-sha256",
			SecretSchemaJson: `{"type":"object","required":["secret"],"properties":{"secret":{"type":"string","writeOnly":true}}}`,
		}},
	}
}

func (p Email) CheckConnection(context.Context, *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE,
		Features: []*v1.FeatureCheck{{
			Capability:   v1.Capability_CAPABILITY_EMAIL_SEND,
			Availability: v1.CheckState_CHECK_STATE_AVAILABLE,
		}},
	}, nil
}

func (p Email) SendEmail(_ context.Context, req *v1.SendEmailRequest) (*v1.SendEmailResponse, error) {
	select {
	case p.sends <- proto.CloneOf(req):
	default:
		return nil, errors.New("test did not read the delivery attempts")
	}
	switch req.GetEnvelopeTo()[0] {
	case "unanswered@example.com":
		if p.loseAcknowledgement {
			return &v1.SendEmailResponse{Result: &v1.SendResult{
				Outcome: v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN,
				FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
			}}, nil
		}
	case "revoked@example.com":
		return &v1.SendEmailResponse{Result: &v1.SendResult{
			Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED,
			FailureKind: v1.FailureKind_FAILURE_KIND_AUTHENTICATION,
		}}, nil
	}
	return &v1.SendEmailResponse{Result: &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}, MessageId: "receipt-123"}, nil
}

func (p Email) VerifyCallback(_ context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	for _, header := range req.GetHeaders() {
		if !strings.EqualFold(header.GetName(), "X-Fixture-Signature") || len(header.GetValues()) != 1 ||
			string(header.GetValues()[0]) != req.GetAccount().GetCredentials().GetValues()["secret"] {
			continue
		}
		return &v1.VerifyCallbackResponse{
			Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
			Result: &v1.VerifyCallbackResponse_Notices{Notices: &v1.DeliveryNotices{Notices: []*v1.DeliveryNotice{{
				EventId: "bounce-123", MessageId: "receipt-123", Destination: "subscriber@example.com",
				Status: v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED,
				Email:  &v1.EmailDeliveryDetails{HardBounce: true, SendingDomain: "mail.acme.com"},
			}}}},
		}, nil
	}
	return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}, nil
}
