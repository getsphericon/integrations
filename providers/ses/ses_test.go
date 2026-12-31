package ses_test

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/ses"
	"google.golang.org/protobuf/proto"
)

func TestSESRawEmail(t *testing.T) {
	type tag struct{ Name, Value string }
	base := tag{"sphericon-origin", "test"}
	a := tag{"ses:feedback-id-a", "test"}
	b := tag{"ses:feedback-id-b", "w_example"}
	for _, tc := range []struct {
		name, origin, workspace string
		want                    []tag
	}{
		{"both", "test", "w_example", []tag{base, a, b}},
		{"workspace only", "", "w_example", []tag{base, b}},
		{"invalid origin", "bad:origin", "w_example", []tag{base, b}},
		{"duplicate", "test", "test", []tag{base, a}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte("From: sender@example.com\r\nTo: recipient@example.com\r\nX-Custom: signed\r\n\r\n\xff\r\n")
			endpoint := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var got struct {
					Content struct {
						Raw struct{ Data []byte }
					}
					ConfigurationSetName string
					EmailTags            []tag
				}
				if r.URL.Path != "/v2/email/outbound-emails" || json.NewDecoder(r.Body).Decode(&got) != nil ||
					!bytes.Equal(got.Content.Raw.Data, raw) || got.ConfigurationSetName != "verified-set" {
					t.Error("SES did not receive raw MIME and the configuration set")
				}

				if !slices.Equal(got.EmailTags, tc.want) {
					t.Errorf("unexpected email tags: %v", got.EmailTags)
				}
				_, _ = w.Write([]byte(`{"MessageId":"message-accepted"}`))
			}))
			t.Cleanup(endpoint.Close)
			registry := executor.NewRegistry()
			if err := registry.Register(ses.New(endpoint.Client())); err != nil {
				t.Fatal(err)
			}
			for mode, executor := range map[string]integrations.EmailExecutor{
				"embedded": registry, "remote": integrationstest.Remote(t, registry),
			} {
				t.Run(mode, func(t *testing.T) {
					response, err := executor.SendEmail(t.Context(), &v1.SendEmailRequest{
						Account: &v1.Account{
							ProviderId: ses.ID, SettingsVersion: 1,
							Access: integrations.ByCredentials(map[string]string{"region": "eu-west-1", "accessKeyId": "fixture", "secretAccessKey": "fixture-secret", "endpoint": endpoint.URL}),
						},
						Settings:     map[string]string{"configurationSet": "verified-set", "testSend": "true", "feedbackIdA": tc.origin, "feedbackIdB": tc.workspace},
						EnvelopeFrom: "sender@example.com", EnvelopeTo: []string{"recipient@example.com"},
						Mime: raw,
					})
					if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED || response.GetMessageId() != "message-accepted" {
						t.Fatalf("unexpected acceptance: %v %v", response, err)
					}
				})
			}
		})
	}
}

func TestSESReports(t *testing.T) {
	password := rand.Text()
	requestHeaders := new(http.Request)
	requestHeaders.Header = make(http.Header)
	requestHeaders.SetBasicAuth("user", password)
	registry := executor.NewRegistry()
	if err := registry.Register(ses.New(nil)); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.CallbackExecutor{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		t.Run(mode, func(t *testing.T) {
			request := &v1.VerifyCallbackRequest{
				Account: &v1.Account{ProviderId: ses.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"user": "user", "password": password})}, Method: http.MethodPost,
				Settings: map[string]string{"adapter": "eventPublishing"},
				Headers:  []*v1.CallbackHeader{{Name: "Authorization", Values: [][]byte{[]byte(requestHeaders.Header.Get("Authorization"))}}},
			}
			for _, scenario := range []struct {
				event  string
				status v1.DeliveryStatus
				hard   bool
			}{
				{`"eventType":"Bounce","bounce":{"bounceType":"Permanent","bouncedRecipients":[{"emailAddress":"Member@example.com","status":"5.1.1"}]}`, v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED, true},
				{`"eventType":"Complaint","complaint":{"complainedRecipients":[{"emailAddress":"Member@example.com"}]}`, v1.DeliveryStatus_DELIVERY_STATUS_COMPLAINT, false},
			} {
				request.Body = []byte(`{"id":"evt","detail":{"mail":{"source":"hi@example.com","messageId":"msg"},` + scenario.event + `}}`)
				out, err := executor.VerifyCallback(t.Context(), request)
				if err != nil || out.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(out.GetNotices().GetNotices()) != 1 {
					t.Fatalf("verification failed: %v %v", out, err)
				}
				n := out.GetNotices().GetNotices()[0]
				if n.GetEventId() != "evt" || n.GetMessageId() != "msg" || n.GetDestination() != "member@example.com" ||
					n.GetStatus() != scenario.status || n.GetEmail().GetHardBounce() != scenario.hard {
					t.Fatalf("wrong notice: %v", n)
				}
			}
			request.Headers = nil
			out, err := executor.VerifyCallback(t.Context(), request)
			if err != nil || out.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC || len(out.GetNotices().GetNotices()) != 0 {
				t.Fatalf("unauthenticated report reached the app: %v %v", out, err)
			}
		})
	}
}

