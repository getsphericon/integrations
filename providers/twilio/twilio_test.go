package twilio_test

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/twilio"
	"google.golang.org/protobuf/proto"
)

var twilioAccount = "AC" + strings.Repeat("01234567", 4)
var twilioService = "MG" + strings.Repeat("01234567", 4)
var twilioMessage = "SM" + strings.Repeat("01234567", 4)

func TestTwilioSendsThroughMessagingService(t *testing.T) {
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, _ := r.BasicAuth()
		if r.Method != http.MethodPost || r.URL.Path != "/2010-04-01/Accounts/"+twilioAccount+"/Messages.json" ||
			user != twilioAccount || password != "fixture-token" ||
			r.PostFormValue("MessagingServiceSid") != twilioService || r.PostFormValue("From") != "" ||
			r.PostFormValue("To") != "+12025550101" || r.PostFormValue("Body") != "Example" ||
			r.PostFormValue("StatusCallback") != "https://example.com/hook" {
			t.Error("unexpected send request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		if _, err := fmt.Fprintf(w, `{"sid":%q}`, twilioMessage); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer fixture.Close()
	registry := executor.NewRegistry()
	if err := registry.Register(twilio.New(fixture.Client(), fixture.URL)); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
				Account: &v1.Account{
					ProviderId: "twilio", SettingsVersion: 1,
					Access: integrations.ByCredentials(map[string]string{"accountSid": twilioAccount, "authToken": "fixture-token"}),
				},
				Settings: map[string]string{"senderKind": "service", "from": twilioService},
				To:       "+12025550101", Body: "Example", DeliveryCallbackUrl: "https://example.com/hook",
			})
			if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED || response.GetMessageId() != twilioMessage {
				t.Fatalf("want provider acceptance ID, got %v, %v", response, err)
			}
		})
	}
}

func TestTwilioVerifiesInboundSMSInBothModes(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(twilio.New(nil, "")); err != nil {
		t.Fatal(err)
	}
	fixtureURL := "https://example.com/hooks/fixture-key"
	values := map[string]string{
		"AccountSid": twilioAccount, "Body": "STOP", "From": "+12025550101",
		"To": "+12025550102", "MessageSid": twilioMessage,
	}
	form := make(url.Values, len(values))
	for k, v := range values {
		form.Set(k, v)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			request := &v1.VerifyCallbackRequest{
				Account: &v1.Account{
					ProviderId: "twilio", SettingsVersion: 1,
					Access: integrations.ByCredentials(map[string]string{"accountSid": twilioAccount, "authToken": "fixture-token"}),
				},
				Url: fixtureURL, Method: http.MethodPost,
				Settings: map[string]string{"senderKind": "number", "from": "+12025550102"},
				Body:     []byte(form.Encode()),
				Headers:  []*v1.CallbackHeader{{Name: "X-Twilio-Signature", Values: [][]byte{[]byte("0G8hXyjRTl4VmNBPw6fa1z/Cubw=")}}},
			}
			response, err := executor.VerifyCallback(t.Context(), request)
			updates := response.GetSms().GetUpdates()
			if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(updates) != 1 ||
				updates[0].GetDestination() != "+12025550101" || updates[0].GetText() != "STOP" ||
				response.GetSms() == nil || string(response.GetAcknowledgement().GetBody()) != "<Response/>" {
				t.Fatalf("want normalized reply, got %v, %v", response, err)
			}
			if updates[0].GetOptedOut() {
				t.Fatalf("a reply Twilio gave no verdict on: %v", updates)
			}
			for keyword, optedOut := range map[string]bool{"STOP": true, "HELP": false, "START": false} {
				answered := maps.Clone(form)
				answered.Set("OptOutType", keyword)
				reply, err := executor.VerifyCallback(t.Context(), twilioCallback(fixtureURL, fixtureURL, "fixture-token", answered))
				if err != nil || len(reply.GetSms().GetUpdates()) != 1 || reply.GetSms().GetUpdates()[0].GetOptedOut() != optedOut {
					t.Fatalf("%s: unexpected reply: %v, %v", keyword, reply, err)
				}
			}
			request.Url = "https://example.com/hooks/rotated-key"
			response, err = executor.VerifyCallback(t.Context(), request)
			if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC || len(response.GetSms().GetUpdates()) != 0 {
				t.Fatalf("want rejection after changing the URL, got %v, %v", response, err)
			}
		})
	}
}

