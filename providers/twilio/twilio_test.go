package twilio_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/twilio"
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
	registry := integrations.NewRegistry()
	if err := registry.Register(twilio.New(fixture.Client(), fixture.URL)); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
				ProviderId: "twilio", SettingsVersion: 1,
				Credentials: map[string]string{"accountSid": twilioAccount, "authToken": "fixture-token"},
				Settings:    map[string]string{"senderKind": "service", "from": twilioService},
				To:          "+12025550101", Body: "Example", DeliveryCallbackUrl: "https://example.com/hook",
			})
			if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED || response.GetMessageId() != twilioMessage {
				t.Fatalf("want provider acceptance ID, got %v, %v", response, err)
			}
		})
	}
}

func TestTwilioVerifiesInboundSMSInBothModes(t *testing.T) {
	registry := integrations.NewRegistry()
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
			verify := executor.(integrations.CallbackExecutor)
			request := &v1.VerifyCallbackRequest{
				ProviderId: "twilio", Url: fixtureURL, Method: http.MethodPost,
				Credentials: map[string]string{"accountSid": twilioAccount, "authToken": "fixture-token"},
				Settings:    map[string]string{"senderKind": "number", "from": "+12025550102"},
				Body:        []byte(form.Encode()),
				Headers:     []*v1.CallbackHeader{{Name: "X-Twilio-Signature", Values: [][]byte{[]byte("0G8hXyjRTl4VmNBPw6fa1z/Cubw=")}}},
			}
			response, err := verify.VerifyCallback(t.Context(), request)
			updates := response.GetSmsUpdates().GetUpdates()
			if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(updates) != 1 ||
				updates[0].GetDestination() != "+12025550101" || updates[0].GetText() != "STOP" ||
				response.GetSmsUpdates() == nil || string(response.GetAcknowledgement().GetBody()) != "<Response/>" {
				t.Fatalf("want normalized reply, got %v, %v", response, err)
			}
			request.Url = "https://example.com/hooks/rotated-key"
			response, err = verify.VerifyCallback(t.Context(), request)
			if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC || len(response.GetSmsUpdates().GetUpdates()) != 0 {
				t.Fatalf("want rejection after changing the URL, got %v, %v", response, err)
			}
		})
	}
}

func TestTwilioAdvertisesThatItRegistersSMSCallbacks(t *testing.T) {
	registry := integrations.NewRegistry()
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
			if !slices.Contains(advertised, v1.Capability_CAPABILITY_SMS_CALLBACK_SETUP) ||
				slices.Contains(required, v1.Capability_CAPABILITY_SMS_CALLBACK_SETUP) {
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
	registry := integrations.NewRegistry()
	if err := registry.Register(twilio.New(fixture.Client(), fixture.URL)); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			setup := executor.(integrations.SMSCallbackConfigurer)
			response, err := setup.ConfigureSMSCallback(t.Context(), &v1.ConfigureSMSCallbackRequest{
				ProviderId: "twilio", SettingsVersion: 1,
				Credentials: map[string]string{"accountSid": twilioAccount, "authToken": "fixture-token"},
				Settings:    map[string]string{"senderKind": "service", "from": twilioService},
				Url:         hook,
			})
			if err != nil || !response.GetRegistered() || response.GetIssue() != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
				t.Fatalf("want registered callback, got %v, %v", response, err)
			}
		})
	}
}
