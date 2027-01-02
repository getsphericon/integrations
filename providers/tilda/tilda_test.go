package tilda_test

import (
	_ "embed"
	"net/http"
	"net/url"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/tilda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The body follows the variables of Tilda's webhook documentation.
//
//go:embed testdata/submission.txt
var submission string

const key = "example-webhook-key"

// edited is the recorded submission after a change of a field that it has.
func edited(t *testing.T, field string, change func(form url.Values)) string {
	t.Helper()
	form, err := url.ParseQuery(submission)
	require.NoError(t, err)
	require.Contains(t, form, field)
	change(form)
	return form.Encode()
}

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
	require.NoError(t, registry.Register(tilda.New()))
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "grpc": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) { run(t, executor) })
	}
}

func callback(t *testing.T, executor integrations.CallbackExecutor, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), req)
	require.NoError(t, err)
	return reply
}

func TestASubmissionIsAPersonAndAnEvent(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
		reply := callback(t, executor, request(submission))
		events := reply.GetBusinessEvents()
		require.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, reply.GetOutcome())
		require.Len(t, events.GetOperations(), 2)
		assert.Equal(t, uint32(http.StatusOK), reply.GetAcknowledgement().GetStatusCode())
		assert.Equal(t, "ok", string(reply.GetAcknowledgement().GetBody()))
		const id = "submission:form48844953:467251:8442970"
		identify, track := events.GetOperations()[0], events.GetOperations()[1]
		assert.Equal(t, id, events.GetDeliveryId())
		assert.Equal(t, id, identify.GetMessageId())
		assert.Equal(t, id, track.GetMessageId())
		assert.Equal(t, "laura@example.com", track.GetEmail())
		assert.Nil(t, track.GetOccurredAt())
		assert.Equal(t, "Form Submitted", track.GetTrack().GetAction())
		assert.Nil(t, track.GetTrack().GetConsentSubmission())
		jsontest.Same(t, identify.GetIdentify().GetTraitsJson(),
			`{"email":"laura@example.com","firstName":"Laura","lastName":"Palmer","phone":"+16505550123"}`)
		jsontest.Same(t, track.GetTrack().GetPropertiesJson(), `{"formId":"form48844953","responseId":"467251:8442970"}`)
	})
}

func TestAPhoneTypedWithoutItsPlus(t *testing.T) {
	body := edited(t, "Phone", func(form url.Values) { form.Set("Phone", "8 (900) 000-00-00") })
	each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
		operations := callback(t, executor, request(body)).GetBusinessEvents().GetOperations()
		require.Len(t, operations, 2)
		jsontest.Same(t, operations[0].GetIdentify().GetTraitsJson(),
			`{"email":"laura@example.com","firstName":"Laura","lastName":"Palmer","phone":"+79000000000"}`)
	})
}

func TestTheSetupRequestIsTakenAndDoesNothing(t *testing.T) {
	for name, body := range map[string]string{
		"without the key": "test=test",
		"with the key":    url.Values{"test": {"test"}, "webhookKey": {key}}.Encode(),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
				reply := callback(t, executor, request(body))
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, reply.GetOutcome())
				// A caller takes an answer without events only as a challenge.
				challenge := reply.GetChallenge()
				assert.Equal(t, uint32(http.StatusOK), challenge.GetStatusCode())
				assert.Equal(t, "text/plain", challenge.GetContentType())
				assert.Equal(t, "ok", string(challenge.GetBody()))
			})
		})
	}
}

func TestASubmissionWithoutOneAddressIsIgnored(t *testing.T) {
	for name, body := range map[string]string{
		"none": edited(t, "Email", func(form url.Values) {
			form["Contact"] = form["Email"]
			form.Del("Email")
		}),
		"several": edited(t, "Email", func(form url.Values) { form.Set("email", "other@example.com") }),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
				events := callback(t, executor, request(body)).GetBusinessEvents()
				require.Len(t, events.GetOperations(), 1)
				assert.NotEmpty(t, events.GetOperations()[0].GetIgnore().GetReason())
			})
		})
	}
}

func TestACallbackIsRefused(t *testing.T) {
	const unauthentic, malformed = v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	keyless := edited(t, "webhookKey", func(form url.Values) { form.Del("webhookKey") })
	otherKey := edited(t, "webhookKey", func(form url.Values) { form.Set("webhookKey", "another-webhook-key") })
	unnumbered := url.Values{"Email": {"laura@example.com"}, "formid": {"form1"}, "webhookKey": {key}}.Encode()
	unconfigured := request(keyless)
	unconfigured.Settings = nil
	emptied := request(keyless)
	emptied.Settings = map[string]string{"webhookKey": ""}
	get := request(submission)
	get.Method = http.MethodGet
	structured := request(`{"tranid":"1:2"}`)
	structured.Headers[0].Values = [][]byte{[]byte("application/json")}
	for name, tc := range map[string]struct {
		request *v1.VerifyCallbackRequest
		outcome v1.CallbackOutcome
	}{
		"another key":                  {request(otherKey), unauthentic},
		"no key sent":                  {request(keyless), unauthentic},
		"no key sent or set":           {unconfigured, unauthentic},
		"no key sent, one saved empty": {emptied, unauthentic},
		"a test with a lead":           {request("test=test&tranid=1%3A2"), unauthentic},
		"a test, wrong key":            {request("test=test&webhookKey=another-webhook-key"), unauthentic},
		"no lead number":               {request(unnumbered), malformed},
		"a broken body":                {request("%zz"), malformed},
		"an empty body":                {request(""), malformed},
		"another content type":         {structured, malformed},
		"a GET":                        {get, malformed},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
				reply := callback(t, executor, tc.request)
				assert.Equal(t, tc.outcome, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(tilda.New()))
	integrationstest.SettingsVersions(t, registry, tilda.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			req := request(submission)
			req.Account.SettingsVersion, req.Settings = version, example.Account
			assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, callback(t, executor, req).GetOutcome())
		})
}
