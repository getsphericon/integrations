package smtp_test

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/smtp"
	gocmp "github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

const (
	verified    = v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
	unauthentic = v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
	malformed   = v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	unreadable  = v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE
	unsupported = v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED

	delivered  = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
	bounced    = v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED
	delayed    = v1.DeliveryStatus_DELIVERY_STATUS_DELAYED
	dropped    = v1.DeliveryStatus_DELIVERY_STATUS_DROPPED
	complained = v1.DeliveryStatus_DELIVERY_STATUS_COMPLAINT

	// sentID is the Message-ID of the caller.
	sentID = "<om-7@example.com>"
)

func callback(provider string, credentials map[string]string, body string, headers ...string) *v1.VerifyCallbackRequest {
	req := &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: provider, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}, Method: "POST", Body: []byte(body),
	}
	for i := 0; i < len(headers); i += 2 {
		req.Headers = append(req.Headers, &v1.CallbackHeader{Name: headers[i], Values: [][]byte{[]byte(headers[i+1])}})
	}
	return req
}

// basicCallback is a callback with the user and the password of the credentials.
func basicCallback(provider string, credentials map[string]string, body string) *v1.VerifyCallbackRequest {
	basic := &http.Request{Header: http.Header{}}
	basic.SetBasicAuth(credentials["user"], credentials["password"])
	return callback(provider, credentials, body, "Authorization", basic.Header.Get("Authorization"))
}

var webhookLogin = map[string]string{"user": "callback", "password": "secret"}

// withPassword is the callback to an account whose webhook has another password.
func withPassword(request *v1.VerifyCallbackRequest, password string) *v1.VerifyCallbackRequest {
	request.Account.Access = integrations.ByCredentials(map[string]string{"user": "callback", "password": password})
	return request
}

// executorOf runs the providers embedded, or over gRPC.
func executorOf(t *testing.T, mode string, providers ...integrations.Provider) integrations.Executor {
	t.Helper()
	registry := executor.NewRegistry()
	for _, provider := range providers {
		require.NoError(t, registry.Register(provider))
	}
	if mode == "grpc" {
		return integrationstest.Remote(t, registry)
	}
	return registry
}