func TestTwilioAdvertisesThatItRegistersSMSCallbacks(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(twilio.New(nil, "")); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			providers, err := executor.ListProviders(t.Context())
			if err != nil || len(providers) != 1 {
				t.Fatalf("want the Twilio manifest, got %d providers, %v", len(providers), err)
			}
			advertised, required := providers[0].GetCapabilities(), providers[0].GetRequiredCapabilities()
			if !slices.Contains(advertised, v1.Capability_CAPABILITY_HOOK_SETUP) ||
				slices.Contains(required, v1.Capability_CAPABILITY_HOOK_SETUP) {
				t.Fatalf("want callback setup advertised and not required, got %v, required %v", advertised, required)
			}
		})
	}
}

func TestTwilioConfiguresMessagingServiceCallbacksInBothModes(t *testing.T) {
	const hook = "https://example.com/hooks/fixture"
	path := "/v1/Services/" + twilioService
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			t.Errorf("unexpected path %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodPost && (r.PostFormValue("InboundRequestUrl") != hook ||
			r.PostFormValue("InboundMethod") != http.MethodPost || r.PostFormValue("StatusCallback") != hook ||
			r.PostFormValue("UseInboundWebhookOnNumber") != "false") {
			t.Error("unexpected callback registration form")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, err := fmt.Fprintf(w, `{"sid":%q}`, twilioService); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer fixture.Close()
	registry := executor.NewRegistry()
	if err := registry.Register(twilio.New(fixture.Client(), fixture.URL)); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			response, err := executor.ConfigureHook(t.Context(), &v1.ConfigureHookRequest{
				Account: &v1.Account{
					ProviderId: "twilio", SettingsVersion: 1,
					Access: integrations.ByCredentials(map[string]string{"accountSid": twilioAccount, "authToken": "fixture-token"}),
				},
				Settings: map[string]string{"senderKind": "service", "from": twilioService},
				Url:      hook, Action: v1.HookAction_HOOK_ACTION_REGISTER,
			})
			if err != nil || !response.GetRegistered() || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
				t.Fatalf("want registered callback, got %v, %v", response, err)
			}
		})
	}
}

const readHook = "https://example.com/hooks/fixture"

var twilioNumberSID = "PN" + strings.Repeat("01234567", 4)

// readFixture serves a Twilio account holding one number and the services above it.
func readFixture(t *testing.T, number map[string]any, services []map[string]any, memberOf map[string]bool) *httptest.Server {
	t.Helper()
	number["sid"], number["phone_number"] = twilioNumberSID, "+12025550101"
	writeJSON := func(w http.ResponseWriter, body any) {
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("write response: %v", err)
		}
	}
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("a read must not write, got %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/IncomingPhoneNumbers.json"):
			writeJSON(w, map[string]any{"incoming_phone_numbers": []any{number}})
		case r.URL.Path == "/v1/Services":
			writeJSON(w, map[string]any{"services": services})
		case r.URL.Path == "/v1/Services/"+twilioService+"/PhoneNumbers":
			members := []any{}
			if memberOf[twilioService] {
				members = append(members, map[string]any{"sid": twilioNumberSID})
			}
			writeJSON(w, map[string]any{"phone_numbers": members})
		case r.URL.Path == "/v1/Services/"+twilioService:
			writeJSON(w, services[0])
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fixture.Close)
	return fixture
}

