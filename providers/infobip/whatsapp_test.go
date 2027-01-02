package infobip_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const whatsAppCall = "POST https://example.api.infobip.com/whatsapp/1/message/template"

func whatsAppRequest() *v1.SendWhatsAppRequest {
	return &v1.SendWhatsAppRequest{
		Account: account(baseURL), Settings: map[string]string{"from": "+12025550102"}, To: "+12025550101",
		Template: &v1.WhatsAppTemplate{Name: "order_update", Language: "en_GB"},
	}
}

func sendWhatsApp(t *testing.T, executor integrations.Executor, request *v1.SendWhatsAppRequest) *v1.SendWhatsAppResponse {
	t.Helper()
	response, err := executor.SendWhatsApp(t.Context(), request)
	require.NoError(t, err)
	return response
}

func TestSendWhatsApp(t *testing.T) {
	full := whatsAppRequest()
	full.Template.BodyParameters = []*v1.WhatsAppParameter{{Text: "Ann"}}
	full.Template.Header = &v1.WhatsAppTemplate_HeaderText{HeaderText: &v1.WhatsAppParameter{Text: "A-1"}}
	full.Template.UrlButtons = []*v1.WhatsAppURLButton{{Index: 2, Suffix: "second"}, {Index: 1, Suffix: "first"}}
	media := func(kind v1.WhatsAppMediaKind, link string) *v1.SendWhatsAppRequest {
		req := whatsAppRequest()
		req.Template.Header = &v1.WhatsAppTemplate_HeaderMedia{HeaderMedia: &v1.WhatsAppMedia{Kind: kind, Link: link}}
		return req
	}
	named := whatsAppRequest()
	named.Template.BodyParameters = []*v1.WhatsAppParameter{{Name: "first_name", Text: "Ann"}}
	named.Template.Header = &v1.WhatsAppTemplate_HeaderText{HeaderText: &v1.WhatsAppParameter{Name: "shop", Text: "Acme"}}
	bare := object{"type": "POSITIONAL_PARAMETERS", "placeholders": list{}}
	for name, test := range map[string]struct {
		request *v1.SendWhatsAppRequest
		data    object
	}{
		"no parameters": {whatsAppRequest(), object{"body": bare}},
		"text header and buttons": {full, object{
			"body":    object{"type": "POSITIONAL_PARAMETERS", "placeholders": list{"Ann"}},
			"header":  object{"type": "TEXT", "placeholder": "A-1"},
			"buttons": list{object{"type": "URL", "parameter": "first"}, object{"type": "URL", "parameter": "second"}},
		}},
		"named parameters": {named, object{
			"body":   object{"type": "NAMED_PARAMETERS", "namedParameters": list{object{"parameterName": "first_name", "text": "Ann"}}},
			"header": object{"type": "TEXT_NAMED_PARAMETERS", "parameterName": "shop", "text": "Acme"},
		}},
		"image": {media(v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_IMAGE, "https://example.com/a.png"), object{
			"body": bare, "header": object{"type": "IMAGE", "mediaUrl": "https://example.com/a.png"},
		}},
		"video": {media(v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_VIDEO, "https://example.com/a.mp4"), object{
			"body": bare, "header": object{"type": "VIDEO", "mediaUrl": "https://example.com/a.mp4"},
		}},
		"document": {media(v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_DOCUMENT, "https://example.com/files/a.pdf?v=1"), object{
			"body": bare, "header": object{"type": "DOCUMENT", "mediaUrl": "https://example.com/files/a.pdf?v=1", "filename": "a.pdf"},
		}},
		"unnamed document": {media(v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_DOCUMENT, "https://example.com/"), object{
			"body": bare, "header": object{"type": "DOCUMENT", "mediaUrl": "https://example.com/", "filename": "document.pdf"},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, accepted(), func(t *testing.T, executor integrations.Executor, s *service) {
				want := &v1.SendWhatsAppResponse{Result: &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}, MessageId: message}
				assert.Empty(t, cmp.Diff(want, sendWhatsApp(t, executor, test.request), protocmp.Transform()))
				assert.Equal(t, []string{whatsAppCall}, s.calls)
				require.Len(t, s.bodies, 1)
				jsontest.Same(t, []byte(s.bodies[0]), jsontest.Of(object{"messages": list{object{
					"from": "12025550102", "to": "12025550101",
					"content": object{"templateName": "order_update", "language": "en_GB", "templateData": test.data},
				}}}))
			})
		})
	}
}