// verifier gives the answer to a callback.
type verifier func(t *testing.T, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse

// eachExecutor runs a check embedded and over gRPC, by the adapter of the service and by the plain SMTP relay, which
// reads the same callbacks.
func eachExecutor(t *testing.T, adapter integrations.Provider, run func(t *testing.T, verify verifier)) {
	t.Helper()
	for _, reader := range []string{"service", "relay"} {
		for _, mode := range []string{"embedded", "grpc"} {
			t.Run(reader+"/"+mode, func(t *testing.T) {
				executor := executorOf(t, mode, smtp.New(smtp.Connection{}, false), adapter)
				run(t, func(t *testing.T, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
					t.Helper()
					if reader == "relay" {
						req = proto.CloneOf(req)
						req.Settings, req.Account.ProviderId = map[string]string{"adapter": req.GetAccount().GetProviderId()}, smtp.ID
					}
					out, err := executor.VerifyCallback(t.Context(), req)
					require.NoError(t, err)
					return out
				})
			})
		}
	}
}

// reported is a notice: what it leaves empty must be empty in the notice too, but for the fields that say otherwise.
type reported struct {
	// id is any but none when empty, for a service that gives an event no id.
	id     string
	status v1.DeliveryStatus
	hard   bool
	test   bool
	// messageID is sentID when empty, unless the event is unnamed.
	messageID string
	unnamed   bool
	// to is member@example.com when empty.
	to string
	// reason, code and domain are the reason, the enhanced status code and the sending domain.
	reason, code, domain string
}

func (r reported) notice() *v1.DeliveryNotice {
	notice := &v1.DeliveryNotice{
		EventId: r.id, Destination: cmp.Or(r.to, "member@example.com"), Status: r.status,
		Email: &v1.EmailDeliveryDetails{
			HardBounce: r.hard, TestSend: r.test, Reason: r.reason, EnhancedStatusCode: r.code, SendingDomain: r.domain,
		},
	}
	if !r.unnamed {
		notice.MessageId = cmp.Or(r.messageID, sentID)
	}
	return notice
}

func assertNotices(t *testing.T, out *v1.VerifyCallbackResponse, want ...reported) {
	t.Helper()
	assert.Empty(t, out.GetSignedNonce())
	assertNoticesOfAToken(t, out, want...)
}

func assertNoticesOfAToken(t *testing.T, out *v1.VerifyCallbackResponse, want ...reported) {
	t.Helper()
	assert.Equal(t, verified, out.GetOutcome())
	notices := out.GetNotices().GetNotices()
	var expected []*v1.DeliveryNotice
	for i, r := range want {
		if r.id == "" && i < len(notices) {
			r.id = notices[i].GetEventId()
			assert.NotEmpty(t, r.id)
		}
		expected = append(expected, r.notice())
	}
	assert.Empty(t, gocmp.Diff(expected, notices, protocmp.Transform()))
	assert.Nil(t, out.GetChallenge())
}

type outcome struct {
	request *v1.VerifyCallbackRequest
	want    v1.CallbackOutcome
}

// assertOutcomes checks callbacks that report nothing.
func assertOutcomes(t *testing.T, verify verifier, outcomes map[string]outcome) {
	t.Helper()
	for name, tc := range outcomes {
		t.Run(name, func(t *testing.T) {
			assert.Empty(t, gocmp.Diff(&v1.VerifyCallbackResponse{Outcome: tc.want}, verify(t, tc.request), protocmp.Transform()))
		})
	}
}

// eventID is the id of the one event that a callback reports.
func eventID(t *testing.T, out *v1.VerifyCallbackResponse) string {
	t.Helper()
	notices := out.GetNotices().GetNotices()
	require.Len(t, notices, 1)
	return notices[0].GetEventId()
}

// assertEventID checks the id that the adapter makes for an event without one. A retry keeps it, whatever the service
// changes in the event with again, and each of the others makes another event of it.
func assertEventID(t *testing.T, verify verifier, request func(body string) *v1.VerifyCallbackRequest, body string, again jsontest.Change, others ...jsontest.Change) {
	t.Helper()
	first := eventID(t, verify(t, request(body)))
	t.Run("a retry", func(t *testing.T) {
		assert.Equal(t, first, eventID(t, verify(t, request(body))))
		assert.Equal(t, first, eventID(t, verify(t, request(jsontest.Edit(t, body, again)))))
	})
	for _, other := range others {
		t.Run("another "+other.Path, func(t *testing.T) {
			assert.NotEqual(t, first, eventID(t, verify(t, request(jsontest.Edit(t, body, other)))))
		})
	}
}

// batch is a callback of several events.
func batch(events ...string) string {
	return jsontest.Of(lo.Map(events, func(event string, _ int) json.RawMessage { return json.RawMessage(event) }))
}

const postmarkBounce = `{"RecordType":"Bounce","Type":"HardBounce","ID":42,"MessageID":"postmark-message","Email":"Member@example.com"}`

// mailgunFailed is the event of a permanent failure.
const mailgunFailed = `{"event":"failed","severity":"permanent","id":"mailgun-event","recipient":"Member@example.com","message":{"headers":{"message-id":"sent@example.com"}}}`

// mailgunCallback is a callback signed with the key of the credentials.
func mailgunCallback(credentials map[string]string, timestamp, event string) *v1.VerifyCallbackRequest {
	sign := hmac.New(sha256.New, []byte(credentials["signingKey"]))
	_, _ = sign.Write([]byte(timestamp + "token"))
	return callback(smtp.MailgunID, credentials, jsontest.Of(object{
		"signature":  object{"timestamp": timestamp, "token": "token", "signature": hex.EncodeToString(sign.Sum(nil))},
		"event-data": json.RawMessage(event),
	}))
}

// unixIn is the Unix time after offset, in seconds.
func unixIn(offset time.Duration) string { return strconv.FormatInt(time.Now().Add(offset).Unix(), 10) }

func TestSMTPProviderFeedback(t *testing.T) {
	t.Run("postmark", func(t *testing.T) {
		eachExecutor(t, smtp.NewPostmark(smtp.Connection{}, true), func(t *testing.T, verify verifier) {
			for range 2 {
				assertNotices(t, verify(t, basicCallback(smtp.PostmarkID, webhookLogin, postmarkBounce)),
					reported{id: "42", status: bounced, hard: true, messageID: "postmark-message"})
			}
		})
	})
	t.Run("mailgun", func(t *testing.T) {
		request := mailgunCallback(map[string]string{"signingKey": "key"}, unixIn(0), mailgunFailed)
		eachExecutor(t, smtp.NewMailgun(smtp.Connection{}, true), func(t *testing.T, verify verifier) {
			for range 2 {
				assertNoticesOfAToken(t, verify(t, request),
					reported{id: "mailgun-event", status: bounced, hard: true, messageID: "<sent@example.com>"})
			}
		})
	})
	t.Run("plain SMTP", func(t *testing.T) {
		for _, mode := range []string{"embedded", "grpc"} {
			t.Run(mode, func(t *testing.T) {
				out, err := executorOf(t, mode, smtp.New(smtp.Connection{}, true)).VerifyCallback(t.Context(), callback(smtp.ID, nil, ""))
				require.NoError(t, err)
				assert.Empty(t, gocmp.Diff(&v1.VerifyCallbackResponse{Outcome: unsupported}, out, protocmp.Transform()))
			})
		}
	})
}

func TestPostmarkReports(t *testing.T) {
	postmark := func(body string) *v1.VerifyCallbackRequest { return basicCallback(smtp.PostmarkID, webhookLogin, body) }
	// record is an event of the message with the echoed headers, whose own id is that of the message but for a bounce.
	record := func(kind string, more object) string {
		event := object{
			"RecordType": kind, "MessageID": "postmark-message", "From": "News <news@example.com>",
			"Metadata": object{"Sphericon-Message-Id": sentID, "sphericon-origin": "test"},
		}
		maps.Copy(event, more)
		return jsontest.Of(event)
	}
	bounce := func(kind string) string {
		return record("Bounce", object{"ID": 42, "Type": kind, "Email": "Member@example.com", "Description": "Example", "Details": "smtp;550 no"})
	}
	notice := func(status v1.DeliveryStatus, hard bool, code string) []reported {
		return []reported{{id: "42", status: status, hard: hard, test: true, reason: "smtp;550 no", code: code, domain: "example.com"}}
	}
	eachExecutor(t, smtp.NewPostmark(smtp.Connection{}, false), func(t *testing.T, verify verifier) {
		for name, tc := range map[string]struct {
			body string
			want []reported
		}{
			"HardBounce":      {bounce("HardBounce"), notice(bounced, true, "")},
			"BadEmailAddress": {bounce("BadEmailAddress"), notice(bounced, true, "")},
			"SoftBounce":      {bounce("SoftBounce"), notice(bounced, false, "4.2.0")},
			"DnsError":        {bounce("DnsError"), notice(bounced, false, "4.4.0")},
			"Blocked":         {bounce("Blocked"), notice(bounced, false, "4.7.0")},
			"DMARCPolicy":     {bounce("DMARCPolicy"), notice(bounced, false, "4.7.0")},
			"Unknown":         {bounce("Unknown"), notice(bounced, false, "")},
			"Transient":       {bounce("Transient"), notice(delayed, false, "")},
			"AutoResponder":   {bounce("AutoResponder"), nil},
			"a delivery": {
				record("Delivery", object{"Recipient": "member@example.com", "Details": "250 OK"}),
				[]reported{{id: "postmark-message", status: delivered, test: true, reason: "250 OK", domain: "example.com"}},
			},
			"a complaint": {
				record("SpamComplaint", object{"ID": 42, "Type": "SpamComplaint", "Email": "member@example.com", "Description": "Example"}),
				[]reported{{id: "42", status: complained, test: true, reason: "Example", domain: "example.com"}},
			},
			"an open": {record("Open", object{"Recipient": "member@example.com"}), nil},
			"metadata of another sender": {
				record("Delivery", object{"Recipient": "member@example.com", "Metadata": object{"sphericon-origin": 7, "color": "blue"}}),
				[]reported{{id: "postmark-message", status: delivered, messageID: "postmark-message", domain: "example.com"}},
			},
		} {
			t.Run(name, func(t *testing.T) { assertNotices(t, verify(t, postmark(tc.body)), tc.want...) })
		}
		assertOutcomes(t, verify, map[string]outcome{"not JSON": {postmark(`{`), malformed}})
	})
}

func TestMailgunReports(t *testing.T) {
	// event is one of a message with the echoed variable.
	event := func(kind string, more object) string {
		event := object{
			"event": kind, "id": "mailgun-event", "recipient": "Member@example.com", "user-variables": object{"sphericon-origin": "test"},
			"message": object{"headers": object{"message-id": "om-7@example.com", "from": "News <news@example.com>"}},
		}
		maps.Copy(event, more)
		return jsontest.Of(event)
	}
	failed := func(severity, reason string, status object) string {
		return event("failed", object{"severity": severity, "reason": reason, "delivery-status": status})
	}
	notice := func(status v1.DeliveryStatus, hard bool, reason string) []reported {
		return []reported{{id: "mailgun-event", status: status, hard: hard, test: true, reason: reason, domain: "example.com"}}
	}
	described := object{"description": "No such user", "message": "550 no"}
	eachExecutor(t, smtp.NewMailgun(smtp.Connection{}, false), func(t *testing.T, verify verifier) {
		for name, tc := range map[string]struct {
			event string
			want  []reported
		}{
			"a delivery":                       {event("delivered", nil), notice(delivered, false, "")},
			"a complaint":                      {event("complained", nil), notice(complained, false, "")},
			"a rejection":                      {event("rejected", object{"reject": object{"reason": "Sandbox"}}), notice(dropped, false, "Sandbox")},
			"a permanent failure":              {failed("permanent", "bounce", described), notice(bounced, true, "No such user")},
			"a failure with the reply alone":   {failed("permanent", "bounce", object{"message": "550 no"}), notice(bounced, true, "550 no")},
			"a failure with a class alone":     {failed("permanent", "bounce", object{}), notice(bounced, true, "bounce")},
			"a suppressed address":             {failed("permanent", "suppress-bounce", described), notice(dropped, false, "suppress-bounce")},
			"a temporary failure":              {failed("temporary", "generic", described), notice(delayed, false, "No such user")},
			"a failure of an unknown severity": {failed("odd", "generic", described), nil},
			"an open":                          {event("opened", nil), nil},
			"a recipient that was redacted":    {event("delivered", object{"recipient": "redacted"}), nil},
			"the domain of an event without From": {
				event("delivered", object{"message": object{"headers": object{"message-id": "om-7@example.com"}}, "domain": object{"name": "mail.example.com"}}),
				[]reported{{id: "mailgun-event", status: delivered, test: true, domain: "mail.example.com"}},
			},
		} {
			t.Run(name, func(t *testing.T) {
				request := mailgunCallback(map[string]string{"signingKey": "key"}, unixIn(0), tc.event)
				assertNoticesOfAToken(t, verify(t, request), tc.want...)
			})
		}
	})
}

// source is a service that proves its callbacks with a secret it shares with the account.
type source struct {
	adapter integrations.Provider
	// login is what the credentials hold beside the secret, which is saved under field and, once another one took its
	// place, under previous.
	login           map[string]string
	field, previous string
	// sign makes a callback that the credentials prove, and that reports one event.
	sign func(t *testing.T, credentials map[string]string) *v1.VerifyCallbackRequest
}

// sources are the services with a secret. SendGrid is not among them: it signs with a key of its own, and the account
// has the public one.
func sources() map[string]source {
	basic := func(adapter integrations.Provider, body string) source {
		return source{
			adapter: adapter, login: map[string]string{"user": "callback"}, field: "password", previous: "previousPassword",
			sign: func(_ *testing.T, credentials map[string]string) *v1.VerifyCallbackRequest {
				return basicCallback(adapter.Manifest.GetProviderId(), credentials, body)
			},
		}
	}
	return map[string]source{
		smtp.PostmarkID: basic(smtp.NewPostmark(smtp.Connection{}, false), postmarkBounce),
		smtp.BrevoID:    basic(smtp.NewBrevo(smtp.Connection{}, false), brevoHardBounce),
		smtp.MailjetID:  basic(smtp.NewMailjet(smtp.Connection{}, false), mailjetBounce),
		smtp.SMTP2GOID:  basic(smtp.NewSMTP2GO(smtp.Connection{}, false), smtp2goBounce),
		smtp.MailgunID: {
			adapter: smtp.NewMailgun(smtp.Connection{}, false), field: "signingKey", previous: "previousSigningKey",
			sign: func(_ *testing.T, credentials map[string]string) *v1.VerifyCallbackRequest {
				return mailgunCallback(credentials, unixIn(0), mailgunFailed)
			},
		},
		smtp.ResendID: {
			adapter: smtp.NewResend(smtp.Connection{}, false), field: "signingSecret", previous: "previousSigningSecret",
			sign: func(t *testing.T, credentials map[string]string) *v1.VerifyCallbackRequest {
				return resendCallback(t, credentials, resendBounce, time.Now())
			},
		},
		smtp.SocketLabsID: {
			adapter: smtp.NewSocketLabs(smtp.Connection{}, false), field: "secretKey", previous: "previousSecretKey",
			sign: func(t *testing.T, credentials map[string]string) *v1.VerifyCallbackRequest {
				body := jsontest.Edit(t, socketlabsFailed, jsontest.Replace("/SecretKey", credentials["secretKey"]))
				return callback(smtp.SocketLabsID, credentials, body)
			},
		},
		smtp.UnisenderGoID: {
			adapter: smtp.NewUnisenderGo(smtp.Connection{}, false), field: "apiKey", previous: "previousApiKey",
			sign: func(_ *testing.T, credentials map[string]string) *v1.VerifyCallbackRequest {
				return unisenderGoCallback(credentials, unisenderGoStatus("delivered", "ok_delivered", ""))
			},
		},
	}
}

// credentials are those of the service with the values of its secret: the one in use, then the one before it.
func (s source) credentials(secrets ...string) map[string]string {
	saved := map[string]string{}
	maps.Copy(saved, s.login)
	for i, field := range []string{s.field, s.previous} {
		if i < len(secrets) {
			saved[field] = secrets[i]
		}
	}
	return saved
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, source := range sources() {
		t.Run(name, func(t *testing.T) {
			eachExecutor(t, source.adapter, func(t *testing.T, verify verifier) {
				for name, tc := range map[string]struct{ signed, saved map[string]string }{
					"no credentials":  {nil, nil},
					"an empty secret": {source.credentials(""), source.credentials("")},
					// Nothing stands for the secret in use before, which proves a callback too.
					"no previous secret":         {source.credentials(""), source.credentials("c2VjcmV0")},
					"a secret that is not saved": {source.credentials("c2VjcmV0"), nil},
				} {
					t.Run(name, func(t *testing.T) {
						request := source.sign(t, tc.signed)
						request.Account.Access = integrations.ByCredentials(tc.saved)
						assert.Empty(t, gocmp.Diff(&v1.VerifyCallbackResponse{Outcome: unauthentic}, verify(t, request), protocmp.Transform()))
					})
				}
			})
		})
	}
}

func TestACallbackIsProvenByTheSecretInUseOrTheOneBeforeIt(t *testing.T) {
	// Each is Base64, as the secret of Resend is.
	const current, previous, other = "Y3VycmVudA==", "cHJldmlvdXM=", "b3RoZXI="
	for name, source := range sources() {
		t.Run(name, func(t *testing.T) {
			eachExecutor(t, source.adapter, func(t *testing.T, verify verifier) {
				for name, tc := range map[string]struct {
					secret string
					want   v1.CallbackOutcome
					events int
				}{
					"the secret in use":   {current, verified, 1},
					"the one before it":   {previous, verified, 1},
					"neither one of them": {other, unauthentic, 0},
				} {
					t.Run(name, func(t *testing.T) {
						request := source.sign(t, source.credentials(tc.secret))
						request.Account.Access = integrations.ByCredentials(source.credentials(current, previous))
						out := verify(t, request)
						assert.Equal(t, tc.want, out.GetOutcome())
						assert.Len(t, out.GetNotices().GetNotices(), tc.events)
					})
				}
			})
		})
	}
}

// The signature leaves the body out, so a verified callback names the token its caller holds to one
// body, one that reports nothing included, and a refused one names none.
func TestMailgunCallbackNamesItsSignedToken(t *testing.T) {
	opened := jsontest.Edit(t, mailgunFailed, jsontest.Replace("/event", "opened"))
	eachExecutor(t, smtp.NewMailgun(smtp.Connection{}, false), func(t *testing.T, verify verifier) {
		for name, tc := range map[string]struct {
			key, event string
			want       v1.CallbackOutcome
			token      string
			events     int
		}{
			"a report":          {"key", mailgunFailed, verified, "token", 1},
			"nothing to report": {"key", opened, verified, "token", 0},
			"another key":       {"other", mailgunFailed, unauthentic, "", 0},
		} {
			t.Run(name, func(t *testing.T) {
				request := mailgunCallback(map[string]string{"signingKey": "key"}, unixIn(0), tc.event)
				request.Account.Access = integrations.ByCredentials(map[string]string{"signingKey": tc.key})
				out := verify(t, request)
				assert.Equal(t, tc.want, out.GetOutcome())
				assert.Equal(t, tc.token, out.GetSignedNonce())
				assert.Len(t, out.GetNotices().GetNotices(), tc.events)
			})
		}
	})
}

func TestMailgunCallbackAge(t *testing.T) {
	eachExecutor(t, smtp.NewMailgun(smtp.Connection{}, false), func(t *testing.T, verify verifier) {
		for name, tc := range map[string]struct {
			timestamp string
			want      v1.CallbackOutcome
		}{
			"last retry":        {unixIn(-8 * time.Hour), verified},
			"within the margin": {unixIn(-23 * time.Hour), verified},
			"too old":           {unixIn(-25 * time.Hour), unauthentic},
			"clock ahead":       {unixIn(4 * time.Minute), verified},
			"from the future":   {unixIn(10 * time.Minute), unauthentic},
			"not whole seconds": {unixIn(0) + ".5", unauthentic},
		} {
			t.Run(name, func(t *testing.T) {
				out := verify(t, mailgunCallback(map[string]string{"signingKey": "key"}, tc.timestamp, mailgunFailed))
				assert.Equal(t, tc.want, out.GetOutcome())
			})
		}
	})
}

// schemaOf reads a JSON Schema of a manifest.
func schemaOf[Schema any](t *testing.T, raw string) Schema {
	t.Helper()
	var schema Schema
	require.NoError(t, json.Unmarshal([]byte(raw), &schema))
	return schema
}

func TestPrivateSMTPManifestAcceptsOperatorRelayPorts(t *testing.T) {
	schema := schemaOf[struct {
		Properties map[string]struct {
			Pattern string
			OneOf   []struct{ Const string }
		}
	}](t, smtp.New(smtp.Connection{}, true).Manifest.GetAccountSchemaJson())
	port := schema.Properties["port"]
	// No list of the mail ports restricts it.
	assert.Empty(t, port.OneOf)
	require.NotEmpty(t, port.Pattern)
	assert.Regexp(t, port.Pattern, "1025")
}

// Authorization values travel as strings across settings storage and both executors.
func TestSMTPManifestSupportsDeclarativeConnection(t *testing.T) {
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			entries, err := executorOf(t, mode,
				smtp.New(smtp.Connection{}, false), smtp.NewMailgun(smtp.Connection{}, false), smtp.NewPostmark(smtp.Connection{}, false),
			).ListProviders(t.Context())
			require.NoError(t, err)
			require.Len(t, entries, 3)
			for _, entry := range entries {
				t.Run(entry.GetProviderId(), func(t *testing.T) {
					schema := schemaOf[struct {
						Properties map[string]struct {
							Type      string
							OneOf     []struct{ Const string }
							WriteOnly bool
						}
					}](t, entry.GetAccountSchemaJson())
					assert.Equal(t, "string", schema.Properties["port"].Type)
					assert.Contains(t, schema.Properties["port"].OneOf, struct{ Const string }{"587"})
					assert.True(t, schema.Properties["password"].WriteOnly)
				})
			}
		})
	}
}

