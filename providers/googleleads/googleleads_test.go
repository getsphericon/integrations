package googleleads_test

import (
	"context"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/googleleads"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	key    = "example-webhook-key"
	leadID = "Cj0KCQjwit_8BRCoARIsAIx3Rj7g"
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// payload follows the samples of Google's webhook documentation, with the fields of more over the usual ones.
func payload(more object, columns list) string {
	usual := object{
		"lead_id": leadID, "api_version": "1.0", "form_id": 123456789, "campaign_id": 9007199254740993,
		"adgroup_id": 0, "creative_id": 222, "gcl_id": "private-value", "google_key": key, "user_column_data": columns,
	}
	maps.Copy(usual, more)
	return jsontest.Of(usual)
}

func column(id, value string) object {
	return object{"column_id": id, "column_name": "private-value", "string_value": value}
}

var columns = list{
	column("FULL_NAME", "Laura Palmer"), column("EMAIL", "laura@example.com"), column("PHONE_NUMBER", "+1 650-555-0123"),
	column("PHONE_NUMBER_VERIFIED", "true"), column("COMPANY_NAME", "private-value"), column("VEHICLE_MODEL", "private-value"),
	column("what_do_you_need?", "private-value"),
}

func request(body string) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: googleleads.ID, SettingsVersion: googleleads.SettingsVersion}, Method: http.MethodPost,
		Url: "https://app.example.com/hooks/example", Body: []byte(body), Settings: map[string]string{"webhookKey": key},
	}
}

// each runs a test against the adapter embedded and over gRPC.
func each(t *testing.T, run func(t *testing.T, executor integrations.CallbackExecutor)) {
	t.Helper()
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(googleleads.New()))
	t.Run("embedded", func(t *testing.T) { run(t, registry) })
	t.Run("grpc", func(t *testing.T) { run(t, integrationstest.Remote(t, registry)) })
}

func callback(t *testing.T, executor integrations.CallbackExecutor, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), req)
	require.NoError(t, err)
	return reply
}

// operations are the person and the event of a delivery that is a lead.
func operations(t *testing.T, executor integrations.CallbackExecutor, body string) (identify, track *v1.EventSourceResult) {
	t.Helper()
	all := callback(t, executor, request(body)).GetBusinessEvents().GetOperations()
	require.Len(t, all, 2)
	return all[0], all[1]
}

// accepted is the reply Google takes for an accepted lead.
func accepted(events *v1.BusinessEvents) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{
		Outcome:         v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result:          &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: events},
		Acknowledgement: &v1.CallbackChallenge{StatusCode: http.StatusOK, Body: []byte("{}"), ContentType: "application/json"},
	}
}

func TestALeadIsAPersonAndAnEvent(t *testing.T) {
	body := payload(object{"lead_submit_time": "2024-09-26T12:30:00Z", "lead_source": "LEAD_FORM", "is_test": false}, columns)
	const id, email = "lead:" + leadID, "laura@example.com"
	at := timestamppb.New(time.Date(2024, 9, 26, 12, 30, 0, 0, time.UTC))
	// Neither operation names a user, and the event holds no consent.
	want := accepted(&v1.BusinessEvents{DeliveryId: id, Operations: []*v1.EventSourceResult{
		{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: id, OccurredAt: at, Email: email,
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{}},
		},
		{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: id, OccurredAt: at, Email: email,
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: "Lead Form Submitted"}},
		},
	}})
	each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
		reply := callback(t, executor, request(body))
		assert.Empty(t, cmp.Diff(want, reply, protocmp.Transform(),
			protocmp.IgnoreFields(&v1.EventSourceIdentify{}, "traits_json"), protocmp.IgnoreFields(&v1.EventSourceTrack{}, "properties_json")))
		items := reply.GetBusinessEvents().GetOperations()
		require.Len(t, items, 2)
		jsontest.Same(t, items[0].GetIdentify().GetTraitsJson(),
			`{"email":"laura@example.com","firstName":"Laura","lastName":"Palmer","phone":"+16505550123"}`)
		jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), jsontest.Of(object{
			"adId": "222", "campaignId": "9007199254740993", "formId": "123456789", "leadId": leadID, "leadSource": "LEAD_FORM", "phoneVerified": true,
		}))
		assert.Equal(t, id, callback(t, executor, request(body)).GetBusinessEvents().GetDeliveryId(), "a retry is the same delivery")
	})
}

func TestWhatAnEventSaysOfItsLead(t *testing.T) {
	for name, test := range map[string]struct {
		more    object
		columns list
		want    object
	}{
		"every id": {
			object{"adgroup_id": 111, "asset_group_id": 333, "lead_source": "CONVERSATIONAL_AGENT"}, columns,
			object{
				"adGroupId": "111", "adId": "222", "assetGroupId": "333", "campaignId": "9007199254740993", "formId": "123456789", "leadId": leadID,
				"leadSource": "CONVERSATIONAL_AGENT", "phoneVerified": true,
			},
		},
		"an unknown source and an unknown verification": {
			object{"lead_source": "private-value"}, list{column("EMAIL", "laura@example.com"), column("PHONE_NUMBER_VERIFIED", "private-value")},
			object{"adId": "222", "campaignId": "9007199254740993", "formId": "123456789", "leadId": leadID},
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
				_, track := operations(t, executor, payload(test.more, test.columns))
				jsontest.Same(t, track.GetTrack().GetPropertiesJson(), jsontest.Of(test.want))
			})
		})
	}
}

