package twilio_test

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/twilio"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
)

const (
	accountSID = "AC01234567012345670123456701234567"
	keySID     = "SK01234567012345670123456701234567"
	serviceSID = "MG01234567012345670123456701234567"
	messageSID = "SM01234567012345670123456701234567"
	numberSID  = "PN01234567012345670123456701234567"

	authToken = "fixture-token"
	keySecret = "fixture-key-secret"

	hook = "https://example.com/hooks/fixture"
)

// The calls of the adapter, as api keeps them.
const (
	sendMessage  = "POST api.twilio.com/2010-04-01/Accounts/" + accountSID + "/Messages.json"
	findNumber   = "GET api.twilio.com/2010-04-01/Accounts/" + accountSID + "/IncomingPhoneNumbers.json"
	listServices = "GET messaging.twilio.com/v1/Services"
	readService  = "GET messaging.twilio.com/v1/Services/" + serviceSID
	writeService = "POST messaging.twilio.com/v1/Services/" + serviceSID
	listMembers  = "GET messaging.twilio.com/v1/Services/" + serviceSID + "/PhoneNumbers"
)

var (
	credentials = map[string]string{"accountSid": accountSID, "authToken": authToken}

	fromNumber  = map[string]string{"senderKind": "number", "from": "+12025550102"}
	fromService = map[string]string{"senderKind": "service", "from": serviceSID}
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

type reply struct {
	status int
	body   string
}

// api answers in place of Twilio's two hosts and keeps what it was asked: each call as "METHOD host/path", with the
// user it was signed in as, its query and its form.
type api struct {
	answer         func(call string, form url.Values) reply
	calls, users   []string
	queries, forms []url.Values
}

func (s *api) RoundTrip(req *http.Request) (*http.Response, error) {
	user, password, _ := req.BasicAuth()
	known := user == accountSID && password == authToken || user == keySID && password == keySecret
	if req.URL.Scheme != "https" || !known {
		s.calls = append(s.calls, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	asked := req.Clone(req.Context())
	// A form that cannot be read leaves no values.
	_ = asked.ParseForm()
	call := req.Method + " " + req.URL.Host + req.URL.Path
	s.calls, s.users = append(s.calls, call), append(s.users, user)
	s.queries, s.forms = append(s.queries, req.URL.Query()), append(s.forms, asked.PostForm)
	r := s.answer(call, asked.PostForm)
	return &http.Response{StatusCode: r.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(r.body)), Request: req}, nil
}

// answers are the replies to the calls that are known. Another finds nothing.
func answers(known map[string]reply) func(string, url.Values) reply {
	return func(call string, _ url.Values) reply {
		if r, ok := known[call]; ok {
			return r
		}
		return reply{http.StatusNotFound, `{}`}
	}
}

// each runs a test against the adapter embedded and over gRPC, with a Twilio of its own.
func each(t *testing.T, answer func(call string, form url.Values) reply, run func(t *testing.T, executor integrations.Executor, s *api)) {
	t.Helper()
	for _, mode := range []string{"embedded", "remote"} {
		t.Run(mode, func(t *testing.T) {
			s := &api{answer: answer}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(twilio.New(&http.Client{Transport: s}, "")))
			var executor integrations.Executor = registry
			if mode == "remote" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

// same fails the test unless the messages are equal.
func same(t *testing.T, want, got proto.Message) {
	t.Helper()
	assert.Empty(t, cmp.Diff(want, got, protocmp.Transform()))
}

func accountOf(credentials map[string]string) *v1.Account {
	return &v1.Account{ProviderId: twilio.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}
}

func send(t *testing.T, executor integrations.Executor, credentials, settings map[string]string, callback string) *v1.SendSMSResponse {
	t.Helper()
	response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
		Account: accountOf(credentials), Settings: settings, To: "+12025550101", Body: "Example", DeliveryCallbackUrl: callback,
	})
	require.NoError(t, err)
	return response
}

func configure(t *testing.T, executor integrations.Executor, settings map[string]string, action v1.HookAction) *v1.ConfigureHookResponse {
	t.Helper()
	response, err := executor.ConfigureHook(t.Context(), &v1.ConfigureHookRequest{
		Account: accountOf(credentials), Settings: settings, Url: hook, Action: action,
	})
	require.NoError(t, err)
	return response
}

func inspect(t *testing.T, executor integrations.Executor, settings map[string]string) *v1.InspectHookResponse {
	t.Helper()
	response, err := executor.InspectHook(t.Context(), &v1.InspectHookRequest{Account: accountOf(credentials), Settings: settings})
	require.NoError(t, err)
	return response
}

func TestTwilioSendsThroughMessagingService(t *testing.T) {
	created := answers(map[string]reply{sendMessage: {http.StatusCreated, jsontest.Of(object{"sid": messageSID})}})
	each(t, created, func(t *testing.T, executor integrations.Executor, s *api) {
		same(t, &v1.SendSMSResponse{
			Result: &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}, MessageId: messageSID,
		}, send(t, executor, credentials, fromService, hook))
		assert.Equal(t, []string{sendMessage}, s.calls)
		assert.Equal(t, []string{accountSID}, s.users)
		assert.Equal(t, []url.Values{{
			"MessagingServiceSid": {serviceSID}, "To": {"+12025550101"}, "Body": {"Example"}, "StatusCallback": {hook},
		}}, s.forms)
	})
}

func TestTwilioSendsFromANumberWithAnAPIKey(t *testing.T) {
	created := answers(map[string]reply{sendMessage: {http.StatusCreated, jsontest.Of(object{"sid": messageSID})}})
	withKey := map[string]string{"accountSid": accountSID, "authToken": authToken, "apiKeySid": keySID, "apiKeySecret": keySecret}
	each(t, created, func(t *testing.T, executor integrations.Executor, s *api) {
		same(t, &v1.SendSMSResponse{
			Result: &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}, MessageId: messageSID,
		}, send(t, executor, withKey, fromNumber, ""))
		assert.Equal(t, []string{sendMessage}, s.calls)
		assert.Equal(t, []string{keySID}, s.users)
		assert.Equal(t, []url.Values{{"From": {"+12025550102"}, "To": {"+12025550101"}, "Body": {"Example"}}}, s.forms)
	})
}

func TestTwilioReadsWhatARefusedSendMeans(t *testing.T) {
	for name, test := range map[string]struct {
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
			refused := answers(map[string]reply{sendMessage: {
				test.status, jsontest.Of(object{"code": test.code, "message": "The number +12025550101 was refused"}),
			}})
			each(t, refused, func(t *testing.T, executor integrations.Executor, s *api) {
				response := send(t, executor, credentials, fromNumber, "")
				assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_REFUSED, response.GetResult().GetOutcome())
				assert.Equal(t, test.want, response.GetResult().GetFailureKind())
				assert.Equal(t, test.code, response.GetResult().GetErrorCode())
				assert.Empty(t, response.GetMessageId())
				assert.Equal(t, []string{sendMessage}, s.calls)
			})
		})
	}
}

