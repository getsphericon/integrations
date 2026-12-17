package integrations_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/twilio"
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
		fmt.Fprintf(w, `{"sid":%q}`, twilioMessage)
	}))
	defer fixture.Close()
	registry := integrations.NewRegistry()
	if err := registry.Register(twilio.New(fixture.Client(), fixture.URL)); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": newRemoteFixture(t, registry)} {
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
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": newRemoteFixture(t, registry)} {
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
			updates := response.GetSmsUpdates()
			if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(updates) != 1 ||
				updates[0].GetDestination() != "+12025550101" || updates[0].GetText() != "STOP" {
				t.Fatalf("want normalized reply, got %v, %v", response, err)
			}
			request.Url = "https://example.com/hooks/rotated-key"
			response, err = verify.VerifyCallback(t.Context(), request)
			if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC || len(response.GetSmsUpdates()) != 0 {
				t.Fatalf("want rejection after changing the URL, got %v, %v", response, err)
			}
		})
	}
}