func TestSendWhatsAppRefusalsAndUnknownAcceptance(t *testing.T) {
	const refused, unconfirmed = v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED
	for name, test := range map[string]struct {
		status     int
		body       string
		outcome    v1.SendOutcome
		kind       v1.FailureKind
		diagnostic v1.Diagnostic
		code       int32
	}{
		"no credit": {200, rejected(12, "REJECTED_NOT_ENOUGH_CREDITS"), refused,
			v1.FailureKind_FAILURE_KIND_QUOTA, v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, 12},
		"destination": {200, rejected(52, "REJECTED_DESTINATION"), refused,
			v1.FailureKind_FAILURE_KIND_DESTINATION, v1.Diagnostic_DIAGNOSTIC_RECIPIENT_UNREACHABLE, 52},
		"flooding filter": {200, rejected(20, "REJECTED_FLOODING_FILTER"), refused,
			v1.FailureKind_FAILURE_KIND_DESTINATION, v1.Diagnostic_DIAGNOSTIC_RECIPIENT_LIMITED, 20},
		"unknown status": {200, rejected(999, "REJECTED_SOMETHING_NEW"), refused,
			v1.FailureKind_FAILURE_KIND_UNSPECIFIED, v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, 999},
		"invalid request": {400, `{"requestError":{"serviceException":{"messageId":"BAD_REQUEST","text":"Bad request"}}}`, refused,
			v1.FailureKind_FAILURE_KIND_VALIDATION, v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, 0},
		"refused key": {401, `{}`, refused, v1.FailureKind_FAILURE_KIND_AUTHENTICATION, v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, 0},
		"server failure": {500, `{}`, unconfirmed,
			v1.FailureKind_FAILURE_KIND_AMBIGUOUS, v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS, 0},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, reply{test.status, test.body}, func(t *testing.T, executor integrations.Executor, s *service) {
				want := &v1.SendWhatsAppResponse{Result: &v1.SendResult{
					Outcome: test.outcome, Diagnostic: test.diagnostic, FailureKind: test.kind, ErrorCode: test.code,
				}}
				assert.Empty(t, cmp.Diff(want, sendWhatsApp(t, executor, whatsAppRequest()), protocmp.Transform()))
				assert.Equal(t, []string{whatsAppCall}, s.calls)
			})
		})
	}
}

func TestSendWhatsAppIsRefusedBeforeAnyCall(t *testing.T) {
	const settings = v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS
	for name, test := range map[string]struct {
		change     func(*v1.SendWhatsAppRequest)
		diagnostic v1.Diagnostic
	}{
		"base URL":            {func(r *v1.SendWhatsAppRequest) { r.Account = account("example.com") }, settings},
		"no key":              {func(r *v1.SendWhatsAppRequest) { r.Account.GetCredentials().GetValues()["apiKey"] = "" }, settings},
		"no sender":           {func(r *v1.SendWhatsAppRequest) { r.Settings = nil }, settings},
		"alphanumeric sender": {func(r *v1.SendWhatsAppRequest) { r.Settings["from"] = "Example" }, settings},
		// Infobip's URL button takes a value and no name for it.
		"named button parameter": {func(r *v1.SendWhatsAppRequest) {
			r.Template.UrlButtons = []*v1.WhatsAppURLButton{{Suffix: "ann", ParameterName: "code"}}
		}, v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE},
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				request := whatsAppRequest()
				test.change(request)
				want := &v1.SendWhatsAppResponse{Result: &v1.SendResult{
					Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: test.diagnostic, FailureKind: v1.FailureKind_FAILURE_KIND_VALIDATION,
				}}
				assert.Empty(t, cmp.Diff(want, sendWhatsApp(t, executor, request), protocmp.Transform()))
			})
		})
	}
}