func TestFeedbackProvidersListTheirInboundAdapter(t *testing.T) {
	for id, adapter := range map[string]integrations.Provider{
		smtp.PostmarkID: smtp.NewPostmark(smtp.Connection{}, false), smtp.MailgunID: smtp.NewMailgun(smtp.Connection{}, false),
	} {
		t.Run(id, func(t *testing.T) {
			listed := adapter.Manifest.GetInboundAdapters()
			require.Len(t, listed, 1)
			assert.Equal(t, id, listed[0].GetName())
			assert.NotEmpty(t, listed[0].GetSigningScheme())
			assert.NotEmpty(t, listed[0].GetSecretSchemaJson())
		})
	}
	t.Run("plain SMTP", func(t *testing.T) {
		relay := lo.Map(smtp.New(smtp.Connection{}, false).Manifest.GetInboundAdapters(), func(adapter *v1.InboundAdapter, _ int) string {
			return adapter.GetName()
		})
		assert.ElementsMatch(t, []string{
			"sns", "eventPublishing", smtp.PostmarkID, smtp.MailgunID, smtp.SendGridID, smtp.ResendID, smtp.BrevoID, smtp.MailjetID,
			smtp.SMTP2GOID, smtp.SocketLabsID, smtp.UnisenderGoID,
		}, relay)
	})
}