func TestTwilioReadsSMSCallbackInBothModes(t *testing.T) {
	number := func(fields map[string]any) map[string]any {
		for key, value := range map[string]any{"sms_url": readHook, "sms_method": "POST", "sms_application_sid": "", "sms_fallback_url": ""} {
			if _, ok := fields[key]; !ok {
				fields[key] = value
			}
		}
		return fields
	}
	idleService := map[string]any{"sid": twilioService, "inbound_request_url": "", "use_inbound_webhook_on_number": false}
	cases := map[string]struct {
		number   map[string]any
		services []map[string]any
		member   bool
		sender   map[string]string
		service  map[string]any
		url      string
		held     bool
	}{
		"a number with our address":               {number: number(map[string]any{}), services: []map[string]any{idleService}, url: readHook},
		"a number with none":                      {number: map[string]any{"sms_url": "", "sms_method": "POST", "sms_application_sid": "", "sms_fallback_url": ""}, services: []map[string]any{idleService}},
		"a number held by an application":         {number: number(map[string]any{"sms_application_sid": "AP" + strings.Repeat("0", 32)}), services: []map[string]any{idleService}, url: readHook, held: true},
		"a number held by a fallback URL":         {number: number(map[string]any{"sms_fallback_url": "https://other.example.com/fallback"}), services: []map[string]any{idleService}, url: readHook, held: true},
		"a number answered with GET":              {number: number(map[string]any{"sms_method": "GET"}), services: []map[string]any{idleService}, url: readHook, held: true},
		"a number in a service":                   {number: number(map[string]any{}), services: []map[string]any{idleService}, member: true, url: readHook, held: true},
		"a number in a service that defers to it": {number: number(map[string]any{}), services: []map[string]any{{"sid": twilioService, "use_inbound_webhook_on_number": true}}, member: true, url: readHook},
		"a service with our address": {sender: map[string]string{"senderKind": "service", "from": twilioService}, number: map[string]any{},
			services: []map[string]any{{"sid": twilioService, "inbound_request_url": readHook, "use_inbound_webhook_on_number": false}}, url: readHook},
		"a service whose numbers take inbound": {sender: map[string]string{"senderKind": "service", "from": twilioService}, number: map[string]any{},
			services: []map[string]any{{"sid": twilioService, "inbound_request_url": readHook, "use_inbound_webhook_on_number": true}}, url: readHook, held: true},
		"a service with none": {sender: map[string]string{"senderKind": "service", "from": twilioService}, number: map[string]any{},
			services: []map[string]any{{"sid": twilioService, "inbound_request_url": "", "use_inbound_webhook_on_number": false}}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fixture := readFixture(t, tc.number, tc.services, map[string]bool{twilioService: tc.member})
			registry := executor.NewRegistry()
			if err := registry.Register(twilio.New(fixture.Client(), fixture.URL)); err != nil {
				t.Fatal(err)
			}
			settings := tc.sender
			if settings == nil {
				settings = map[string]string{"senderKind": "number", "from": "+12025550101"}
			}
			for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
				t.Run(mode, func(t *testing.T) {
					response, err := executor.InspectHook(t.Context(), &v1.InspectHookRequest{
						Account: &v1.Account{
							ProviderId: "twilio", SettingsVersion: 1,
							Access: integrations.ByCredentials(map[string]string{"accountSid": twilioAccount, "authToken": "fixture-token"}),
						},
						Settings: settings,
					})
					if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED ||
						response.GetUrl() != tc.url || response.GetHeldElsewhere() != tc.held {
						t.Fatalf("want url %q held %v, got %v, %v", tc.url, tc.held, response, err)
					}
				})
			}
		})
	}
}

func TestTwilioAnswersUnsupportedForAnAlphanumericSenderInBothModes(t *testing.T) {
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("an alphanumeric sender has no callback, got %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	defer fixture.Close()
	registry := executor.NewRegistry()
	if err := registry.Register(twilio.New(fixture.Client(), fixture.URL)); err != nil {
		t.Fatal(err)
	}
	credentials := map[string]string{"accountSid": twilioAccount, "authToken": "fixture-token"}
	settings := map[string]string{"senderKind": "alphanumeric", "from": "Example"}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			written, err := executor.ConfigureHook(t.Context(), &v1.ConfigureHookRequest{
				Account: &v1.Account{ProviderId: "twilio", SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}, Settings: settings, Url: readHook, Action: v1.HookAction_HOOK_ACTION_REGISTER,
			})
			if err != nil || written.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED || written.GetRegistered() {
				t.Fatalf("want unsupported write, got %v, %v", written, err)
			}
			read, err := executor.InspectHook(t.Context(), &v1.InspectHookRequest{
				Account: &v1.Account{ProviderId: "twilio", SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}, Settings: settings,
			})
			if err != nil || read.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
				t.Fatalf("want unsupported read, got %v, %v", read, err)
			}
		})
	}
}