const (
	scopedID = "US.1349120865530274191"
	person   = "385919998888"
	business = "41793026731"
)

// The payloads follow the webhooks of https://api.infobip.com/platform/1/openapi/whatsapp.
func whatsAppReport(group, name, errorName string, errorID int) object {
	return object{
		"messageId": message, "to": business, "status": object{"groupName": group, "name": name},
		"error": object{"id": errorID, "name": errorName}, "contact": object{"phoneNumber": business, "userId": scopedID},
	}
}

// marketing is the notice that a person stopped or resumed marketing messages.
func marketing(from, status, at string) string {
	return jsontest.Of(object{
		"from": business, "createdAt": at,
		"content": object{
			"sender": business, "from": from, "notificationMessagesStatus": status,
			"description": "User requested to stop marketing messages",
		},
	})
}

const marketingTime = "2024-01-01T01:00:00.000+0000"

func whatsAppCallback(body string) *v1.VerifyCallbackRequest {
	req := signed(body)
	req.Use = v1.Capability_CAPABILITY_WHATSAPP_SEND
	return req
}

// told is the answer to an authentic callback of a WhatsApp subscription that tells these events.
func told(events *v1.WhatsAppEvents) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{
		Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, Result: &v1.VerifyCallbackResponse_Whatsapp{Whatsapp: events},
	}
}

func updated(update *v1.WhatsAppUpdate) *v1.VerifyCallbackResponse {
	return told(&v1.WhatsAppEvents{Updates: []*v1.WhatsAppUpdate{update}})
}

func TestWhatsAppDeliveryReports(t *testing.T) {
	failures := []struct {
		errorName string
		kind      v1.FailureKind
	}{
		{"EC_MARKETING_OPT_OUT", v1.FailureKind_FAILURE_KIND_OPTED_OUT},
		{"EC_FREQUENCY_CAPPING", v1.FailureKind_FAILURE_KIND_THROTTLED},
		{"EC_TEMPLATE_NOT_AVAILABLE", v1.FailureKind_FAILURE_KIND_CONTENT},
		{"EC_TEMPLATE_BLOCKED_BY_USER", v1.FailureKind_FAILURE_KIND_DESTINATION},
		{"EC_UNAUTHORIZED_ACCESS", v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
		{"EC_SENDER_NOT_REGISTERED", v1.FailureKind_FAILURE_KIND_PERMISSION},
		{"EC_PROVIDER_BILLING_ERROR", v1.FailureKind_FAILURE_KIND_UNSPECIFIED},
	}
	entries := []object{whatsAppReport("DELIVERED", "DELIVERED_TO_HANDSET", "NO_ERROR", 0)}
	notices := []*v1.DeliveryNotice{{
		EventId: message + "/DELIVERED_TO_HANDSET", MessageId: message, Destination: "+41793026731",
		Status: v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED,
	}}
	for _, failure := range failures {
		entries = append(entries, whatsAppReport("REJECTED", "REJECTED", failure.errorName, 7000))
		notices = append(notices, &v1.DeliveryNotice{
			EventId: message + "/REJECTED", MessageId: message, Destination: "+41793026731",
			Status: v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, FailureKind: failure.kind, Code: "7000",
		})
	}
	entries = append(entries, whatsAppReport("PENDING", "PENDING_ENROUTE", "NO_ERROR", 0))
	silently(t, func(t *testing.T, executor integrations.Executor) {
		got := verify(t, executor, whatsAppCallback(results(entries...)))
		assert.Empty(t, cmp.Diff(told(&v1.WhatsAppEvents{Notices: notices}), got, protocmp.Transform()))
	})
}

// A delivery report names no Channel, so the use of the address decides.
func TestAReportToAnotherUseIsOfAnSMS(t *testing.T) {
	body := results(whatsAppReport("DELIVERED", "DELIVERED_TO_HANDSET", "NO_ERROR", 0))
	want := verified(&v1.SMSEvents{Notices: []*v1.DeliveryNotice{{
		EventId: message + "/DELIVERED_TO_HANDSET", MessageId: message, Destination: "+41793026731",
		Status: v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED,
	}}})
	for _, use := range []v1.Capability{v1.Capability_CAPABILITY_UNSPECIFIED, v1.Capability_CAPABILITY_SMS_SEND} {
		t.Run(use.String(), func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				request := signed(body)
				request.Use = use
				assert.Empty(t, cmp.Diff(want, verify(t, executor, request), protocmp.Transform()))
			})
		})
	}
}

