package tilda_test

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/tilda"
)

// The body follows the variables of Tilda's webhook documentation.
//
//go:embed testdata/submission.txt
var submission string

const key = "example-webhook-key"

func request(body string) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: tilda.ID, SettingsVersion: tilda.SettingsVersion}, Method: http.MethodPost,
		Url: "https://app.example.com/hooks/example", Body: []byte(body), Settings: map[string]string{"webhookKey": key},
		Headers: []*v1.CallbackHeader{{Name: "Content-Type", Values: [][]byte{[]byte("application/x-www-form-urlencoded")}}},
	}
}

func each(t *testing.T, run func(t *testing.T, executor integrations.CallbackExecutor)) {
	t.Helper()
	registry := executor.NewRegistry()
	if err := registry.Register(tilda.New()); err != nil {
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

func TestASubmissionIsAPersonAndAnEvent(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
		reply := callback(t, executor, request(submission))
		events := reply.GetBusinessEvents()
		if reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(events.GetOperations()) != 2 ||
			reply.GetAcknowledgement().GetStatusCode() != http.StatusOK || string(reply.GetAcknowledgement().GetBody()) != "ok" {
			t.Fatalf("reply = %v", reply)
		}
		const id = "submission:form48844953:467251:8442970"
		identify, track := events.GetOperations()[0], events.GetOperations()[1]
		if events.GetDeliveryId() != id || identify.GetMessageId() != id || track.GetMessageId() != id ||
			track.GetEmail() != "laura@example.com" || track.GetOccurredAt() != nil ||
			track.GetTrack().GetAction() != "Form Submitted" || track.GetTrack().GetConsentSubmission() != nil {
			t.Fatalf("events = %v", events)
		}
		if got, want := object(t, identify.GetIdentify().GetTraitsJson()),
			`{"email":"laura@example.com","firstName":"Laura","lastName":"Palmer","phone":"+16505550123"}`; got != want {
			t.Errorf("traits = %s", got)
		}
		if got, want := object(t, track.GetTrack().GetPropertiesJson()),
			`{"formId":"form48844953","responseId":"467251:8442970"}`; got != want {
			t.Errorf("properties = %s", got)
		}
	})
}

func TestAPhoneTypedWithoutItsPlus(t *testing.T) {
	body := strings.Replace(submission, "%2B1+%28650%29+555-0123", "8+%28900%29+000-00-00", 1)
	each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
		operations := callback(t, executor, request(body)).GetBusinessEvents().GetOperations()
		if len(operations) != 2 {
			t.Fatalf("operations = %v", operations)
		}
		if got, want := object(t, operations[0].GetIdentify().GetTraitsJson()),
			`{"email":"laura@example.com","firstName":"Laura","lastName":"Palmer","phone":"+79000000000"}`; got != want {
			t.Errorf("traits = %s", got)
		}
	})
}

func TestTheSetupRequestIsTakenAndDoesNothing(t *testing.T) {
	for _, body := range []string{"test=test", "test=test&webhookKey=" + key} {
		each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
			reply := callback(t, executor, request(body))
			// A caller takes an answer without events only as a challenge.
			challenge := reply.GetChallenge()
			if reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || challenge.GetStatusCode() != http.StatusOK ||
				challenge.GetContentType() != "text/plain" || string(challenge.GetBody()) != "ok" {
				t.Fatalf("reply = %v", reply)
			}
		})
	}
}

func TestASubmissionWithoutOneAddressIsIgnored(t *testing.T) {
	for name, body := range map[string]string{
		"none":    strings.Replace(submission, "Email=", "Contact=", 1),
		"several": submission + "&email=other%40example.com",
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
				events := callback(t, executor, request(body)).GetBusinessEvents()
				if len(events.GetOperations()) != 1 || events.GetOperations()[0].GetIgnore().GetReason() == "" {
					t.Fatalf("events = %v", events)
				}
			})
		})
	}
}

func TestACallbackIsRefused(t *testing.T) {
	const unauthentic, malformed = v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	unconfigured := request(strings.Replace(submission, "&webhookKey="+key, "", 1))
	unconfigured.Settings = nil
	get := request(submission)
	get.Method = http.MethodGet
	structured := request(`{"tranid":"1:2"}`)
	structured.Headers[0].Values = [][]byte{[]byte("application/json")}
	for name, tc := range map[string]struct {
		request *v1.VerifyCallbackRequest
		outcome v1.CallbackOutcome
	}{
		"another key":          {request(strings.Replace(submission, key, "another-webhook-key", 1)), unauthentic},
		"no key sent":          {request(strings.Replace(submission, "&webhookKey="+key, "", 1)), unauthentic},
		"no key sent or set":   {unconfigured, unauthentic},
		"a test with a lead":   {request("test=test&tranid=1%3A2"), unauthentic},
		"a test, wrong key":    {request("test=test&webhookKey=another-webhook-key"), unauthentic},
		"no lead number":       {request("Email=laura%40example.com&formid=form1&webhookKey=" + key), malformed},
		"a broken body":        {request("%zz"), malformed},
		"an empty body":        {request(""), malformed},
		"another content type": {structured, malformed},
		"a GET":                {get, malformed},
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
	if err := registry.Register(tilda.New()); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, tilda.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			req := request(submission)
			req.Account.SettingsVersion, req.Settings = version, example.Account
			if reply := callback(t, executor, req); reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED {
				t.Fatalf("reply = %v", reply)
			}
		})
}
