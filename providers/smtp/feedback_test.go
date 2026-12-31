package smtp_test

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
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

func TestSMTPProviderFeedback(t *testing.T) {
	registry := executor.NewRegistry()
	for _, provider := range []integrations.Provider{smtp.New(smtp.Connection{}, true), smtp.NewPostmark(smtp.Connection{}, true), smtp.NewMailgun(smtp.Connection{}, true)} {
		if err := registry.Register(provider); err != nil {
			t.Fatal(err)
		}
	}
	secret := rand.Text()
	headers := make(http.Header)
	req := &http.Request{Header: headers}
	req.SetBasicAuth("callback", secret)
	mailgunBody := signedMailgunBody(secret, strconv.FormatInt(time.Now().Unix(), 10))
	for mode, executor := range map[string]integrations.CallbackExecutor{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		t.Run(mode, func(t *testing.T) {
			for _, scenario := range []struct {
				request   *v1.VerifyCallbackRequest
				eventID   string
				messageID string
			}{
				{&v1.VerifyCallbackRequest{Account: &v1.Account{ProviderId: "postmark", SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"user": "callback", "password": secret})}, Method: "POST", Headers: []*v1.CallbackHeader{{Name: "Authorization", Values: [][]byte{[]byte(headers.Get("Authorization"))}}}, Body: []byte(`{"RecordType":"Bounce","Type":"HardBounce","ID":42,"MessageID":"postmark-message","Email":"Member@example.com"}`)}, "42", "postmark-message"},
				{&v1.VerifyCallbackRequest{Account: &v1.Account{ProviderId: "mailgun", SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"signingKey": secret})}, Method: "POST", Body: []byte(mailgunBody)}, "mailgun-event", "<sent@example.com>"},
			} {
				t.Run(scenario.request.Account.ProviderId, func(t *testing.T) {
					for range 2 {
						reply, err := executor.VerifyCallback(t.Context(), scenario.request)
						if err != nil || reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(reply.GetNotices().GetNotices()) != 1 {
							t.Fatalf("verify: %v %v", reply, err)
						}
						notice := reply.GetNotices().GetNotices()[0]
						if notice.GetEventId() != scenario.eventID || notice.GetMessageId() != scenario.messageID || notice.GetDestination() != "member@example.com" || notice.GetStatus() != v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED || !notice.GetEmail().GetHardBounce() {
							t.Fatalf("unexpected notice: %v", notice)
						}
					}
					scenario.request.Account.Access = integrations.ByCredentials(nil)
					reply, err := executor.VerifyCallback(t.Context(), scenario.request)
					if err != nil || reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC || len(reply.GetNotices().GetNotices()) != 0 {
						t.Fatalf("unverified result: %v %v", reply, err)
					}
				})
			}
			reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{Account: &v1.Account{ProviderId: "smtp", SettingsVersion: 1}, Method: "POST"})
			if err != nil || reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED {
				t.Fatalf("plain SMTP reports feedback: %v %v", reply, err)
			}
		})
	}
}

// The signature leaves the body out, so a verified callback names the token its caller holds to one
// body, one that reports nothing included, and a refused one names none.
func TestMailgunCallbackNamesItsSignedToken(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(smtp.NewMailgun(smtp.Connection{}, false)); err != nil {
		t.Fatal(err)
	}
	failed := signedMailgunBody("key", strconv.FormatInt(time.Now().Unix(), 10))
	for mode, executor := range map[string]integrations.CallbackExecutor{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		for _, test := range []struct{ name, key, body, want string }{
			{"a report", "key", failed, "token"},
			{"nothing to report", "key", strings.Replace(failed, `"event":"failed"`, `"event":"opened"`, 1), "token"},
			{"another key", "other", failed, ""},
		} {
			t.Run(mode+"/"+test.name, func(t *testing.T) {
				reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
					Account: &v1.Account{ProviderId: smtp.MailgunID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"signingKey": test.key})}, Method: "POST",
					Body: []byte(test.body),
				})
				if err != nil || reply.GetSignedNonce() != test.want {
					t.Fatalf("got %q %v, want %q", reply.GetSignedNonce(), err, test.want)
				}
			})
		}
	}
}

func signedMailgunBody(key, timestamp string) string {
	sign := hmac.New(sha256.New, []byte(key))
	_, _ = sign.Write([]byte(timestamp + "token"))
	return fmt.Sprintf(`{"signature":{"timestamp":%q,"token":"token","signature":"%x"},"event-data":{"event":"failed","severity":"permanent","id":"mailgun-event","recipient":"Member@example.com","message":{"headers":{"message-id":"sent@example.com"}}}}`, timestamp, sign.Sum(nil))
}