func TestTwilioCarriesItsErrorCodeOfARefusedCallbackCallInBothModes(t *testing.T) {
	const hook = "https://example.com/hooks/fixture"
	credentials := map[string]string{"accountSid": twilioAccount, "authToken": "fixture-token"}
	settings := map[string]string{"senderKind": "service", "from": twilioService}
	// refuseOn is the method Twilio refuses: the write refuses the POST after its lookup, the read its GET.
	serve := func(t *testing.T, refuseOn, body string) *executor.Registry {
		fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != refuseOn {
				if _, err := fmt.Fprintf(w, `{"sid":%q}`, twilioService); err != nil {
					t.Errorf("write response: %v", err)
				}
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			if _, err := fmt.Fprint(w, body); err != nil {
				t.Errorf("write response: %v", err)
			}
		}))
		t.Cleanup(fixture.Close)
		registry := executor.NewRegistry()
		if err := registry.Register(twilio.New(fixture.Client(), fixture.URL)); err != nil {
			t.Fatal(err)
		}
		return registry
	}
	for name, tc := range map[string]struct {
		body string
		want int32
	}{"with a code": {`{"code":20003}`, 20003}, "without a code": {`{"message":"denied"}`, 0}} {
		for _, mode := range []string{"embedded", "remote"} {
			executor := func(t *testing.T, refuseOn string) integrations.HookConfigurer {
				registry := serve(t, refuseOn, tc.body)
				if mode == "remote" {
					return integrationstest.Remote(t, registry)
				}
				return registry
			}
			t.Run(name+"/"+mode, func(t *testing.T) {
				written, err := executor(t, http.MethodPost).ConfigureHook(t.Context(), &v1.ConfigureHookRequest{
					Account: &v1.Account{ProviderId: "twilio", SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}, Settings: settings, Url: hook, Action: v1.HookAction_HOOK_ACTION_REGISTER,
				})
				if err != nil || written.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || written.GetIssue().GetErrorCode() != tc.want {
					t.Fatalf("want refused write with code %d, got %v, %v", tc.want, written, err)
				}
				read, err := executor(t, http.MethodGet).InspectHook(t.Context(), &v1.InspectHookRequest{
					Account: &v1.Account{ProviderId: "twilio", SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}, Settings: settings,
				})
				if err != nil || read.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || read.GetIssue().GetErrorCode() != tc.want {
					t.Fatalf("want refused read with code %d, got %v, %v", tc.want, read, err)
				}
			})
		}
	}
}

func TestTwilioReleasesOnlyItsOwnSMSCallbackInBothModes(t *testing.T) {
	const foreignHook = "https://other.example.com/hooks/fixture"
	for _, mode := range []string{"embedded", "remote"} {
		t.Run(mode, func(t *testing.T) {
			for _, initial := range []string{"", foreignHook, readHook} {
				t.Run(initial, func(t *testing.T) {
					current := initial
					endpoint := "/v1/Services/" + twilioService
					fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path != endpoint {
							http.NotFound(w, r)
							return
						}
						if r.Method == http.MethodPost {
							if current != readHook {
								t.Error("release wrote to a free or foreign callback")
							}
							if err := r.ParseForm(); err != nil || !r.PostForm.Has("InboundRequestUrl") || !r.PostForm.Has("StatusCallback") || r.PostFormValue("StatusCallback") != "" {
								t.Error("release must clear both callback URLs")
							}
							current = r.PostFormValue("InboundRequestUrl")
						}
						if err := json.NewEncoder(w).Encode(map[string]string{
							"sid": twilioService, "inbound_request_url": current, "status_callback": current,
						}); err != nil {
							t.Errorf("write response: %v", err)
						}
					}))
					t.Cleanup(fixture.Close)
					registry := executor.NewRegistry()
					if err := registry.Register(twilio.New(fixture.Client(), fixture.URL)); err != nil {
						t.Fatal(err)
					}
					var executor integrations.Executor = registry
					if mode == "remote" {
						executor = integrationstest.Remote(t, registry)
					}
					credentials := map[string]string{"accountSid": twilioAccount, "authToken": "fixture-token"}
					settings := map[string]string{"senderKind": "service", "from": twilioService}
					response, err := executor.ConfigureHook(t.Context(), &v1.ConfigureHookRequest{
						Account: &v1.Account{ProviderId: "twilio", SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}, Settings: settings,
						Url: readHook, Action: v1.HookAction_HOOK_ACTION_RELEASE,
					})
					if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED ||
						response.GetRegistered() || response.GetHeldElsewhere() != (initial == foreignHook) {
						t.Fatalf("release returned %v, %v", response, err)
					}
					var want string
					if initial == foreignHook {
						want = foreignHook
					}
					observed, err := executor.InspectHook(t.Context(), &v1.InspectHookRequest{
						Account: &v1.Account{ProviderId: "twilio", SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}, Settings: settings,
					})
					if err != nil || observed.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED || observed.GetUrl() != want {
						t.Fatalf("after release want URL %q, got %v, %v", want, observed, err)
					}
				})
			}
		})
	}
}

// twilioInBothModes is the adapter over the fixture API at endpoint, embedded and behind gRPC.
func twilioInBothModes(t *testing.T, client *http.Client, endpoint string) map[string]integrations.Executor {
	t.Helper()
	registry := executor.NewRegistry()
	if err := registry.Register(twilio.New(client, endpoint)); err != nil {
		t.Fatal(err)
	}
	return map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)}
}