// Twilio may have taken a message whose request timed out.
func TestTwilioLeavesAcceptanceUnknown(t *testing.T) {
	timedOut := answers(map[string]reply{sendMessage: {status: http.StatusRequestTimeout}})
	each(t, timedOut, func(t *testing.T, executor integrations.Executor, s *api) {
		response := send(t, executor, credentials, fromNumber, "")
		assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, response.GetResult().GetOutcome())
		assert.Empty(t, response.GetMessageId())
		assert.Equal(t, []string{sendMessage}, s.calls)
	})
}

func TestTwilioAdvertisesThatItRegistersSMSCallbacks(t *testing.T) {
	each(t, answers(nil), func(t *testing.T, executor integrations.Executor, _ *api) {
		providers, err := executor.ListProviders(t.Context())
		require.NoError(t, err)
		require.Len(t, providers, 1)
		assert.Contains(t, providers[0].GetCapabilities(), v1.Capability_CAPABILITY_HOOK_SETUP)
		assert.NotContains(t, providers[0].GetRequiredCapabilities(), v1.Capability_CAPABILITY_HOOK_SETUP)
	})
}

func TestTwilioConfiguresMessagingServiceCallbacks(t *testing.T) {
	free := reply{http.StatusOK, jsontest.Of(object{"sid": serviceSID})}
	each(t, answers(map[string]reply{readService: free, writeService: free}), func(t *testing.T, executor integrations.Executor, s *api) {
		same(t, &v1.ConfigureHookResponse{Registered: true}, configure(t, executor, fromService, v1.HookAction_HOOK_ACTION_REGISTER))
		assert.Equal(t, []string{readService, writeService}, s.calls)
		assert.Equal(t, []url.Values{{}, {
			"InboundRequestUrl": {hook}, "InboundMethod": {http.MethodPost}, "StatusCallback": {hook}, "UseInboundWebhookOnNumber": {"false"},
		}}, s.forms)
	})
}