func TestMailgunCallbackAge(t *testing.T) {
	registry := executor.NewRegistry()
	for _, provider := range []integrations.Provider{smtp.New(smtp.Connection{}, false), smtp.NewMailgun(smtp.Connection{}, false)} {
		if err := registry.Register(provider); err != nil {
			t.Fatal(err)
		}
	}
	at := func(offset time.Duration) string { return strconv.FormatInt(time.Now().Add(offset).Unix(), 10) }
	verified := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
	unauthentic := v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
	for mode, executor := range map[string]integrations.CallbackExecutor{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		for _, test := range []struct {
			name, timestamp string
			want            v1.CallbackOutcome
		}{
			{"last retry", at(-8 * time.Hour), verified},
			{"within the margin", at(-23 * time.Hour), verified},
			{"too old", at(-25 * time.Hour), unauthentic},
			{"clock ahead", at(4 * time.Minute), verified},
			{"from the future", at(10 * time.Minute), unauthentic},
			{"not whole seconds", at(0) + ".5", unauthentic},
		} {
			for _, provider := range []string{smtp.MailgunID, smtp.ID} {
				t.Run(mode+"/"+provider+"/"+test.name, func(t *testing.T) {
					reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
						Account: &v1.Account{ProviderId: provider, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"signingKey": "key"})}, Method: "POST",
						Settings: map[string]string{"adapter": smtp.MailgunID},
						Body:     []byte(signedMailgunBody("key", test.timestamp)),
					})
					if err != nil || reply.GetOutcome() != test.want {
						t.Fatalf("got %v %v, want %v", reply.GetOutcome(), err, test.want)
					}
				})
			}
		}
	}
}

// Authorization values travel as strings across settings storage and both executors.
func TestPrivateSMTPManifestAcceptsOperatorRelayPorts(t *testing.T) {
	manifest := smtp.New(smtp.Connection{}, true).Manifest
	var schema struct {
		Properties map[string]struct {
			Pattern string
			OneOf   []struct{ Const string }
		}
	}
	if err := json.Unmarshal([]byte(manifest.GetAccountSchemaJson()), &schema); err != nil {
		t.Fatal(err)
	}
	port := schema.Properties["port"]
	if port.Pattern == "" || len(port.OneOf) != 0 {
		t.Fatalf("private SMTP relay ports are restricted to the public allowlist: %s", manifest.GetAccountSchemaJson())
	}
}

func TestSMTPManifestSupportsDeclarativeConnection(t *testing.T) {
	registry := executor.NewRegistry()
	for _, provider := range []integrations.Provider{smtp.New(smtp.Connection{}, false), smtp.NewMailgun(smtp.Connection{}, false), smtp.NewPostmark(smtp.Connection{}, false)} {
		if err := registry.Register(provider); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := registry.ListProviders(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		t.Run(entry.GetProviderId(), func(t *testing.T) {
			var schema struct {
				Properties map[string]struct {
					Type      string
					OneOf     []struct{ Const string }
					WriteOnly bool
				}
			}
			if err := json.Unmarshal([]byte(entry.GetAccountSchemaJson()), &schema); err != nil {
				t.Fatal(err)
			}
			port, password := schema.Properties["port"], schema.Properties["password"]
			offers587 := slices.ContainsFunc(port.OneOf, func(choice struct{ Const string }) bool { return choice.Const == "587" })
			if port.Type != "string" || !offers587 || !password.WriteOnly {
				t.Fatalf("invalid SMTP setup fields: port %v, password %v", port, password)
			}
		})
	}
}

func TestFeedbackProvidersListTheirInboundAdapter(t *testing.T) {
	for id, adapter := range map[string]integrations.Provider{smtp.PostmarkID: smtp.NewPostmark(smtp.Connection{}, false), smtp.MailgunID: smtp.NewMailgun(smtp.Connection{}, false)} {
		listed := adapter.Manifest.GetInboundAdapters()
		if len(listed) != 1 || listed[0].GetName() != id || listed[0].GetSigningScheme() == "" || listed[0].GetSecretSchemaJson() == "" {
			t.Fatalf("%s lists %v", id, listed)
		}
	}
	var relay []string
	for _, a := range smtp.New(smtp.Connection{}, false).Manifest.GetInboundAdapters() {
		relay = append(relay, a.GetName())
	}
	if len(relay) != 11 {
		t.Fatalf("plain SMTP lists %v", relay)
	}
}

func TestEmailUseSchemasShowASenderByItsFromAddressAndName(t *testing.T) {
	for id, adapter := range map[string]integrations.Provider{
		smtp.ID: smtp.New(smtp.Connection{}, false), smtp.PostmarkID: smtp.NewPostmark(smtp.Connection{}, false),
		smtp.MailgunID: smtp.NewMailgun(smtp.Connection{}, false),
	} {
		raw := adapter.Manifest.GetUseSchemasJson()[v1.Capability_CAPABILITY_EMAIL_SEND.String()]
		var schema struct {
			Required []string `json:"required"`
			Identity []string `json:"x-identity"`
			Name     string   `json:"x-sender-name"`
		}
		if err := json.Unmarshal([]byte(raw), &schema); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if !slices.Equal(schema.Identity, []string{"from"}) || !slices.Equal(schema.Required, []string{"from"}) || schema.Name != "fromName" {
			t.Fatalf("%s: the email use schema is %s", id, raw)
		}
	}
}

func TestFeedbackIDRequiresARelayThatPreservesTheHeader(t *testing.T) {
	for _, tc := range []struct {
		provider integrations.Provider
		want     string
	}{
		{smtp.New(smtp.Connection{}, false), "header"},
		{smtp.NewUnisenderGo(smtp.Connection{}, false), ""},
	} {
		manifest := tc.provider.Manifest
		raw := manifest.GetUseSchemasJson()[v1.Capability_CAPABILITY_EMAIL_SEND.String()]
		var schema struct {
			Feedback string `json:"x-feedback-id"`
		}
		if err := json.Unmarshal([]byte(raw), &schema); err != nil {
			t.Fatal(err)
		}
		if schema.Feedback != tc.want {
			t.Errorf("%s: got %q, want %q", manifest.GetProviderId(), schema.Feedback, tc.want)
		}
	}
}

func TestARelayReadsAdapterCallbacksByTheAdapterSetting(t *testing.T) {
	relay := smtp.New(smtp.Connection{}, false)
	out, err := relay.Callbacks.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: smtp.ID, SettingsVersion: 1}, Settings: map[string]string{"adapter": "eventPublishing"}, Method: "POST", Body: []byte(`{}`),
	})
	if err != nil || out.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC {
		t.Fatalf("an event without credentials: %v %v", out, err)
	}
	out, _ = relay.Callbacks.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{Account: &v1.Account{ProviderId: smtp.ID, SettingsVersion: 1}, Settings: map[string]string{"adapter": "other"}})
	if out.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED {
		t.Fatalf("an unknown adapter: %v", out)
	}
}

