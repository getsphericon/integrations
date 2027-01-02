package smsru_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/smsru"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

const (
	apiID   = "00000000-0000-0000-0000-000000000000"
	message = "000000-10000000"

	sendCall    = "POST /sms/send"
	statusCall  = "POST /sms/status"
	balanceCall = "POST /my/balance"
)

// object is a JSON object.
type object = map[string]any

type reply struct {
	status int
	body   string
}

// service answers in SMS.ru's place and keeps what it was asked: a call and its form have the same index.
type service struct {
	answer func(form url.Values) reply
	calls  []string
	forms  []url.Values
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	form := req.Clone(req.Context())
	err := form.ParseForm()
	expected := err == nil && req.URL.Scheme == "https" && req.URL.Host == "sms.ru"
	// A query is a part of the call, since the key must not get into one.
	call := req.Method + " " + req.URL.RequestURI()
	if !expected {
		call = "unexpected " + req.Method + " " + req.URL.Host
	}
	s.calls = append(s.calls, call)
	s.forms = append(s.forms, form.PostForm)
	if !expected {
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	r := s.answer(form.PostForm)
	return &http.Response{
		StatusCode: r.status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(r.body)), Request: req,
	}, nil
}

func fixed(status int, body string) func(url.Values) reply {
	return func(url.Values) reply { return reply{status, body} }
}

// verdict is the outcome of a request, or of one message in it.
func verdict(status string, code int) object { return object{"status": status, "status_code": code} }

// answered is the answer to a request that SMS.ru took, with what it says of each number or message.
func answered(messages object) string {
	return jsontest.Of(object{"status": "OK", "status_code": 100, "sms": messages, "balance": 10.5})
}

// accepted is the answer to a message that SMS.ru takes.
var accepted = answered(object{"12025550101": object{"status": "OK", "status_code": 100, "sms_id": message}})

func registry(t *testing.T, s *service) *executor.Registry {
	t.Helper()
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(smsru.New(&http.Client{Transport: s})))
	return registry
}

// each runs a test against the adapter embedded and over gRPC, with a service of its own.
func each(t *testing.T, answer func(url.Values) reply, run func(t *testing.T, executor integrations.Executor, s *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := &service{answer: answer}
			embedded := registry(t, s)
			if mode == "grpc" {
				run(t, integrationstest.Remote(t, embedded), s)
				return
			}
			run(t, embedded, s)
		})
	}
}

func account(credentials map[string]string) *v1.Account {
	return &v1.Account{ProviderId: smsru.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}
}

func credentials() map[string]string { return map[string]string{"apiId": apiID} }

func sendRequest() *v1.SendSMSRequest {
	return &v1.SendSMSRequest{
		Account: account(credentials()), Settings: map[string]string{"from": "Example"}, To: "+12025550101", Body: "Example",
		DeliveryCallbackUrl: "https://example.com/hooks/example",
	}
}

func send(t *testing.T, executor integrations.Executor, request *v1.SendSMSRequest) *v1.SendSMSResponse {
	t.Helper()
	response, err := executor.SendSMS(t.Context(), request)
	require.NoError(t, err)
	return response
}