func TestTwilioReadsSMSCallback(t *testing.T) {
	// number is one that answers at our address, with changes.
	number := func(changes object) object {
		fields := object{
			"sid": numberSID, "phone_number": "+12025550102",
			"sms_url": hook, "sms_method": "POST", "sms_application_sid": "", "sms_fallback_url": "",
		}
		maps.Copy(fields, changes)
		return fields
	}
	service := func(address string, numbersAnswer bool) object {
		return object{"sid": serviceSID, "inbound_request_url": address, "use_inbound_webhook_on_number": numbersAnswer}
	}
	member := object{"sid": numberSID}
	// A number that something else of its own holds is not looked for in the services.
	alone, everywhere := []string{findNumber}, []string{findNumber, listServices, listMembers}
	queries := map[string]url.Values{
		findNumber:   {"PageSize": {"20"}, "PhoneNumber": {"+12025550102"}},
		listServices: {"PageSize": {"1000"}},
		listMembers:  {"PageSize": {"1000"}},
		readService:  {},
	}
	for name, test := range map[string]struct {
		sender  map[string]string
		number  object
		service object
		members list
		url     string
		held    bool
		calls   []string
	}{
		"a number with our address":               {fromNumber, number(nil), service("", false), list{}, hook, false, everywhere},
		"a number with none":                      {fromNumber, number(object{"sms_url": ""}), service("", false), list{}, "", false, everywhere},
		"a number held by an application":         {fromNumber, number(object{"sms_application_sid": "AP" + strings.Repeat("0", 32)}), service("", false), list{}, hook, true, alone},
		"a number held by a fallback URL":         {fromNumber, number(object{"sms_fallback_url": "https://other.example.com/fallback"}), service("", false), list{}, hook, true, alone},
		"a number answered with GET":              {fromNumber, number(object{"sms_method": "GET"}), service("", false), list{}, hook, true, alone},
		"a number in a service":                   {fromNumber, number(nil), service("", false), list{member}, hook, true, everywhere},
		"a number in a service that defers to it": {fromNumber, number(nil), service("", true), list{member}, hook, false, everywhere},
		"a service with our address":              {fromService, nil, service(hook, false), nil, hook, false, []string{readService}},
		"a service whose numbers take inbound":    {fromService, nil, service(hook, true), nil, hook, true, []string{readService}},
		"a service with none":                     {fromService, nil, service("", false), nil, "", false, []string{readService}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answers(map[string]reply{
				findNumber:   {http.StatusOK, jsontest.Of(object{"incoming_phone_numbers": list{test.number}})},
				listServices: {http.StatusOK, jsontest.Of(object{"services": list{test.service}})},
				listMembers:  {http.StatusOK, jsontest.Of(object{"phone_numbers": test.members})},
				readService:  {http.StatusOK, jsontest.Of(test.service)},
			}), func(t *testing.T, executor integrations.Executor, s *api) {
				same(t, &v1.InspectHookResponse{Url: test.url, HeldElsewhere: test.held}, inspect(t, executor, test.sender))
				assert.Equal(t, test.calls, s.calls)
				for i, call := range s.calls {
					assert.Equal(t, queries[call], s.queries[i], call)
				}
			})
		})
	}
}

func TestTwilioAnswersUnsupportedForAnAlphanumericSender(t *testing.T) {
	named := map[string]string{"senderKind": "alphanumeric", "from": "Example"}
	unsupported := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}
	t.Run("a write", func(t *testing.T) {
		each(t, answers(nil), func(t *testing.T, executor integrations.Executor, s *api) {
			same(t, &v1.ConfigureHookResponse{Issue: unsupported}, configure(t, executor, named, v1.HookAction_HOOK_ACTION_REGISTER))
			assert.Empty(t, s.calls)
		})
	})
	t.Run("a read", func(t *testing.T) {
		each(t, answers(nil), func(t *testing.T, executor integrations.Executor, s *api) {
			same(t, &v1.InspectHookResponse{Issue: unsupported}, inspect(t, executor, named))
			assert.Empty(t, s.calls)
		})
	})
}