func TestInboundAdaptersNameTheHeadersTheirCallbacksEcho(t *testing.T) {
	headers := func(m *v1.ProviderManifest, name string) (ids, origin []*v1.EchoHeader) {
		for _, a := range m.GetInboundAdapters() {
			if a.GetName() == name {
				return a.GetMessageIdHeaders(), a.GetOriginHeaders()
			}
		}
		t.Fatalf("no adapter %s", name)
		return nil, nil
	}
	ids, origin := headers(smtp.NewPostmark(smtp.Connection{}, false).Manifest, smtp.PostmarkID)
	if len(ids) != 1 || ids[0].GetName() != "X-PM-Metadata-Sphericon-Message-Id" || ids[0].GetValue() != "{message_id}" ||
		len(origin) != 1 || origin[0].GetName() != "X-PM-Metadata-Sphericon-Origin" {
		t.Fatalf("Postmark echoes %v and %v", ids, origin)
	}
	ids, origin = headers(smtp.NewMailgun(smtp.Connection{}, false).Manifest, smtp.MailgunID)
	if len(ids) != 0 || len(origin) != 1 || origin[0].GetName() != "X-Mailgun-Variables" {
		t.Fatalf("Mailgun echoes %v and %v", ids, origin)
	}
	_, origin = headers(smtp.New(smtp.Connection{}, false).Manifest, "sns")
	if len(origin) != 1 || origin[0].GetName() != "X-SES-MESSAGE-TAGS" {
		t.Fatalf("a relay's sns adapter echoes %v", origin)
	}
}

// Two Authorization values are not one credential: neither is taken.
func TestPostmarkRefusesARepeatedAuthorization(t *testing.T) {
	basic := &http.Request{Header: http.Header{}}
	basic.SetBasicAuth("callback", "secret")
	value := []byte(basic.Header.Get("Authorization"))
	adapter := smtp.NewPostmark(smtp.Connection{}, false)
	for name, headers := range map[string][]*v1.CallbackHeader{
		"two values":  {{Name: "Authorization", Values: [][]byte{value, value}}},
		"two headers": {{Name: "Authorization", Values: [][]byte{value}}, {Name: "authorization", Values: [][]byte{value}}},
	} {
		out, err := adapter.Callbacks.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
			Account: &v1.Account{ProviderId: smtp.PostmarkID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"user": "callback", "password": "secret"})}, Method: "POST", Headers: headers,
			Body: []byte(`{}`),
		})
		if err != nil || out.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC {
			t.Errorf("%s: %v %v", name, out, err)
		}
	}
}