func TestSend(t *testing.T) {
	const (
		refused     = v1.SendOutcome_SEND_OUTCOME_REFUSED
		unconfirmed = v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED
		ambiguous   = v1.FailureKind_FAILURE_KIND_AMBIGUOUS
	)
	number := func(code int) string {
		return answered(object{"12025550101": object{"status": "ERROR", "status_code": code, "status_text": "12025550101"}})
	}
	for name, test := range map[string]struct {
		status  int
		body    string
		outcome v1.SendOutcome
		kind    v1.FailureKind
		code    int32
		id      string
	}{
		"accepted":                   {200, accepted, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, 0, 0, message},
		"wrong key":                  {200, jsontest.Of(verdict("ERROR", 200)), refused, v1.FailureKind_FAILURE_KIND_AUTHENTICATION, 200, ""},
		"funds":                      {200, number(201), refused, v1.FailureKind_FAILURE_KIND_QUOTA, 201, ""},
		"number":                     {200, number(207), refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 207, ""},
		"own stop list":              {200, number(209), refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 209, ""},
		"provider stop list":         {200, number(215), refused, v1.FailureKind_FAILURE_KIND_OPTED_OUT, 215, ""},
		"content":                    {200, number(216), refused, v1.FailureKind_FAILURE_KIND_CONTENT, 216, ""},
		"unavailable":                {200, number(220), refused, v1.FailureKind_FAILURE_KIND_THROTTLED, 220, ""},
		"operator not connected":     {200, number(204), refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 204, ""},
		"sender needed":              {200, number(221), refused, v1.FailureKind_FAILURE_KIND_PERMISSION, 221, ""},
		"account not confirmed":      {200, number(302), refused, v1.FailureKind_FAILURE_KIND_PERMISSION, 302, ""},
		"account daily limit":        {200, number(206), refused, v1.FailureKind_FAILURE_KIND_QUOTA, 206, ""},
		"number daily limit":         {200, number(230), refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 230, ""},
		"same text a minute":         {200, number(231), refused, v1.FailureKind_FAILURE_KIND_THROTTLED, 231, ""},
		"code a short while":         {200, number(233), refused, v1.FailureKind_FAILURE_KIND_THROTTLED, 233, ""},
		"same text a day":            {200, number(232), refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 232, ""},
		"unknown code":               {200, number(999), refused, v1.FailureKind_FAILURE_KIND_UNSPECIFIED, 999, ""},
		"server error":               {200, jsontest.Of(verdict("ERROR", 500)), unconfirmed, ambiguous, 0, ""},
		"server error of the number": {200, number(500), unconfirmed, ambiguous, 0, ""},
		"gateway":                    {502, `no`, unconfirmed, ambiguous, 0, ""},
		"no id":                      {200, answered(object{"12025550101": verdict("OK", 100)}), unconfirmed, ambiguous, 0, ""},
		"no number":                  {200, jsontest.Of(verdict("OK", 100)), unconfirmed, ambiguous, 0, ""},
		"too many requests":          {429, ``, refused, v1.FailureKind_FAILURE_KIND_THROTTLED, 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(test.status, test.body), func(t *testing.T, executor integrations.Executor, s *service) {
				response := send(t, executor, sendRequest())
				assert.Equal(t, test.outcome, response.GetResult().GetOutcome())
				assert.Equal(t, test.kind, response.GetResult().GetFailureKind())
				assert.Equal(t, test.code, response.GetResult().GetErrorCode())
				assert.Equal(t, test.id, response.GetMessageId())
				// The result repeats neither the address nor the key.
				assert.NotContains(t, response.String(), "2025550101")
				assert.NotContains(t, response.String(), apiID)
				assert.Equal(t, []string{sendCall}, s.calls)
				// The form is whole: with the test parameter in it SMS.ru would send nothing.
				assert.Equal(t, []url.Values{{
					"api_id": {apiID}, "json": {"1"}, "to": {"12025550101"}, "msg": {"Example"}, "from": {"Example"},
				}}, s.forms)
			})
		})
	}
}

func TestSendRefusesBadInputWithoutARequest(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*v1.SendSMSRequest)
		want   v1.Diagnostic
	}{
		"no key":    {func(r *v1.SendSMSRequest) { r.Account = account(nil) }, v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS},
		"no sender": {func(r *v1.SendSMSRequest) { r.Settings = nil }, v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS},
		"a sender of twelve characters": {
			func(r *v1.SendSMSRequest) { r.Settings = map[string]string{"from": "TwelveLetter"} }, v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS,
		},
		"two numbers": {func(r *v1.SendSMSRequest) { r.To = "+12025550101,+12025550103" }, v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST},
		"no text":     {func(r *v1.SendSMSRequest) { r.Body = "" }, v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(http.StatusOK, accepted), func(t *testing.T, executor integrations.Executor, s *service) {
				request := sendRequest()
				test.change(request)
				response := send(t, executor, request)
				assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_REFUSED, response.GetResult().GetOutcome())
				assert.Equal(t, v1.FailureKind_FAILURE_KIND_VALIDATION, response.GetResult().GetFailureKind())
				assert.Equal(t, test.want, response.GetResult().GetDiagnostic())
				assert.Empty(t, s.calls)
			})
		})
	}
}

func TestTheFormTakesASenderOfAtMostElevenCharacters(t *testing.T) {
	var schema struct {
		Properties struct {
			From struct {
				Pattern   string `json:"pattern"`
				MaxLength int    `json:"maxLength"`
			} `json:"from"`
		} `json:"properties"`
	}
	document := smsru.New(nil).Manifest.GetUseSchemasJson()[v1.Capability_CAPABILITY_SMS_SEND.String()]
	require.NoError(t, json.Unmarshal([]byte(document), &schema))
	assert.Equal(t, 11, schema.Properties.From.MaxLength)
	assert.Regexp(t, schema.Properties.From.Pattern, "ElevenChars")
	assert.NotRegexp(t, schema.Properties.From.Pattern, "TwelveLetter")
}

// event is an entry of a callback: the kind of the event, the id of the message and its status code.
func event(kind, id string, code int) string {
	return strings.Join([]string{kind, id, strconv.Itoa(code)}, "\n")
}

func callback(entries ...string) *v1.VerifyCallbackRequest {
	form := url.Values{}
	for i, entry := range entries {
		form.Set("data["+strconv.Itoa(i)+"]", entry)
	}
	return &v1.VerifyCallbackRequest{
		Account: account(credentials()), Method: http.MethodPost, Url: "https://example.com/hooks/example",
		Body: []byte(form.Encode()),
	}
}