func TestSESPeriodicSendQuotaManifest(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(ses.New(nil)); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		t.Run(mode, func(t *testing.T) {
			manifests, err := executor.ListProviders(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if len(manifests) != 1 || manifests[0].GetProviderId() != ses.ID || !manifests[0].GetPeriodicSendQuota() {
				t.Fatal("expected SES to advertise periodic send quota checks")
			}
		})
	}
}

func TestSESCheckWarnsOfAMissingConfigurationSet(t *testing.T) {
	endpoint := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/email/configuration-sets/missing-set":
			w.Header().Set("X-Amzn-Errortype", "NotFoundException")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
		case "/v2/email/configuration-sets/known-set":
			_, _ = w.Write([]byte(`{"ConfigurationSetName":"known-set"}`))
		default:
			t.Errorf("unexpected SES operation %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(endpoint.Close)
	registry := executor.NewRegistry()
	if err := registry.Register(ses.New(endpoint.Client())); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.ConnectionChecker{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		t.Run(mode, func(t *testing.T) {
			for set, want := range map[string][]*v1.CheckWarning{
				"missing-set": {{Code: v1.CheckWarningCode_CHECK_WARNING_CODE_SETTING_NOT_FOUND, Property: "configurationSet"}},
				"known-set":   nil,
			} {
				report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					Account: &v1.Account{
						ProviderId: ses.ID, SettingsVersion: 1,
						Access: integrations.ByCredentials(map[string]string{"region": "eu-west-1", "accessKeyId": "fixture", "secretAccessKey": "fixture-secret", "endpoint": endpoint.URL}),
					},
					UseSettings: map[string]string{"configurationSet": set},
				})
				if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || len(report.GetWarnings()) != len(want) {
					t.Fatalf("set %q: check returned %v, %v", set, report, err)
				}
				for i, w := range want {
					if report.GetWarnings()[i].GetCode() != w.GetCode() || report.GetWarnings()[i].GetProperty() != w.GetProperty() {
						t.Fatalf("set %q: warning %v, want %v", set, report.GetWarnings()[i], w)
					}
				}
			}
		})
	}
}