func TestEmailUseSchemasShowASenderByItsFromAddressAndName(t *testing.T) {
	for id, adapter := range map[string]integrations.Provider{
		smtp.ID: smtp.New(smtp.Connection{}, false), smtp.PostmarkID: smtp.NewPostmark(smtp.Connection{}, false),
		smtp.MailgunID: smtp.NewMailgun(smtp.Connection{}, false),
	} {
		t.Run(id, func(t *testing.T) {
			schema := schemaOf[struct {
				Required []string `json:"required"`
				Identity []string `json:"x-identity"`
				Name     string   `json:"x-sender-name"`
			}](t, adapter.Manifest.GetUseSchemasJson()[v1.Capability_CAPABILITY_EMAIL_SEND.String()])
			assert.Equal(t, []string{"from"}, schema.Identity)
			assert.Equal(t, []string{"from"}, schema.Required)
			assert.Equal(t, "fromName", schema.Name)
		})
	}
}

func TestFeedbackIDRequiresARelayThatPreservesTheHeader(t *testing.T) {
	for want, adapter := range map[string]integrations.Provider{
		"header": smtp.New(smtp.Connection{}, false),
		"":       smtp.NewUnisenderGo(smtp.Connection{}, false),
	} {
		t.Run(adapter.Manifest.GetProviderId(), func(t *testing.T) {
			schema := schemaOf[struct {
				Feedback string `json:"x-feedback-id"`
			}](t, adapter.Manifest.GetUseSchemasJson()[v1.Capability_CAPABILITY_EMAIL_SEND.String()])
			assert.Equal(t, want, schema.Feedback)
		})
	}
}