func verify(t *testing.T, executor integrations.Executor, request *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), request)
	require.NoError(t, err)
	return response
}

func TestCallbackReadsTheStatusesBack(t *testing.T) {
	statuses := answered(object{
		"1-1": verdict("OK", 103), "1-2": verdict("OK", 150),
		// 1-3 was claimed delivered and is not the account's; 1-4 is still on its way.
		"1-3": verdict("ERROR", -1), "1-4": verdict("OK", 102),
	})
	each(t, fixed(http.StatusOK, statuses), func(t *testing.T, executor integrations.Executor, s *service) {
		response := verify(t, executor, callback(
			event("sms_status", "1-1", 103)+"\n1700000000",
			// The callback's own status of 1-2 is not what is reported.
			event("sms_status", "1-2", 103), event("sms_status", "1-3", 103), event("sms_status", "1-4", 104),
			event("sms_status", "1-5", 102), event("other_event", "1-6", 103), event("sms_status", "1-1", 103),
		))
		assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, response.GetOutcome())
		assert.Nil(t, response.GetAcknowledgement())
		assert.Empty(t, cmp.Diff(&v1.SMSEvents{Notices: []*v1.DeliveryNotice{
			{EventId: "1-1/103", MessageId: "1-1", Code: "103", Status: v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED},
			{
				EventId: "1-2/150", MessageId: "1-2", Code: "150", Status: v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED,
				FailureKind: v1.FailureKind_FAILURE_KIND_DESTINATION,
			},
		}}, response.GetSms(), protocmp.Transform()))
		assert.Equal(t, []string{statusCall}, s.calls)
		assert.Equal(t, []url.Values{{"api_id": {apiID}, "json": {"1"}, "sms_id": {"1-1,1-2,1-3,1-4"}}}, s.forms)
	})
}

// A final report is not lost to an account that does not say it yet: without the acknowledgement the
// callback stays unanswered, and what is final is reported all the same.
func TestCallbackIsAcknowledgedOnlyWhenEveryMessageIsSettled(t *testing.T) {
	acknowledgement := &v1.CallbackChallenge{StatusCode: http.StatusOK, Body: []byte("100"), ContentType: "text/plain"}
	for name, test := range map[string]struct {
		id      string
		verdict object
		want    *v1.CallbackChallenge
		notices []string
	}{
		"delivered":     {"1-2", verdict("OK", 103), acknowledgement, []string{"1-1/103", "1-2/103"}},
		"not found":     {"1-2", verdict("ERROR", -1), acknowledgement, []string{"1-1/103"}},
		"still sending": {"1-2", verdict("OK", 102), nil, []string{"1-1/103"}},
		"its own error": {"1-2", verdict("ERROR", 500), nil, []string{"1-1/103"}},
		"left out":      {"1-3", verdict("OK", 103), nil, []string{"1-1/103"}},
	} {
		t.Run(name, func(t *testing.T) {
			statuses := answered(object{"1-1": verdict("OK", 103), test.id: test.verdict})
			each(t, fixed(http.StatusOK, statuses), func(t *testing.T, executor integrations.Executor, _ *service) {
				response := verify(t, executor, callback(event("sms_status", "1-1", 103), event("sms_status", "1-2", 104)))
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, response.GetOutcome())
				assert.Empty(t, cmp.Diff(test.want, response.GetAcknowledgement(), protocmp.Transform()))
				notices := lo.Map(response.GetSms().GetNotices(), func(notice *v1.DeliveryNotice, _ int) string { return notice.GetEventId() })
				assert.Equal(t, test.notices, notices)
			})
		})
	}
}

func TestCallbackReadsMoreThanOneBatch(t *testing.T) {
	var entries []string
	want := map[string]bool{}
	for i := range 250 {
		id := fmt.Sprintf("1-%d", i)
		entries = append(entries, event("sms_status", id, 103))
		want[id] = true
	}
	delivered := func(form url.Values) reply {
		messages := object{}
		for id := range strings.SplitSeq(form.Get("sms_id"), ",") {
			messages[id] = verdict("OK", 103)
		}
		return reply{http.StatusOK, answered(messages)}
	}
	each(t, delivered, func(t *testing.T, executor integrations.Executor, s *service) {
		notices := verify(t, executor, callback(entries...)).GetSms().GetNotices()
		assert.Len(t, notices, 250)
		got := lo.SliceToMap(notices, func(notice *v1.DeliveryNotice) (string, bool) { return notice.GetMessageId(), true })
		assert.Equal(t, want, got)
		assert.Equal(t, []string{statusCall, statusCall, statusCall}, s.calls)
		for _, form := range s.forms {
			assert.LessOrEqual(t, len(strings.Split(form.Get("sms_id"), ",")), 100)
		}
	})
}