// text is an inbound message in a callback of its own.
const text = `{"results":[{"from":"385919998888","to":"41793026731","integrationType":"WHATSAPP",
	"receivedAt":"2025-01-01T10:10:00.000+0000","messageId":"wamid.HBgL=","message":{"text":"STOP","type":"TEXT"},
	"contact":{"name":"Frank","phoneNumber":"385919998888","userId":"HR.123123123"}}],"messageCount":1,"pendingMessageCount":0}`

func TestWhatsAppEvents(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want *v1.VerifyCallbackResponse
	}{
		"seen": {results(object{
			"messageId": message, "from": person, "to": business, "sentAt": "2018-12-12T11:21:57.793+0000",
			"seenAt": "2018-12-12T11:21:58.251+0000", "contact": object{"userId": scopedID},
		}), told(&v1.WhatsAppEvents{Notices: []*v1.DeliveryNotice{{
			EventId: message + "/SEEN", MessageId: message, Destination: "+385919998888", Status: v1.DeliveryStatus_DELIVERY_STATUS_READ,
		}}})},
		"inbound text": {text, updated(&v1.WhatsAppUpdate{
			EventId: "wamid.HBgL=", Phone: "+385919998888", UserId: "HR.123123123",
			OccurredAt: timestamppb.New(time.Date(2025, 1, 1, 10, 10, 0, 0, time.UTC)), Kind: &v1.WhatsAppUpdate_Text{Text: "STOP"},
		})},
		// A person with a username can be known by the business-scoped id alone.
		"quick reply": {results(object{
			"from": scopedID, "to": business, "messageId": "wamid.button=", "contact": object{"userId": scopedID},
			"message": object{"type": "BUTTON", "text": "Yes", "payload": "yes-payload", "context": object{"id": message, "from": business}},
		}), updated(&v1.WhatsAppUpdate{
			EventId: "wamid.button=", UserId: scopedID,
			Kind: &v1.WhatsAppUpdate_Button{Button: &v1.WhatsAppButtonReply{Payload: "yes-payload", Text: "Yes", MessageId: message}},
		})},
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				assert.Empty(t, cmp.Diff(test.want, verify(t, executor, whatsAppCallback(test.body)), protocmp.Transform()))
			})
		})
	}
}