func TestSESCheckSuppliesMailFromExpectations(t *testing.T) {
	service := serve(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/email/identities/reject.example.com":
			_, _ = w.Write([]byte(`{"MailFromAttributes":{"MailFromDomain":"bounce.reject.example.com","MailFromDomainStatus":"FAILED","BehaviorOnMxFailure":"REJECT_MESSAGE"}}`))
		case "/v2/email/identities/fallback.example.com":
			_, _ = w.Write([]byte(`{"MailFromAttributes":{"MailFromDomain":"bounce.fallback.example.com","MailFromDomainStatus":"SUCCESS","BehaviorOnMxFailure":"USE_DEFAULT_VALUE"}}`))
		case "/v2/email/identities/default.example.com":
			_, _ = w.Write([]byte(`{}`))
		case "/v2/email/identities/denied.example.com":
			w.Header().Set("X-Amzn-Errortype", "AccessDeniedException")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"denied"}`))
		default:
			t.Errorf("unexpected SES operation %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	amazon := &v1.MailFromCheck{
		MxTarget: "feedback-smtp.eu-west-1.amazonses.com", MxPreference: 10,
		SpfInclude: "amazonses.com", RecommendedTxt: "v=spf1 include:amazonses.com ~all",
	}
	registry := executor.NewRegistry()
	if err := registry.Register(ses.New(service)); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.ConnectionChecker{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		t.Run(mode, func(t *testing.T) {
			for _, scenario := range []struct {
				domain   string
				owner    string
				status   v1.MailFromStatus
				behavior v1.MxFailureBehavior
			}{
				{"reject.example.com", "bounce.reject.example.com", v1.MailFromStatus_MAIL_FROM_STATUS_FAILED, v1.MxFailureBehavior_MX_FAILURE_BEHAVIOR_REJECT},
				{"fallback.example.com", "bounce.fallback.example.com", v1.MailFromStatus_MAIL_FROM_STATUS_SUCCESS, v1.MxFailureBehavior_MX_FAILURE_BEHAVIOR_FALL_BACK},
				{domain: "default.example.com"},
				{domain: "denied.example.com"},
			} {
				for _, service := range []struct {
					name, endpoint string
					records        *v1.MailFromCheck
				}{
					{"Amazon", "", amazon},
					{"compatible service", "https://ses.example.com", &v1.MailFromCheck{}},
				} {
					t.Run(scenario.domain+" "+service.name, func(t *testing.T) {
						report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
							Account: &v1.Account{
								ProviderId: ses.ID, SettingsVersion: 1,
								Access: integrations.ByCredentials(map[string]string{"region": "eu-west-1", "accessKeyId": "fixture", "secretAccessKey": "fixture-secret", "endpoint": service.endpoint}),
							},
							EmailDomain: scenario.domain,
						})
						if err != nil {
							t.Fatal(err)
						}
						if scenario.domain == "denied.example.com" {
							if report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED || report.GetMailFrom() != nil {
								t.Fatalf("expected permission denied and no requirements, got %v", report)
							}
							return
						}
						want := proto.CloneOf(service.records)
						want.Domain, want.Status, want.MxFailureBehavior = scenario.owner, scenario.status, scenario.behavior
						if report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || !proto.Equal(want, report.GetMailFrom()) {
							t.Fatalf("MAIL FROM = %v, want %v", report.GetMailFrom(), want)
						}
					})
				}
			}
		})
	}
}

// An SES-compatible service may have no account call.
func TestSESCheckOfAnAccountWithoutGetAccount(t *testing.T) {
	const refusedKey = "signed-with-a-wrong-secret"
	service := serve(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/email/account" {
			t.Errorf("unexpected SES operation %s", r.URL.Path)
		}
		code, status := "NotFoundException", http.StatusNotFound
		if strings.Contains(r.Header.Get("Authorization"), "Credential="+refusedKey+"/") {
			code, status = "SignatureDoesNotMatch", http.StatusForbidden
		}
		w.Header().Set("X-Amzn-Errortype", code)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"message":"refused"}`))
	})
	registry := executor.NewRegistry()
	if err := registry.Register(ses.New(service)); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.ConnectionChecker{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		t.Run(mode, func(t *testing.T) {
			for _, scenario := range []struct {
				name, endpoint, key string
				want                *v1.CheckConnectionResponse
			}{
				{"compatible service", "https://ses.example.com", "fixture", &v1.CheckConnectionResponse{
					Access: v1.CheckState_CHECK_STATE_AVAILABLE,
				}},
				{"compatible service, wrong secret", "https://ses.example.com", refusedKey, &v1.CheckConnectionResponse{
					Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
				}},
				{"Amazon", "", "fixture", &v1.CheckConnectionResponse{
					Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
				}},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
						Account: &v1.Account{
							ProviderId: ses.ID, SettingsVersion: 1,
							Access: integrations.ByCredentials(map[string]string{"region": "eu-west-1", "accessKeyId": scenario.key, "secretAccessKey": "fixture-secret", "endpoint": scenario.endpoint}),
						},
					})
					if err != nil || !proto.Equal(scenario.want, report) {
						t.Fatalf("check returned %v, %v, want %v", report, err, scenario.want)
					}
				})
			}
		})
	}
}

// serve answers the adapter's calls in process, whatever host they are addressed to.
func serve(handler http.HandlerFunc) *http.Client {
	return &http.Client{Transport: accountTransport(func(r *http.Request) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		handler(recorder, r)
		return recorder.Result(), nil
	})}
}