func TestTwilioReadsWhatARefusedSendMeansInBothModes(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		code   int32
		want   v1.FailureKind
	}{
		"credentials refused":      {http.StatusUnauthorized, 20003, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
		"account not active":       {http.StatusBadRequest, 20005, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
		"sender not the account's": {http.StatusBadRequest, 21606, v1.FailureKind_FAILURE_KIND_PERMISSION},
		"too many requests":        {http.StatusTooManyRequests, 20429, v1.FailureKind_FAILURE_KIND_THROTTLED},
		"queue full":               {http.StatusBadRequest, 21611, v1.FailureKind_FAILURE_KIND_THROTTLED},
		"invalid number":           {http.StatusBadRequest, 21211, v1.FailureKind_FAILURE_KIND_DESTINATION},
		"opted out":                {http.StatusBadRequest, 21610, v1.FailureKind_FAILURE_KIND_OPTED_OUT},
		"no mobile number":         {http.StatusBadRequest, 21614, v1.FailureKind_FAILURE_KIND_DEAD_NUMBER},
		"filtered content":         {http.StatusBadRequest, 30007, v1.FailureKind_FAILURE_KIND_CONTENT},
		"an unknown code":          {http.StatusBadRequest, 29999, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				if _, err := fmt.Fprintf(w, `{"code":%d,"message":"The number +12025550101 was refused"}`, tc.code); err != nil {
					t.Errorf("write response: %v", err)
				}
			}))
			defer fixture.Close()
			for mode, executor := range twilioInBothModes(t, fixture.Client(), fixture.URL) {
				response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
					Account: &v1.Account{
						ProviderId: "twilio", SettingsVersion: 1,
						Access: integrations.ByCredentials(map[string]string{"accountSid": twilioAccount, "authToken": "fixture-token"}),
					},
					Settings: map[string]string{"senderKind": "number", "from": "+12025550102"},
					To:       "+12025550101", Body: "Example",
				})
				if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED ||
					response.GetResult().GetFailureKind() != tc.want || response.GetResult().GetErrorCode() != tc.code {
					t.Fatalf("%s: want refusal %v with code %d, got %v, %v", mode, tc.want, tc.code, response, err)
				}
			}
		})
	}
}

// Twilio may have taken a message whose request timed out.
func TestTwilioLeavesAcceptanceUnknownInBothModes(t *testing.T) {
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusRequestTimeout)
	}))
	defer fixture.Close()
	for mode, executor := range twilioInBothModes(t, fixture.Client(), fixture.URL) {
		response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
			Account: &v1.Account{
				ProviderId: "twilio", SettingsVersion: 1,
				Access: integrations.ByCredentials(map[string]string{"accountSid": twilioAccount, "authToken": "fixture-token"}),
			},
			Settings: map[string]string{"senderKind": "number", "from": "+12025550102"},
			To:       "+12025550101", Body: "Example",
		})
		if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED {
			t.Fatalf("%s: want unknown acceptance, got %v, %v", mode, response, err)
		}
	}
}

func TestTwilioSendsFromANumberWithAnAPIKey(t *testing.T) {
	const keySecret = "fixture-key-secret"
	key := "SK" + strings.Repeat("01234567", 4)
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, _ := r.BasicAuth()
		if r.URL.Path != "/2010-04-01/Accounts/"+twilioAccount+"/Messages.json" || user != key || password != keySecret ||
			r.PostFormValue("From") != "+12025550102" || r.PostFormValue("MessagingServiceSid") != "" {
			t.Error("unexpected send request")
		}
		w.WriteHeader(http.StatusCreated)
		if _, err := fmt.Fprintf(w, `{"sid":%q}`, twilioMessage); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer fixture.Close()
	for mode, executor := range twilioInBothModes(t, fixture.Client(), fixture.URL) {
		response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
			Account: &v1.Account{
				ProviderId: "twilio", SettingsVersion: 1,
				Access: integrations.ByCredentials(map[string]string{
					"accountSid": twilioAccount, "authToken": "fixture-token", "apiKeySid": key, "apiKeySecret": keySecret,
				}),
			},
			Settings: map[string]string{"senderKind": "number", "from": "+12025550102"},
			To:       "+12025550101", Body: "Example",
		})
		if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
			t.Fatalf("%s: want acceptance, got %v, %v", mode, response, err)
		}
	}
}

