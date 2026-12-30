package smtp_test

import (
	"cmp"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/smtp"
)

// The body is the samples of SendGrid's event reference, with example.com people and the caller's
// Message-ID as smtp-id.
const (
	sentID = "<om-7@example.com>"

	sendgridBatch = `[
{"email":"Member@example.com","timestamp":1513299569,"smtp-id":"<om-7@example.com>","event":"delivered","category":"cat facts","sg_event_id":"delivered-1","sg_message_id":"14c5d75ce93.dfd.64b469.filter0001.16648.5515E0B88.0","response":"250 OK","sphericon-origin":"test"},
{"email":"member@example.com","timestamp":1513299569,"smtp-id":"<om-7@example.com>","event":"bounce","sg_event_id":"bounce-1","reason":"500 unknown recipient","status":"5.0.0","type":"bounce"},
{"email":"member@example.com","timestamp":1513299569,"smtp-id":"<om-7@example.com>","event":"bounce","sg_event_id":"blocked-1","reason":"500 unknown recipient","status":"5.0.0","type":"blocked"},
{"email":"member@example.com","domain":"example.com","timestamp":1513299569,"smtp-id":"<om-7@example.com>","event":"deferred","sg_event_id":"deferred-1","response":"400 try again later","attempt":"5"},
{"email":"member@example.com","timestamp":1513299569,"smtp-id":"<om-7@example.com>","event":"dropped","sg_event_id":"dropped-1","reason":"Bounced Address","status":"5.0.0"},
{"email":"member@example.com","timestamp":1513299569,"smtp-id":"<om-7@example.com>","event":"spamreport","sg_event_id":"spam-1"},
{"email":"member@example.com","timestamp":1513299569,"event":"open","sg_event_id":"open-1"},
{"event":"account_status_change","sg_event_id":"account-1","timestamp":1513299569,"type":"compliance_suspend"},
{"email":"member@example.com","event":"something_new","sg_event_id":"new-1","timestamp":1513299569}
]`
)

type relayHarness struct {
	sendgridKey *ecdsa.PrivateKey
	sendgridPub string
}

func newRelayHarness(t *testing.T) relayHarness {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return relayHarness{sendgridKey: key, sendgridPub: base64.StdEncoding.EncodeToString(der)}
}

func callback(provider string, credentials map[string]string, body string, headers ...string) *v1.VerifyCallbackRequest {
	req := &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: provider, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}, Method: "POST", Body: []byte(body),
	}
	for i := 0; i < len(headers); i += 2 {
		req.Headers = append(req.Headers, &v1.CallbackHeader{Name: headers[i], Values: [][]byte{[]byte(headers[i+1])}})
	}
	return req
}

