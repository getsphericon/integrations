package googleleads_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/googleleads"
)

const key = "example-webhook-key"

// The payload follows the samples of Google's webhook documentation.
func payload(more, columns string) string {
	return `{"lead_id":"Cj0KCQjwit_8BRCoARIsAIx3Rj7g","api_version":"1.0","form_id":123456789,"campaign_id":9007199254740993,
		"adgroup_id":0,"creative_id":222,"gcl_id":"private-value","google_key":"` + key + `"` + more + `,"user_column_data":[` + columns + `]}`
}

func column(id, value string) string {
	return `{"column_id":"` + id + `","column_name":"private-value","string_value":"` + value + `"}`
}

var columns = strings.Join([]string{
	column("FULL_NAME", "Laura Palmer"), column("EMAIL", "laura@example.com"), column("PHONE_NUMBER", "+1 650-555-0123"),
	column("PHONE_NUMBER_VERIFIED", "true"), column("COMPANY_NAME", "private-value"), column("VEHICLE_MODEL", "private-value"),
	column("what_do_you_need?", "private-value"),
}, ",")

func request(body string) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: googleleads.ID, SettingsVersion: googleleads.SettingsVersion}, Method: http.MethodPost,
		Url: "https://app.example.com/hooks/example", Body: []byte(body), Settings: map[string]string{"webhookKey": key},
	}
}

func each(t *testing.T, run func(t *testing.T, executor integrations.CallbackExecutor)) {
	t.Helper()
	registry := executor.NewRegistry()
	if err := registry.Register(googleleads.New()); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "grpc": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) { run(t, executor) })
	}
}

func callback(t *testing.T, executor integrations.CallbackExecutor, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func object(t *testing.T, raw []byte) string {
	t.Helper()
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	normal, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(normal)
}

func TestALeadIsAPersonAndAnEvent(t *testing.T) {
	body := payload(`,"lead_submit_time":"2024-09-26T12:30:00Z","lead_source":"LEAD_FORM","is_test":false`, columns)
	each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
		reply := callback(t, executor, request(body))
		events := reply.GetBusinessEvents()
		if reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(events.GetOperations()) != 2 ||
			reply.GetAcknowledgement().GetStatusCode() != http.StatusOK || string(reply.GetAcknowledgement().GetBody()) != "{}" {
			t.Fatalf("reply = %v", reply)
		}
		const id = "lead:Cj0KCQjwit_8BRCoARIsAIx3Rj7g"
		identify, track := events.GetOperations()[0], events.GetOperations()[1]
		at := time.Date(2024, 9, 26, 12, 30, 0, 0, time.UTC)
		if events.GetDeliveryId() != id || identify.GetMessageId() != id || track.GetMessageId() != id || identify.GetUserId() != "" ||
			track.GetUserId() != "" || track.GetEmail() != "laura@example.com" || !track.GetOccurredAt().AsTime().Equal(at) ||
			track.GetTrack().GetAction() != "Lead Form Submitted" || track.GetTrack().GetConsentSubmission() != nil {
			t.Fatalf("events = %v", events)
		}
		if got, want := object(t, identify.GetIdentify().GetTraitsJson()),
			`{"email":"laura@example.com","firstName":"Laura","lastName":"Palmer","phone":"+16505550123"}`; got != want {
			t.Errorf("traits = %s", got)
		}
		want := `{"adId":"222","campaignId":"9007199254740993","formId":"123456789","leadId":"Cj0KCQjwit_8BRCoARIsAIx3Rj7g",` +
			`"leadSource":"LEAD_FORM","phoneVerified":true}`
		// The large id is compared as text, since a float would round it.
		if got := string(track.GetTrack().GetPropertiesJson()); got != want {
			t.Errorf("properties = %s", got)
		}
		if again := callback(t, executor, request(body)); again.GetBusinessEvents().GetDeliveryId() != id {
			t.Fatalf("retry = %v", again)
		}
	})
}

func TestALeadWithoutASubmitTimeHasNone(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
		for _, operation := range callback(t, executor, request(payload("", columns))).GetBusinessEvents().GetOperations() {
			if operation.GetOccurredAt() != nil {
				t.Fatalf("operation = %v", operation)
			}
		}
	})
}

func TestTheWorkEmailAndPhoneStandInForTheOthers(t *testing.T) {
	body := payload("", column("FIRST_NAME", "Laura")+","+column("WORK_EMAIL", "laura@example.com")+","+column("WORK_PHONE", "+16505550123"))
	each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
		identify := callback(t, executor, request(body)).GetBusinessEvents().GetOperations()[0]
		if got, want := object(t, identify.GetIdentify().GetTraitsJson()),
			`{"email":"laura@example.com","firstName":"Laura","phone":"+16505550123"}`; got != want {
			t.Fatalf("traits = %s", got)
		}
	})
}

func TestATestLeadAndALeadWithoutAnEmailAreIgnored(t *testing.T) {
	for name, tc := range map[string]struct{ body, delivery string }{
		"test":     {payload(`,"is_test":true`, columns), "test:Cj0KCQjwit_8BRCoARIsAIx3Rj7g"},
		"no email": {payload("", column("PHONE_NUMBER", "+16505550123")), "lead:Cj0KCQjwit_8BRCoARIsAIx3Rj7g"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
				events := callback(t, executor, request(tc.body)).GetBusinessEvents()
				if events.GetDeliveryId() != tc.delivery || len(events.GetOperations()) != 1 || events.GetOperations()[0].GetIgnore().GetReason() == "" {
					t.Fatalf("events = %v", events)
				}
			})
		})
	}
}

func TestACallbackIsRefused(t *testing.T) {
	body := payload("", columns)
	wrong := request(strings.Replace(body, key, "another-webhook-key", 1))
	absent := request(strings.Replace(body, `"google_key":"`+key+`"`, `"google_key":""`, 1))
	unconfigured := request(string(absent.GetBody()))
	unconfigured.Settings = nil
	get := request(body)
	get.Method = http.MethodGet
	for name, tc := range map[string]struct {
		request *v1.VerifyCallbackRequest
		outcome v1.CallbackOutcome
	}{
		"another key":        {wrong, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"no key sent":        {absent, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"no key sent or set": {unconfigured, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"not JSON":           {request("{"), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"no lead id":         {request(`{"google_key":"` + key + `"}`), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"a GET":              {get, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
				if reply := callback(t, executor, tc.request); reply.GetOutcome() != tc.outcome || reply.GetBusinessEvents() != nil {
					t.Fatalf("reply = %v", reply)
				}
			})
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(googleleads.New()); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, googleleads.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			req := request(payload("", columns))
			req.Account.SettingsVersion, req.Settings = version, example.Account
			if reply := callback(t, executor, req); reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED {
				t.Fatalf("reply = %v", reply)
			}
		})
}