func TestALeadWithoutASubmitTimeHasNone(t *testing.T) {
	for name, more := range map[string]object{"missing": nil, "unreadable": {"lead_submit_time": "yesterday"}} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
				identify, track := operations(t, executor, payload(more, columns))
				assert.Nil(t, identify.GetOccurredAt())
				assert.Nil(t, track.GetOccurredAt())
			})
		})
	}
}

func TestWhichColumnsNameThePerson(t *testing.T) {
	for name, test := range map[string]struct {
		columns list
		want    object
	}{
		"the work email and phone in place of the others": {
			list{column("FIRST_NAME", "Laura"), column("WORK_EMAIL", "laura@example.com"), column("WORK_PHONE", "+16505550123")},
			object{"email": "laura@example.com", "firstName": "Laura", "phone": "+16505550123"},
		},
		"the work email and phone beside the others": {
			list{
				column("EMAIL", "laura@example.com"), column("WORK_EMAIL", "laura@work.example.com"),
				column("PHONE_NUMBER", "+16505550123"), column("WORK_PHONE", "+16505550124"),
			},
			object{"email": "laura@example.com", "phone": "+16505550123"},
		},
		"a full name of two words": {
			list{column("FULL_NAME", "Laura  Palmer"), column("EMAIL", "laura@example.com")},
			object{"email": "laura@example.com", "firstName": "Laura", "lastName": "Palmer"},
		},
		"the full name beside its parts": {
			list{column("FULL_NAME", "L. Palmer"), column("LAST_NAME", "Palmer"), column("EMAIL", " laura@example.com ")},
			object{"email": "laura@example.com", "lastName": "Palmer"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
				identify, _ := operations(t, executor, payload(nil, test.columns))
				jsontest.Same(t, identify.GetIdentify().GetTraitsJson(), jsontest.Of(test.want))
				assert.Equal(t, test.want["email"], identify.GetEmail())
			})
		})
	}
}

func TestATestLeadAndALeadWithoutAnEmailAreIgnored(t *testing.T) {
	const noEmail = "the lead has no email address"
	for name, test := range map[string]struct{ body, delivery, reason string }{
		"test":     {payload(object{"is_test": true}, columns), "test:" + leadID, "a test lead"},
		"no email": {payload(nil, list{column("PHONE_NUMBER", "+16505550123")}), "lead:" + leadID, noEmail},
		"no address in the email": {
			payload(nil, list{column("EMAIL", "laura"), column("PHONE_NUMBER", "+16505550123")}), "lead:" + leadID, noEmail,
		},
		"an email too long for one": {
			payload(nil, list{column("EMAIL", strings.Repeat("l", 254)+"@example.com")}), "lead:" + leadID, noEmail,
		},
	} {
		t.Run(name, func(t *testing.T) {
			want := accepted(&v1.BusinessEvents{DeliveryId: test.delivery, Operations: []*v1.EventSourceResult{
				{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: test.reason}}},
			}})
			each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
				assert.Empty(t, cmp.Diff(want, callback(t, executor, request(test.body)), protocmp.Transform()))
			})
		})
	}
}

func TestACallbackIsRefused(t *testing.T) {
	get := request(payload(nil, columns))
	get.Method = http.MethodGet
	for name, test := range map[string]struct {
		request *v1.VerifyCallbackRequest
		outcome v1.CallbackOutcome
	}{
		"another key":        {request(payload(object{"google_key": "another-webhook-key"}, columns)), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"no key sent":        {request(payload(object{"google_key": ""}, columns)), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"not JSON":           {request("{"), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"no lead id":         {request(payload(object{"lead_id": ""}, columns)), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"a lead id too long": {request(payload(object{"lead_id": strings.Repeat("l", 513)}, columns)), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"a GET":              {get, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
				reply := callback(t, executor, test.request)
				assert.Equal(t, test.outcome, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"webhookKey": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.CallbackExecutor) {
				// Anyone can send an empty key.
				req := request(payload(object{"google_key": ""}, columns))
				req.Settings = settings
				reply := callback(t, executor, req)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(googleleads.New()))
	integrationstest.SettingsVersions(t, registry, googleleads.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			req := request(payload(nil, columns))
			req.Account.SettingsVersion, req.Settings = version, example.Account
			reply := callback(t, executor, req)
			assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, reply.GetOutcome())
			assert.Len(t, reply.GetBusinessEvents().GetOperations(), 2)
		})
}

func TestACancelledContextIsAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := googleleads.New().Callbacks.VerifyCallback(ctx, &v1.VerifyCallbackRequest{})
	assert.ErrorIs(t, err, context.Canceled)
}