func TestTwilioCarriesItsErrorCodeOfARefusedCallbackCall(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want int32
	}{"with a code": {`{"code":20003}`, 20003}, "without a code": {`{"message":"denied"}`, 0}} {
		t.Run(name, func(t *testing.T) {
			refused := reply{http.StatusUnauthorized, test.body}
			issue := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, ErrorCode: test.want}
			t.Run("a write", func(t *testing.T) {
				each(t, answers(map[string]reply{
					readService: {http.StatusOK, jsontest.Of(object{"sid": serviceSID})}, writeService: refused,
				}), func(t *testing.T, executor integrations.Executor, s *api) {
					same(t, &v1.ConfigureHookResponse{Issue: issue}, configure(t, executor, fromService, v1.HookAction_HOOK_ACTION_REGISTER))
					assert.Equal(t, []string{readService, writeService}, s.calls)
				})
			})
			t.Run("a read", func(t *testing.T) {
				each(t, answers(map[string]reply{readService: refused}), func(t *testing.T, executor integrations.Executor, s *api) {
					same(t, &v1.InspectHookResponse{Issue: issue}, inspect(t, executor, fromService))
					assert.Equal(t, []string{readService}, s.calls)
				})
			})
		})
	}
}

func TestTwilioReleasesOnlyItsOwnSMSCallback(t *testing.T) {
	const foreign = "https://other.example.com/hooks/fixture"
	for name, test := range map[string]struct {
		before, after string
		held          bool
		calls         []string
	}{
		"none":      {"", "", false, []string{readService, readService}},
		"another's": {foreign, foreign, true, []string{readService, readService}},
		"ours":      {hook, "", false, []string{readService, writeService, readService}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, s *api) {
				inbound, status := test.before, test.before
				s.answer = func(call string, form url.Values) reply {
					if call == writeService {
						inbound, status = form.Get("InboundRequestUrl"), form.Get("StatusCallback")
					}
					return reply{http.StatusOK, jsontest.Of(object{"sid": serviceSID, "inbound_request_url": inbound, "status_callback": status})}
				}
				same(t, &v1.ConfigureHookResponse{HeldElsewhere: test.held}, configure(t, executor, fromService, v1.HookAction_HOOK_ACTION_RELEASE))
				same(t, &v1.InspectHookResponse{Url: test.after}, inspect(t, executor, fromService))
				assert.Equal(t, test.calls, s.calls)
				for i, call := range s.calls {
					if call == writeService {
						// A field that is left out keeps its value at Twilio.
						assert.Equal(t, url.Values{
							"InboundRequestUrl": {""}, "InboundMethod": {http.MethodPost}, "StatusCallback": {""}, "UseInboundWebhookOnNumber": {"false"},
						}, s.forms[i])
					}
				}
			})
		})
	}
}

// signed is a callback of Twilio to a number, signed with token for the address signedFor.
func signed(credentials map[string]string, signedFor, postedTo, token string, form url.Values) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: accountOf(credentials), Settings: fromNumber,
		Method: http.MethodPost, Url: postedTo, Body: []byte(form.Encode()),
		Headers: []*v1.CallbackHeader{{Name: "X-Twilio-Signature", Values: [][]byte{[]byte(sign(token, signedFor, form))}}},
	}
}

func sign(token, address string, form url.Values) string {
	content := address
	for _, name := range slices.Sorted(maps.Keys(form)) {
		content += name + form.Get(name)
	}
	mac := hmac.New(sha1.New, []byte(token))
	_, _ = mac.Write([]byte(content))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func verify(t *testing.T, executor integrations.Executor, request *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), request)
	require.NoError(t, err)
	return response
}

var unauthentic = &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}

func TestTwilioVerifiesInboundSMS(t *testing.T) {
	const address = "https://example.com/hooks/fixture-key"
	form := url.Values{
		"AccountSid": {accountSID}, "Body": {"STOP"}, "From": {"+12025550101"}, "To": {"+12025550102"}, "MessageSid": {messageSID},
	}
	// The signature is written out, so that sign is not its own judge.
	request := func(postedTo string) *v1.VerifyCallbackRequest {
		return &v1.VerifyCallbackRequest{
			Account: accountOf(credentials), Settings: fromNumber, Method: http.MethodPost, Url: postedTo, Body: []byte(form.Encode()),
			Headers: []*v1.CallbackHeader{{Name: "X-Twilio-Signature", Values: [][]byte{[]byte("0G8hXyjRTl4VmNBPw6fa1z/Cubw=")}}},
		}
	}
	received := func(optedOut bool) *v1.VerifyCallbackResponse {
		return &v1.VerifyCallbackResponse{
			Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
			Result: &v1.VerifyCallbackResponse_Sms{Sms: &v1.SMSEvents{Updates: []*v1.SMSUpdate{{
				EventId: messageSID, MessageId: messageSID, Destination: "+12025550101", Text: "STOP", OptedOut: optedOut,
			}}}},
			Acknowledgement: &v1.CallbackChallenge{Body: []byte("<Response/>"), ContentType: "text/xml"},
		}
	}
	t.Run("a reply Twilio gave no verdict on", func(t *testing.T) {
		each(t, answers(nil), func(t *testing.T, executor integrations.Executor, _ *api) {
			same(t, received(false), verify(t, executor, request(address)))
		})
	})
	for keyword, optedOut := range map[string]bool{"STOP": true, "HELP": false, "START": false} {
		t.Run("a reply Twilio answered as "+keyword, func(t *testing.T) {
			answered := maps.Clone(form)
			answered.Set("OptOutType", keyword)
			each(t, answers(nil), func(t *testing.T, executor integrations.Executor, _ *api) {
				same(t, received(optedOut), verify(t, executor, signed(credentials, address, address, authToken, answered)))
			})
		})
	}
	t.Run("another address", func(t *testing.T) {
		each(t, answers(nil), func(t *testing.T, executor integrations.Executor, _ *api) {
			same(t, unauthentic, verify(t, executor, request("https://example.com/hooks/rotated-key")))
		})
	})
}