func twilioCallback(signedURL, postedTo, token string, form url.Values) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{
			ProviderId: "twilio", SettingsVersion: 1,
			Access: integrations.ByCredentials(map[string]string{"accountSid": twilioAccount, "authToken": "fixture-token"}),
		},
		Method: http.MethodPost, Url: postedTo, Body: []byte(form.Encode()),
		Headers:  []*v1.CallbackHeader{{Name: "X-Twilio-Signature", Values: [][]byte{[]byte(signTwilio(token, signedURL, form))}}},
		Settings: map[string]string{"senderKind": "number", "from": "+12025550102"},
	}
}

func signTwilio(token, signedURL string, form url.Values) string {
	content := signedURL
	for _, name := range slices.Sorted(maps.Keys(form)) {
		content += name + form.Get(name)
	}
	mac := hmac.New(sha1.New, []byte(token))
	_, _ = mac.Write([]byte(content))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func TestTwilioTakesACallbackSignedForItsURLAlone(t *testing.T) {
	const hook = "https://example.com/hooks/key"
	form := url.Values{"AccountSid": {twilioAccount}, "MessageSid": {twilioMessage}, "MessageStatus": {"delivered"}, "To": {"+12025550101"}}
	for name, tc := range map[string]struct {
		signedFor, postedTo, token string
		want                       v1.CallbackOutcome
	}{
		"its URL":              {hook, hook, "fixture-token", v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED},
		"its URL with a query": {hook + "?region=ie1", hook + "?region=ie1", "fixture-token", v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED},
		"a changed query":      {hook + "?region=ie1", hook + "?region=us1", "fixture-token", v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"a dropped query":      {hook + "?region=ie1", hook, "fixture-token", v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"another host":         {"https://attacker.example/hooks/key", hook, "fixture-token", v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"another token":        {hook, hook, "another-token", v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
	} {
		t.Run(name, func(t *testing.T) {
			for mode, executor := range twilioInBothModes(t, nil, "") {
				response, err := executor.VerifyCallback(t.Context(), twilioCallback(tc.signedFor, tc.postedTo, tc.token, form))
				if err != nil || response.GetOutcome() != tc.want {
					t.Fatalf("%s: want %v, got %v, %v", mode, tc.want, response, err)
				}
			}
		})
	}
}

func TestTwilioReadsWhatADeliveryReportMeans(t *testing.T) {
	const hook = "https://example.com/hooks/key"
	undelivered := v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
	for name, tc := range map[string]struct {
		status, code string
		want         *v1.DeliveryNotice
	}{
		"on the way":       {"sent", "", nil},
		"delivered":        {"delivered", "", &v1.DeliveryNotice{Status: v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS}},
		"unreachable":      {"undelivered", "30003", &v1.DeliveryNotice{Status: undelivered, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS, Code: "30003"}},
		"failed":           {"failed", "30005", &v1.DeliveryNotice{Status: undelivered, FailureKind: v1.FailureKind_FAILURE_KIND_DEAD_NUMBER, Code: "30005"}},
		"a landline":       {"undelivered", "30006", &v1.DeliveryNotice{Status: undelivered, FailureKind: v1.FailureKind_FAILURE_KIND_DEAD_NUMBER, Code: "30006"}},
		"filtered content": {"undelivered", "30007", &v1.DeliveryNotice{Status: undelivered, FailureKind: v1.FailureKind_FAILURE_KIND_CONTENT, Code: "30007"}},
	} {
		t.Run(name, func(t *testing.T) {
			form := url.Values{"AccountSid": {twilioAccount}, "MessageSid": {twilioMessage}, "MessageStatus": {tc.status}, "To": {"+12025550101"}}
			if tc.code != "" {
				form.Set("ErrorCode", tc.code)
			}
			var want []*v1.DeliveryNotice
			if tc.want != nil {
				tc.want.EventId, tc.want.MessageId, tc.want.Destination = twilioMessage+"/"+tc.status, twilioMessage, "+12025550101"
				want = append(want, tc.want)
			}
			for mode, executor := range twilioInBothModes(t, nil, "") {
				response, err := executor.VerifyCallback(t.Context(), twilioCallback(hook, hook, "fixture-token", form))
				if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED ||
					!slices.EqualFunc(response.GetSms().GetNotices(), want, func(a, b *v1.DeliveryNotice) bool { return proto.Equal(a, b) }) {
					t.Fatalf("%s: want %v, got %v, %v", mode, want, response, err)
				}
			}
		})
	}
}