func TestARelayReadsAdapterCallbacksByTheAdapterSetting(t *testing.T) {
	const event = `{"id":"evt","detail":{"eventType":"Delivery","mail":{"messageId":"msg"},"delivery":{"recipients":["member@example.com"]}}}`
	published := basicCallback(smtp.ID, webhookLogin, event)
	published.Settings = map[string]string{"adapter": "eventPublishing"}
	unproven := callback(smtp.ID, nil, event)
	unproven.Settings = map[string]string{"adapter": "eventPublishing"}
	unknown := basicCallback(smtp.ID, webhookLogin, event)
	unknown.Settings = map[string]string{"adapter": "other"}
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			executor := executorOf(t, mode, smtp.New(smtp.Connection{}, false))
			verify := func(t *testing.T, request *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
				t.Helper()
				out, err := executor.VerifyCallback(t.Context(), request)
				require.NoError(t, err)
				return out
			}
			t.Run("an event", func(t *testing.T) {
				assertNotices(t, verify(t, published), reported{id: "evt", status: delivered, messageID: "msg"})
			})
			assertOutcomes(t, verify, map[string]outcome{
				"an event without credentials": {unproven, unauthentic},
				"an unknown adapter":           {unknown, unsupported},
			})
		})
	}
}

func TestInboundAdaptersNameTheHeadersTheirCallbacksEcho(t *testing.T) {
	echoed := func(t *testing.T, provider integrations.Provider, name string) *v1.InboundAdapter {
		t.Helper()
		for _, adapter := range provider.Manifest.GetInboundAdapters() {
			if adapter.GetName() == name {
				return adapter
			}
		}
		require.Fail(t, "no adapter "+name)
		return nil
	}
	t.Run("Postmark", func(t *testing.T) {
		adapter := echoed(t, smtp.NewPostmark(smtp.Connection{}, false), smtp.PostmarkID)
		assert.Empty(t, gocmp.Diff([]*v1.EchoHeader{{Name: "X-PM-Metadata-Sphericon-Message-Id", Value: "{message_id}"}},
			adapter.GetMessageIdHeaders(), protocmp.Transform()))
		assert.Empty(t, gocmp.Diff([]*v1.EchoHeader{{Name: "X-PM-Metadata-Sphericon-Origin", Value: "{origin}"}},
			adapter.GetOriginHeaders(), protocmp.Transform()))
	})
	t.Run("Mailgun", func(t *testing.T) {
		adapter := echoed(t, smtp.NewMailgun(smtp.Connection{}, false), smtp.MailgunID)
		assert.Empty(t, adapter.GetMessageIdHeaders())
		require.Len(t, adapter.GetOriginHeaders(), 1)
		assert.Equal(t, "X-Mailgun-Variables", adapter.GetOriginHeaders()[0].GetName())
		jsontest.Same(t, []byte(adapter.GetOriginHeaders()[0].GetValue()), `{"sphericon-origin":"{origin}"}`)
	})
	t.Run("a relay's sns", func(t *testing.T) {
		adapter := echoed(t, smtp.New(smtp.Connection{}, false), "sns")
		assert.Empty(t, gocmp.Diff([]*v1.EchoHeader{{Name: "X-SES-MESSAGE-TAGS", Value: "sphericon-origin={origin}"}},
			adapter.GetOriginHeaders(), protocmp.Transform()))
	})
}