func report(status string) url.Values {
	return url.Values{"AccountSid": {accountSID}, "MessageSid": {messageSID}, "MessageStatus": {status}, "To": {"+12025550101"}}
}

func TestTwilioTakesACallbackSignedForItsURLAlone(t *testing.T) {
	const verified, refused = v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
	for name, test := range map[string]struct {
		signedFor, postedTo, token string
		want                       v1.CallbackOutcome
	}{
		"its URL":              {hook, hook, authToken, verified},
		"its URL with a query": {hook + "?region=ie1", hook + "?region=ie1", authToken, verified},
		"a changed query":      {hook + "?region=ie1", hook + "?region=us1", authToken, refused},
		"a dropped query":      {hook + "?region=ie1", hook, authToken, refused},
		"another host":         {"https://attacker.example/hooks/fixture", hook, authToken, refused},
		"another token":        {hook, hook, "another-token", refused},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answers(nil), func(t *testing.T, executor integrations.Executor, _ *api) {
				response := verify(t, executor, signed(credentials, test.signedFor, test.postedTo, test.token, report("delivered")))
				assert.Equal(t, test.want, response.GetOutcome())
				assert.Equal(t, test.want == verified, response.GetResult() != nil)
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	anonymous := report("delivered")
	anonymous.Del("AccountSid")
	for name, test := range map[string]struct {
		credentials map[string]string
		form        url.Values
	}{
		// The report names no account either, as the source has none to compare it with.
		"no settings":    {nil, anonymous},
		"an empty token": {map[string]string{"accountSid": accountSID, "authToken": ""}, report("delivered")},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answers(nil), func(t *testing.T, executor integrations.Executor, _ *api) {
				// Anyone can sign with an empty key.
				same(t, unauthentic, verify(t, executor, signed(test.credentials, hook, hook, "", test.form)))
			})
		})
	}
}

func TestTwilioReadsWhatADeliveryReportMeans(t *testing.T) {
	const delivered, undelivered = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
	for name, test := range map[string]struct {
		status, code string
		want         *v1.DeliveryNotice
	}{
		"on the way":       {"sent", "", nil},
		"delivered":        {"delivered", "", &v1.DeliveryNotice{Status: delivered, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS}},
		"unreachable":      {"undelivered", "30003", &v1.DeliveryNotice{Status: undelivered, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS, Code: "30003"}},
		"failed":           {"failed", "30005", &v1.DeliveryNotice{Status: undelivered, FailureKind: v1.FailureKind_FAILURE_KIND_DEAD_NUMBER, Code: "30005"}},
		"a landline":       {"undelivered", "30006", &v1.DeliveryNotice{Status: undelivered, FailureKind: v1.FailureKind_FAILURE_KIND_DEAD_NUMBER, Code: "30006"}},
		"filtered content": {"undelivered", "30007", &v1.DeliveryNotice{Status: undelivered, FailureKind: v1.FailureKind_FAILURE_KIND_CONTENT, Code: "30007"}},
	} {
		t.Run(name, func(t *testing.T) {
			form := report(test.status)
			if test.code != "" {
				form.Set("ErrorCode", test.code)
			}
			want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
			if test.want != nil {
				test.want.EventId, test.want.MessageId, test.want.Destination = messageSID+"/"+test.status, messageSID, "+12025550101"
				want.Result = &v1.VerifyCallbackResponse_Sms{Sms: &v1.SMSEvents{Notices: []*v1.DeliveryNotice{test.want}}}
			}
			each(t, answers(nil), func(t *testing.T, executor integrations.Executor, _ *api) {
				same(t, want, verify(t, executor, signed(credentials, hook, hook, authToken, form)))
			})
		})
	}
}