func TestCallbackIsNotAcknowledgedWithoutTheStatuses(t *testing.T) {
	for name, answer := range map[string]func(url.Values) reply{
		"revoked key": fixed(http.StatusOK, jsontest.Of(verdict("ERROR", 200))),
		"rate limit":  fixed(http.StatusTooManyRequests, ``),
		"malformed":   fixed(http.StatusOK, `no`),
		"no statuses": fixed(http.StatusOK, jsontest.Of(verdict("OK", 100))),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answer, func(t *testing.T, executor integrations.Executor, s *service) {
				response, err := executor.VerifyCallback(t.Context(), callback(event("sms_status", "1-1", 103)))
				require.ErrorContains(t, err, "failed")
				assert.NotContains(t, err.Error(), apiID)
				assert.Nil(t, response)
				assert.Equal(t, []string{statusCall}, s.calls)
			})
		})
	}
}

// SMS.ru signs no callback. The key of the account reads the statuses back, so an account without one takes none.
func TestCallbackThatIsNotReadBack(t *testing.T) {
	delivered := event("sms_status", "1-1", 103)
	noKey, emptyKey, get := callback(delivered), callback(delivered), callback(delivered)
	noKey.Account = account(nil)
	emptyKey.Account = account(map[string]string{"apiId": ""})
	get.Method = http.MethodGet
	for name, test := range map[string]struct {
		request *v1.VerifyCallbackRequest
		want    v1.CallbackOutcome
	}{
		"no key":       {noKey, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"an empty key": {emptyKey, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"no data":      {callback(), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"get":          {get, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"progress":     {callback(event("sms_status", "1-1", 101)), v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED},
	} {
		t.Run(name, func(t *testing.T) {
			statuses := answered(object{"1-1": verdict("OK", 103)})
			each(t, fixed(http.StatusOK, statuses), func(t *testing.T, executor integrations.Executor, s *service) {
				response := verify(t, executor, test.request)
				assert.Equal(t, test.want, response.GetOutcome())
				assert.Nil(t, response.GetSms())
				assert.Empty(t, s.calls)
			})
		})
	}
}

func check(t *testing.T, executor integrations.Executor, account *v1.Account) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: account})
	require.NoError(t, err)
	return report
}

func TestCheckConnection(t *testing.T) {
	for name, test := range map[string]struct {
		status  int
		body    string
		access  v1.CheckState
		issue   v1.IssueKind
		balance *v1.AccountBalance
	}{
		"available": {
			200, `{"status":"OK","status_code":100,"balance":4762.58}`, v1.CheckState_CHECK_STATE_AVAILABLE, 0,
			&v1.AccountBalance{Amount: 4762.58, Currency: "RUB"},
		},
		"wrong key":   {200, jsontest.Of(verdict("ERROR", 301)), v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, nil},
		"unconfirmed": {200, jsontest.Of(verdict("ERROR", 302)), v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, nil},
		"refused":     {200, jsontest.Of(verdict("ERROR", 210)), v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, nil},
		"rate limit":  {429, ``, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_THROTTLED, nil},
		"failure":     {200, jsontest.Of(verdict("ERROR", 500)), v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(test.status, test.body), func(t *testing.T, executor integrations.Executor, s *service) {
				report := check(t, executor, account(credentials()))
				assert.Equal(t, test.access, report.GetAccess())
				assert.Equal(t, test.issue, report.GetIssue().GetKind())
				assert.Empty(t, cmp.Diff(test.balance, report.GetAccountBalance(), protocmp.Transform()))
				assert.Equal(t, []string{balanceCall}, s.calls)
				assert.Equal(t, []url.Values{{"api_id": {apiID}, "json": {"1"}}}, s.forms)
			})
		})
	}
}

// An account saved in each settings version the adapter reads passes its check and sends.
func TestSavedSettingsVersions(t *testing.T) {
	s := &service{answer: fixed(http.StatusOK, accepted)}
	integrationstest.SettingsVersions(t, registry(t, s), smsru.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			s.calls, s.forms = nil, nil
			saved := account(example.Account)
			saved.SettingsVersion = version
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, check(t, executor, saved).GetAccess())
			request := sendRequest()
			request.Account, request.Settings = saved, example.Sender
			assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, send(t, executor, request).GetResult().GetOutcome())
			require.Equal(t, []string{balanceCall, sendCall}, s.calls)
			assert.Equal(t, example.Account["apiId"], s.forms[0].Get("api_id"))
			assert.Equal(t, example.Account["apiId"], s.forms[1].Get("api_id"))
			assert.Equal(t, example.Sender["from"], s.forms[1].Get("from"))
		})
}