func (h relayHarness) sendgrid(t *testing.T, body string, at time.Time) *v1.VerifyCallbackRequest {
	t.Helper()
	timestamp := strconv.FormatInt(at.Unix(), 10)
	digest := sha256.Sum256([]byte(timestamp + body))
	signature, err := ecdsa.SignASN1(rand.Reader, h.sendgridKey, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return callback(smtp.SendGridID, map[string]string{"verificationKey": h.sendgridPub}, body,
		"X-Twilio-Email-Event-Webhook-Signature", base64.StdEncoding.EncodeToString(signature),
		"X-Twilio-Email-Event-Webhook-Timestamp", timestamp)
}

// eachExecutor runs a check embedded, over gRPC, and through the plain SMTP relay that reads the
// same callbacks.
func eachExecutor(t *testing.T, adapter integrations.Provider, check func(t *testing.T, verify func(*v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse)) {
	t.Helper()
	registry := executor.NewRegistry()
	for _, provider := range []integrations.Provider{
		smtp.New(smtp.Connection{}, false), adapter,
	} {
		if err := registry.Register(provider); err != nil {
			t.Fatal(err)
		}
	}
	remote := integrationstest.Remote(t, registry)
	for mode, executor := range map[string]integrations.CallbackExecutor{"embedded": registry, "remote": remote, "relay": registry} {
		t.Run(mode, func(t *testing.T) {
			check(t, func(req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
				t.Helper()
				if mode == "relay" {
					req.Settings, req.Account.ProviderId = map[string]string{"adapter": req.Account.ProviderId}, smtp.ID
					defer func() { req.Account.ProviderId = req.Settings["adapter"] }()
				}
				out, err := executor.VerifyCallback(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				return out
			})
		})
	}
}

type reported struct {
	id     string
	status v1.DeliveryStatus
	hard   bool
	// messageID is sentID when empty.
	messageID string
}

func assertNotices(t *testing.T, out *v1.VerifyCallbackResponse, want ...reported) {
	t.Helper()
	notices := out.GetNotices().GetNotices()
	if out.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(notices) != len(want) || out.GetSignedNonce() != "" {
		t.Fatalf("got %v", out)
	}
	for i, n := range notices {
		expected := want[i]
		expected.messageID = cmp.Or(expected.messageID, sentID)
		got := reported{n.GetEventId(), n.GetStatus(), n.GetEmail().GetHardBounce(), n.GetMessageId()}
		if got != expected || n.GetDestination() != "member@example.com" {
			t.Errorf("notice %d is %v, want %v", i, n, want[i])
		}
	}
}

const (
	delivered  = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
	bounced    = v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED
	delayed    = v1.DeliveryStatus_DELIVERY_STATUS_DELAYED
	dropped    = v1.DeliveryStatus_DELIVERY_STATUS_DROPPED
	complained = v1.DeliveryStatus_DELIVERY_STATUS_COMPLAINT
)

func TestSendGridCallbacks(t *testing.T) {
	h := newRelayHarness(t)
	eachExecutor(t, smtp.NewSendGrid(smtp.Connection{}, false), func(t *testing.T, verify func(*v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse) {
		out := verify(h.sendgrid(t, sendgridBatch, time.Now()))
		assertNotices(t, out,
			reported{id: "delivered-1", status: delivered, hard: false}, reported{id: "bounce-1", status: bounced, hard: true},
			reported{id: "blocked-1", status: bounced, hard: false}, reported{id: "deferred-1", status: delayed, hard: false},
			reported{id: "dropped-1", status: dropped, hard: false}, reported{id: "spam-1", status: complained, hard: false})
		first := out.GetNotices().GetNotices()
		if !first[0].GetEmail().GetTestSend() || first[1].GetEmail().GetTestSend() || first[1].GetEmail().GetEnhancedStatusCode() != "5.0.0" {
			t.Errorf("unexpected details: %v", first[:2])
		}
		// A retry is the same callback again.
		assertNotices(t, verify(h.sendgrid(t, `[{"email":"member@example.com","event":"delivered","sg_event_id":"e","smtp-id":"om-7@example.com"}]`, time.Now().Add(-24*time.Hour))),
			reported{id: "e", status: delivered, hard: false})

		forged := h.sendgrid(t, sendgridBatch, time.Now())
		forged.Body = []byte(strings.Replace(sendgridBatch, "delivered-1", "delivered-2", 1))
		otherKey := newRelayHarness(t).sendgrid(t, `[]`, time.Now())
		otherKey.Account.Access = integrations.ByCredentials(map[string]string{"verificationKey": h.sendgridPub})
		assertOutcomes(t, verify, map[*v1.VerifyCallbackRequest]v1.CallbackOutcome{
			forged: unauthentic,
			h.sendgrid(t, sendgridBatch, time.Now().Add(-26*time.Hour)):  unauthentic,
			h.sendgrid(t, sendgridBatch, time.Now().Add(10*time.Minute)): unauthentic,
			otherKey:                        unauthentic,
			h.sendgrid(t, `[]`, time.Now()): verified,
			callback(smtp.SendGridID, map[string]string{"verificationKey": h.sendgridPub}, `[]`): unauthentic,
			h.sendgrid(t, `{`, time.Now()): malformed,
		})
	})
}

const (
	verified    = v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
	unauthentic = v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
	malformed   = v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
)

func assertOutcomes(t *testing.T, verify func(*v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse, want map[*v1.VerifyCallbackRequest]v1.CallbackOutcome) {
	t.Helper()
	for req, outcome := range want {
		if out := verify(req); out.GetOutcome() != outcome || out.GetNotices() != nil {
			t.Errorf("%s: got %v, want %v", req.GetBody(), out, outcome)
		}
	}
}

// An event that cannot be read does not hold back the ones beside it.
func TestSendGridReadsEachEventByItself(t *testing.T) {
	h := newRelayHarness(t)
	const complaint = `{"email":"member@example.com","smtp-id":"<om-7@example.com>","event":"spamreport","sg_event_id":"spam-1"}`
	eachExecutor(t, smtp.NewSendGrid(smtp.Connection{}, false), func(t *testing.T, verify func(*v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse) {
		for _, bad := range []string{
			`{"event":"delivered","email":"member@example.com","sg_event_id":7}`,
			`{"event":"delivered","email":"member@example.com"}`,
			`{"event":"delivered","email":"redacted","sg_event_id":"e"}`,
			`{"event":42}`, `"text"`,
			// Nothing of an ignored event is read but its name.
			`{"event":"open","sg_event_id":7,"email":["x"]}`,
		} {
			assertNotices(t, verify(h.sendgrid(t, "["+bad+","+complaint+"]", time.Now())),
				reported{id: "spam-1", status: complained})
		}
		if out := verify(h.sendgrid(t, `[{"event":"delivered"},{"event":42}]`, time.Now())); out.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE {
			t.Errorf("a batch nothing can be read of: %v", out)
		}
	})
}

// A bounce is hard only when nothing says it is about the sender or the content.
func TestSendGridBounceClassification(t *testing.T) {
	h := newRelayHarness(t)
	eachExecutor(t, smtp.NewSendGrid(smtp.Connection{}, false), func(t *testing.T, verify func(*v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse) {
		for classification, hard := range map[string]bool{
			"": true, "Invalid Address": true, "Technical": false, "Content": false, "Reputation": false,
			"Frequency/Volume": false, "Mailbox Unavailable": false, "Unclassified": false,
		} {
			body := `[{"email":"member@example.com","smtp-id":"<om-7@example.com>","event":"bounce","type":"bounce","sg_event_id":"b","bounce_classification":"` + classification + `"}]`
			assertNotices(t, verify(h.sendgrid(t, body, time.Now())), reported{id: "b", status: bounced, hard: hard})
		}
	})
}
