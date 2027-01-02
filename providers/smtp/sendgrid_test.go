package smtp_test

import (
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
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/smtp"
	"github.com/stretchr/testify/require"
)

// The body is the samples of SendGrid's event reference, with example.com people and the caller's
// Message-ID as smtp-id.
const sendgridBatch = `[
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

// sendgridKey signs callbacks as the webhook of one account does.
type sendgridKey struct {
	private *ecdsa.PrivateKey
	// public is the verification key that SendGrid shows.
	public string
}

func newSendGridKey(t *testing.T) sendgridKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)
	return sendgridKey{private: key, public: base64.StdEncoding.EncodeToString(der)}
}

func (k sendgridKey) callback(t *testing.T, body string, at time.Time) *v1.VerifyCallbackRequest {
	t.Helper()
	timestamp := strconv.FormatInt(at.Unix(), 10)
	digest := sha256.Sum256([]byte(timestamp + body))
	signature, err := ecdsa.SignASN1(rand.Reader, k.private, digest[:])
	require.NoError(t, err)
	return callback(smtp.SendGridID, map[string]string{"verificationKey": k.public}, body,
		"X-Twilio-Email-Event-Webhook-Signature", base64.StdEncoding.EncodeToString(signature),
		"X-Twilio-Email-Event-Webhook-Timestamp", timestamp)
}

func TestSendGridCallbacks(t *testing.T) {
	key, another := newSendGridKey(t), newSendGridKey(t)
	const one = `[{"email":"member@example.com","event":"delivered","sg_event_id":"e","smtp-id":"om-7@example.com"}]`

	forged := key.callback(t, sendgridBatch, time.Now())
	forged.Body = []byte(strings.Replace(sendgridBatch, "delivered-1", "delivered-2", 1))
	// with is a callback to an account with these keys.
	with := func(request *v1.VerifyCallbackRequest, keys map[string]string) *v1.VerifyCallbackRequest {
		request.Account.Access = integrations.ByCredentials(keys)
		return request
	}
	eachExecutor(t, smtp.NewSendGrid(smtp.Connection{}, false), func(t *testing.T, verify verifier) {
		t.Run("a batch", func(t *testing.T) {
			assertNotices(t, verify(t, key.callback(t, sendgridBatch, time.Now())),
				reported{id: "delivered-1", status: delivered, test: true},
				reported{id: "bounce-1", status: bounced, hard: true, reason: "500 unknown recipient", code: "5.0.0"},
				reported{id: "blocked-1", status: bounced, reason: "500 unknown recipient", code: "5.0.0"},
				reported{id: "deferred-1", status: delayed, reason: "400 try again later"},
				reported{id: "dropped-1", status: dropped, reason: "Bounced Address"},
				reported{id: "spam-1", status: complained})
		})
		t.Run("a retry a day later", func(t *testing.T) {
			assertNotices(t, verify(t, key.callback(t, one, time.Now().Add(-24*time.Hour))), reported{id: "e", status: delivered})
		})
		t.Run("the key before this one", func(t *testing.T) {
			request := with(key.callback(t, one, time.Now()), map[string]string{"verificationKey": another.public, "previousVerificationKey": key.public})
			assertNotices(t, verify(t, request), reported{id: "e", status: delivered})
		})
		assertOutcomes(t, verify, map[string]outcome{
			"forged":          {forged, unauthentic},
			"too old":         {key.callback(t, sendgridBatch, time.Now().Add(-26*time.Hour)), unauthentic},
			"from the future": {key.callback(t, sendgridBatch, time.Now().Add(10*time.Minute)), unauthentic},
			"another key":     {with(another.callback(t, `[]`, time.Now()), map[string]string{"verificationKey": key.public}), unauthentic},
			"no key":          {with(key.callback(t, `[]`, time.Now()), nil), unauthentic},
			"no events":       {key.callback(t, `[]`, time.Now()), verified},
			"not signed":      {callback(smtp.SendGridID, map[string]string{"verificationKey": key.public}, `[]`), unauthentic},
			"not JSON":        {key.callback(t, `{`, time.Now()), malformed},
		})
	})
}

// An event that cannot be read does not hold back the ones beside it.
func TestSendGridReadsEachEventByItself(t *testing.T) {
	key := newSendGridKey(t)
	const complaint = `{"email":"member@example.com","smtp-id":"<om-7@example.com>","event":"spamreport","sg_event_id":"spam-1"}`
	eachExecutor(t, smtp.NewSendGrid(smtp.Connection{}, false), func(t *testing.T, verify verifier) {
		for name, bad := range map[string]string{
			"an id that is a number":    `{"event":"delivered","email":"member@example.com","sg_event_id":7}`,
			"no id":                     `{"event":"delivered","email":"member@example.com"}`,
			"no address":                `{"event":"delivered","email":"redacted","sg_event_id":"e"}`,
			"a name that is a number":   `{"event":42}`,
			"no object":                 `"text"`,
			"an ignored event, by name": `{"event":"open","sg_event_id":7,"email":["x"]}`,
		} {
			t.Run(name, func(t *testing.T) {
				assertNotices(t, verify(t, key.callback(t, batch(bad, complaint), time.Now())), reported{id: "spam-1", status: complained})
			})
		}
		assertOutcomes(t, verify, map[string]outcome{
			"nothing that can be read": {key.callback(t, `[{"event":"delivered"},{"event":42}]`, time.Now()), unreadable},
		})
	})
}

// A bounce is hard only when nothing says it is about the sender or the content.
func TestSendGridBounceClassification(t *testing.T) {
	key := newSendGridKey(t)
	eachExecutor(t, smtp.NewSendGrid(smtp.Connection{}, false), func(t *testing.T, verify verifier) {
		for classification, hard := range map[string]bool{
			"": true, "Invalid Address": true, "Technical": false, "Content": false, "Reputation": false,
			"Frequency/Volume": false, "Mailbox Unavailable": false, "Unclassified": false,
		} {
			t.Run(classification, func(t *testing.T) {
				body := jsontest.Of(list{object{
					"email": "member@example.com", "smtp-id": sentID, "event": "bounce", "type": "bounce", "sg_event_id": "b",
					"bounce_classification": classification,
				}})
				assertNotices(t, verify(t, key.callback(t, body, time.Now())), reported{id: "b", status: bounced, hard: hard})
			})
		}
	})
}