// Two Authorization values are not one credential: neither is taken.
func TestPostmarkRefusesARepeatedAuthorization(t *testing.T) {
	request := basicCallback(smtp.PostmarkID, webhookLogin, postmarkBounce)
	value := request.GetHeaders()[0].GetValues()[0]
	with := func(headers ...*v1.CallbackHeader) *v1.VerifyCallbackRequest {
		repeated := proto.CloneOf(request)
		repeated.Headers = headers
		return repeated
	}
	stranger := proto.CloneOf(request)
	stranger.Account.Access = integrations.ByCredentials(map[string]string{"user": "another", "password": "secret"})
	eachExecutor(t, smtp.NewPostmark(smtp.Connection{}, false), func(t *testing.T, verify verifier) {
		assertOutcomes(t, verify, map[string]outcome{
			"two values": {with(&v1.CallbackHeader{Name: "Authorization", Values: [][]byte{value, value}}), unauthentic},
			"two headers": {with(
				&v1.CallbackHeader{Name: "Authorization", Values: [][]byte{value}},
				&v1.CallbackHeader{Name: "authorization", Values: [][]byte{value}},
			), unauthentic},
			"another user":  {stranger, unauthentic},
			"an empty user": {basicCallback(smtp.PostmarkID, map[string]string{"user": "", "password": "secret"}, postmarkBounce), unauthentic},
		})
	})
}