func TestWhatsAppMarketingPreference(t *testing.T) {
	const stop, resume = v1.WhatsAppMarketingPreference_WHATS_APP_MARKETING_PREFERENCE_STOP, v1.WhatsAppMarketingPreference_WHATS_APP_MARKETING_PREFERENCE_RESUME
	at := time.Date(2024, 1, 1, 1, 0, 0, 0, time.UTC)
	silently(t, func(t *testing.T, executor integrations.Executor) {
		seen := map[string]string{}
		for _, test := range []struct {
			name, body string
			want       *v1.WhatsAppUpdate
		}{
			{"a stop", marketing(person, "stop", marketingTime), &v1.WhatsAppUpdate{
				Phone: "+385919998888", OccurredAt: timestamppb.New(at), Kind: &v1.WhatsAppUpdate_Marketing{Marketing: stop},
			}},
			{"a resume", marketing(person, "resume", marketingTime), &v1.WhatsAppUpdate{
				Phone: "+385919998888", OccurredAt: timestamppb.New(at), Kind: &v1.WhatsAppUpdate_Marketing{Marketing: resume},
			}},
			{"a resume of another person", marketing(scopedID, "resume", marketingTime), &v1.WhatsAppUpdate{
				UserId: scopedID, OccurredAt: timestamppb.New(at), Kind: &v1.WhatsAppUpdate_Marketing{Marketing: resume},
			}},
			{"a later stop", marketing(person, "stop", "2024-01-02T01:00:00.000+0000"), &v1.WhatsAppUpdate{
				Phone: "+385919998888", OccurredAt: timestamppb.New(at.AddDate(0, 0, 1)), Kind: &v1.WhatsAppUpdate_Marketing{Marketing: stop},
			}},
		} {
			t.Run(test.name, func(t *testing.T) {
				first := verify(t, executor, whatsAppCallback(test.body))
				assert.Empty(t, cmp.Diff(updated(test.want), first, protocmp.Transform(), protocmp.IgnoreFields(&v1.WhatsAppUpdate{}, "event_id")))
				// The notice has no id of its own, and a retry of it is the same event.
				again := verify(t, executor, whatsAppCallback(test.body))
				assert.Empty(t, cmp.Diff(first, again, protocmp.Transform()))
				require.Len(t, first.GetWhatsapp().GetUpdates(), 1)
				id := first.GetWhatsapp().GetUpdates()[0].GetEventId()
				assert.NotEmpty(t, id)
				assert.NotContains(t, seen, id, "taken for %s", seen[id])
				seen[id] = test.name
			})
		}
	})
}

func TestWhatsAppEventsThatTellNothing(t *testing.T) {
	for name, body := range map[string]string{
		"an empty document":    `{}`,
		"no entry":             `{"results":[]}`,
		"an empty entry":       `{"results":[{}]}`,
		"another preference":   marketing(person, "something", marketingTime),
		"another message":      `{"results":[{"from":"385919998888","messageId":"1","message":{"type":"IMAGE"}}]}`,
		"a message of nobody":  `{"results":[{"from":"Example","messageId":"1","message":{"type":"TEXT","text":"Hello"}}]}`,
		"a message without id": `{"results":[{"from":"385919998888","message":{"type":"TEXT","text":"Hello"}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
				assert.Empty(t, cmp.Diff(want, verify(t, executor, whatsAppCallback(body)), protocmp.Transform()))
			})
		})
	}
}

func TestRefusedWhatsAppCallbacks(t *testing.T) {
	forged := callback(text, "00")
	forged.Use = v1.Capability_CAPABILITY_WHATSAPP_SEND
	wrong := whatsAppCallback(text)
	wrong.Headers = signed("other").GetHeaders()
	read := whatsAppCallback(text)
	read.Method = http.MethodGet
	for name, test := range map[string]struct {
		request *v1.VerifyCallbackRequest
		want    *v1.VerifyCallbackResponse
	}{
		"cut off":                     {whatsAppCallback(`{"results":`), malformed()},
		"a stop of nobody":            {whatsAppCallback(marketing("Example", "stop", marketingTime)), malformed()},
		"not a POST":                  {read, malformed()},
		"forged":                      {forged, unauthentic()},
		"a signature of another body": {wrong, unauthentic()},
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				assert.Empty(t, cmp.Diff(test.want, verify(t, executor, test.request), protocmp.Transform()))
			})
		})
	}
}
