package smsc_test

import (
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/smsc"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/charmap"
	"google.golang.org/protobuf/testing/protocmp"
)

const (
	apiKey = "example-key"
	secret = "example-callback-secret"
	// randomID is the form of an id that the adapter makes.
	randomID = `^[0-9a-f]{32}$`

	sendCall    = "POST /sys/send.php"
	balanceCall = "POST /sys/balance.php"
)

// object is a JSON object.
type object = map[string]any

type reply struct {
	status int
	body   string
}

// service answers in SMSC's place and keeps what it was asked: a call and its form have the same index.
type service struct {
	answer func(form url.Values) reply
	calls  []string
	forms  []url.Values
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	form := req.Clone(req.Context())
	err := form.ParseForm()
	expected := err == nil && req.URL.Scheme == "https" && req.URL.Host == "smsc.ru"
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

// taken is the answer to a message that SMSC takes.
var taken = fixed(http.StatusOK, `{"id":17,"cnt":1}`)

func registry(t *testing.T, s *service) *executor.Registry {
	t.Helper()
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(smsc.New(&http.Client{Transport: s})))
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
	return &v1.Account{ProviderId: smsc.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}
}

func sendRequest() *v1.SendSMSRequest {
	return &v1.SendSMSRequest{
		Account:  account(map[string]string{"apiKey": apiKey}),
		Settings: map[string]string{"from": "Example"}, To: "+12025550101", Body: "Example",
		DeliveryCallbackUrl: "https://example.com/hooks/example",
	}
}

func send(t *testing.T, executor integrations.Executor, request *v1.SendSMSRequest) *v1.SendSMSResponse {
	t.Helper()
	response, err := executor.SendSMS(t.Context(), request)
	require.NoError(t, err)
	return response
}

func TestSendGivesEachMessageItsOwnID(t *testing.T) {
	echo := func(form url.Values) reply {
		return reply{http.StatusOK, jsontest.Of(object{"id": form.Get("id"), "cnt": 1})}
	}
	ids := map[string]bool{}
	each(t, echo, func(t *testing.T, executor integrations.Executor, s *service) {
		for range 2 {
			response := send(t, executor, sendRequest())
			assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, response.GetResult().GetOutcome())
			id := response.GetMessageId()
			assert.Regexp(t, randomID, id)
			assert.NotContains(t, ids, id)
			ids[id] = true
			require.NotEmpty(t, s.forms)
			assert.Equal(t, url.Values{
				"apikey": {apiKey}, "phones": {"+12025550101"}, "mes": {"Example"}, "sender": {"Example"},
				"fmt": {"3"}, "charset": {"utf-8"}, "id": {id},
			}, s.forms[len(s.forms)-1])
		}
		assert.Equal(t, []string{sendCall, sendCall}, s.calls)
	})
}

func TestSendOutcomes(t *testing.T) {
	const (
		accepted    = v1.SendOutcome_SEND_OUTCOME_ACCEPTED
		refused     = v1.SendOutcome_SEND_OUTCOME_REFUSED
		unconfirmed = v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED
		ambiguous   = v1.FailureKind_FAILURE_KIND_AMBIGUOUS
	)
	failure := func(code int) string {
		return jsontest.Of(object{"error": "message to 12025550101", "error_code": code, "id": 17})
	}
	for name, test := range map[string]struct {
		status  int
		body    string
		outcome v1.SendOutcome
		kind    v1.FailureKind
		code    int32
		id      string
	}{
		"numeric id":      {200, `{"id":17,"cnt":2}`, accepted, 0, 0, "17"},
		"parameters":      {200, failure(1), refused, v1.FailureKind_FAILURE_KIND_VALIDATION, 1, ""},
		"wrong key":       {200, failure(2), refused, v1.FailureKind_FAILURE_KIND_AUTHENTICATION, 2, ""},
		"funds":           {200, failure(3), refused, v1.FailureKind_FAILURE_KIND_QUOTA, 3, ""},
		"blocked address": {200, failure(4), refused, v1.FailureKind_FAILURE_KIND_THROTTLED, 4, ""},
		"forbidden":       {200, failure(6), refused, v1.FailureKind_FAILURE_KIND_UNSPECIFIED, 6, ""},
		"number":          {200, failure(7), refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 7, ""},
		"duplicate":       {200, failure(9), refused, v1.FailureKind_FAILURE_KIND_THROTTLED, 9, ""},
		"rate limit":      {429, ``, refused, v1.FailureKind_FAILURE_KIND_THROTTLED, 0, ""},
		"gateway":         {502, ``, unconfirmed, ambiguous, 0, ""},
		"nothing sent":    {200, `{"id":17,"cnt":0}`, unconfirmed, ambiguous, 0, ""},
		"no id":           {200, `{"cnt":1}`, unconfirmed, ambiguous, 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(test.status, test.body), func(t *testing.T, executor integrations.Executor, s *service) {
				response := send(t, executor, sendRequest())
				assert.Equal(t, test.outcome, response.GetResult().GetOutcome())
				assert.Equal(t, test.kind, response.GetResult().GetFailureKind())
				assert.Equal(t, test.code, response.GetResult().GetErrorCode())
				assert.Equal(t, test.id, response.GetMessageId())
				assert.NotContains(t, response.String(), "2025550101")
				assert.Equal(t, []string{sendCall}, s.calls)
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
		"a list":    {func(r *v1.SendSMSRequest) { r.To = "+12025550101,+12025550103" }, v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST},
		"long text": {func(r *v1.SendSMSRequest) { r.Body = strings.Repeat("a", 1001) }, v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, taken, func(t *testing.T, executor integrations.Executor, s *service) {
				request := sendRequest()
				test.change(request)
				response := send(t, executor, request)
				assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_REFUSED, response.GetResult().GetOutcome())
				assert.Equal(t, test.want, response.GetResult().GetDiagnostic())
				assert.Empty(t, s.calls)
			})
		})
	}
}

func TestSendRefusesTextSMSCReadsAsACommand(t *testing.T) {
	for name, text := range map[string]string{
		"a comment":                     "Hello\n~~~\nnot sent",
		"a comment after CRLF":          "Hello\r\n~~~\r\nnot sent",
		"a comment from the first line": "~~~\nnot sent",
		"a comment at the end":          "Hello\n~~~",
		"a call":                        "__CALL__: Hello",
		"a Viber message":               "__VIBER__: Hello",
		"a social network message":      "__SOC__: Hello",
		"an e-mail":                     "__MAIL__: Hello",
		"a bot message":                 "__BOT__: Hello",
		"a ping":                        "__PING__",
		"an HLR request":                "__HLR__",
		"small letters":                 "__auth__",
		"space before the command":      " \r\n__ping__",
	} {
		t.Run(name, func(t *testing.T) {
			each(t, taken, func(t *testing.T, executor integrations.Executor, s *service) {
				request := sendRequest()
				request.Body = text
				response := send(t, executor, request)
				assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_REFUSED, response.GetResult().GetOutcome())
				assert.Equal(t, v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, response.GetResult().GetDiagnostic())
				assert.Equal(t, v1.FailureKind_FAILURE_KIND_CONTENT, response.GetResult().GetFailureKind())
				assert.Empty(t, s.calls)
			})
		})
	}
	for name, text := range map[string]string{
		"tildes inside a line":      "About ~~~ waves",
		"four tildes":               "Hello\n~~~~\nmore",
		"a command inside a line":   "The __PING__ word",
		"underscores before a word": "__init is not one",
	} {
		t.Run(name, func(t *testing.T) {
			each(t, taken, func(t *testing.T, executor integrations.Executor, s *service) {
				request := sendRequest()
				request.Body = text
				assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, send(t, executor, request).GetResult().GetOutcome())
				require.Len(t, s.forms, 1)
				assert.Equal(t, text, s.forms[0].Get("mes"))
			})
		})
	}
}

// callback is a request from SMSC to the account with this secret.
func callback(callbackSecret string, fields url.Values) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: account(map[string]string{"callbackSecret": callbackSecret}), Method: http.MethodPost, Url: "https://example.com/hooks/example",
		Body: []byte(fields.Encode()),
	}
}

// verify gives a callback to the adapter, which asks SMSC nothing about it.
func verify(t *testing.T, executor integrations.Executor, s *service, request *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), request)
	require.NoError(t, err)
	assert.Empty(t, s.calls)
	return response
}

func sha(parts ...string) string {
	sum := sha1.Sum([]byte(strings.Join(parts, ":")))
	return hex.EncodeToString(sum[:])
}

func status(code, errCode string) url.Values {
	fields := url.Values{"id": {"abc"}, "phone": {"12025550101"}, "status": {code}, "type": {"0"}, "sha1": {sha("abc", "12025550101", code, secret)}}
	if errCode != "" {
		fields.Set("err", errCode)
	}
	return fields
}

// call is the confirmation of a number by a call.
func call() url.Values {
	return url.Values{"waitcall": {"1"}, "phone": {"12025550101"}, "ts": {"1"}, "sha1": {sha("12025550101", "1", secret)}}
}

// The hash of a report leaves most of its body out, so the caller holds it to one body. Two equal
// replies share a hash, so a reply is not held.
func TestSignedNonce(t *testing.T) {
	report := status("1", "")
	shouted := status("1", "")
	shouted.Set("sha1", strings.ToUpper(report.Get("sha1")))
	answered := url.Values{
		"id": {"91"}, "phone": {"12025550101"}, "mes": {"STOP"}, "to": {"12025550102"},
		"sha1": {sha("12025550101", "STOP", "12025550102", secret)},
	}
	for name, test := range map[string]struct {
		fields url.Values
		want   string
	}{
		"report":            {report, report.Get("sha1")},
		"in capital digits": {shouted, report.Get("sha1")},
		"call":              {call(), call().Get("sha1")},
		"reply":             {answered, ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, taken, func(t *testing.T, executor integrations.Executor, s *service) {
				response := verify(t, executor, s, callback(secret, test.fields))
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, response.GetOutcome())
				assert.Equal(t, test.want, response.GetSignedNonce())
			})
		})
	}
}

func TestDeliveryStatuses(t *testing.T) {
	const (
		delivered   = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
		undelivered = v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
	)
	for name, test := range map[string]struct {
		status, err string
		want        v1.DeliveryStatus // zero: nothing final
		kind        v1.FailureKind
	}{
		"waiting":                       {"-1", "", 0, 0},
		"passed to the operator":        {"0", "", 0, 0},
		"delivered":                     {"1", "", delivered, 0},
		"a link followed":               {"4", "", delivered, 0},
		"a virtual send":                {"1", "200", undelivered, 0},
		"expired":                       {"3", "", undelivered, 0},
		"no such subscriber":            {"20", "1", undelivered, v1.FailureKind_FAILURE_KIND_DESTINATION},
		"no status of the operator":     {"20", "245", 0, 0},
		"a wrong number":                {"22", "", undelivered, v1.FailureKind_FAILURE_KIND_DESTINATION},
		"forbidden":                     {"23", "", undelivered, 0},
		"forbidden for its text":        {"23", "253", undelivered, v1.FailureKind_FAILURE_KIND_CONTENT},
		"funds":                         {"24", "", undelivered, v1.FailureKind_FAILURE_KIND_QUOTA},
		"an unreachable number by code": {"25", "248", undelivered, v1.FailureKind_FAILURE_KIND_DESTINATION},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, taken, func(t *testing.T, executor integrations.Executor, s *service) {
				response := verify(t, executor, s, callback(secret, status(test.status, test.err)))
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, response.GetOutcome())
				if test.want == 0 {
					assert.Nil(t, response.GetSms())
					return
				}
				assert.Empty(t, cmp.Diff(&v1.SMSEvents{Notices: []*v1.DeliveryNotice{{
					EventId: "abc/" + test.status, MessageId: "abc", Destination: "+12025550101",
					Status: test.want, FailureKind: test.kind, Code: test.err,
				}}}, response.GetSms(), protocmp.Transform()))
			})
		})
	}
}

func TestReplies(t *testing.T) {
	legacy, err := charmap.Windows1251.NewEncoder().String("стоп")
	require.NoError(t, err)
	for name, test := range map[string]struct{ text, want string }{
		"Latin letters":    {"STOP", "STOP"},
		"Cyrillic letters": {"стоп", "стоп"},
		"windows-1251":     {legacy, "стоп"},
	} {
		t.Run(name, func(t *testing.T) {
			sum := md5.Sum([]byte("12025550101:" + test.text + ":12025550102:" + secret))
			fields := url.Values{
				"id": {"91"}, "sms_id": {"abc"}, "phone": {"12025550101"}, "mes": {test.text}, "to": {"12025550102"},
				"md5": {hex.EncodeToString(sum[:])},
			}
			each(t, taken, func(t *testing.T, executor integrations.Executor, s *service) {
				response := verify(t, executor, s, callback(secret, fields))
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, response.GetOutcome())
				assert.Empty(t, cmp.Diff(&v1.SMSEvents{Updates: []*v1.SMSUpdate{{
					EventId: "reply/91", MessageId: "91", Destination: "+12025550101", Text: test.want,
				}}}, response.GetSms(), protocmp.Transform()))
			})
		})
	}
}

func TestCallbackRefusals(t *testing.T) {
	forged := status("1", "")
	forged.Set("phone", "12025550103")
	unsigned := status("1", "")
	unsigned.Del("sha1")
	get := callback(secret, status("1", ""))
	get.Method = http.MethodGet
	broken := callback(secret, nil)
	broken.Body = []byte("%zz")
	const (
		unauthentic = v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
		malformed   = v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	)
	for name, test := range map[string]struct {
		request *v1.VerifyCallbackRequest
		want    v1.CallbackOutcome
	}{
		"forged":        {callback(secret, forged), unauthentic},
		"unsigned":      {callback(secret, unsigned), unauthentic},
		"other account": {callback("another-account-secret", status("1", "")), unauthentic},
		"get":           {get, malformed},
		"not a form":    {broken, malformed},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, taken, func(t *testing.T, executor integrations.Executor, s *service) {
				response := verify(t, executor, s, test.request)
				assert.Equal(t, test.want, response.GetOutcome())
				assert.Nil(t, response.GetSms())
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	// Anyone can make the hash of an empty secret.
	forged := status("1", "")
	forged.Set("sha1", sha("abc", "12025550101", "1", ""))
	for name, credentials := range map[string]map[string]string{"no settings": nil, "an empty secret": {"callbackSecret": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, taken, func(t *testing.T, executor integrations.Executor, s *service) {
				request := callback("", forged)
				request.Account = account(credentials)
				response := verify(t, executor, s, request)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, response.GetOutcome())
				assert.Nil(t, response.GetSms())
			})
		})
	}
}

func TestACallbackAboutNoSMSReportsNothing(t *testing.T) {
	messenger := status("1", "")
	messenger.Set("type", "10")
	for name, fields := range map[string]url.Values{"messenger": messenger, "call": call()} {
		t.Run(name, func(t *testing.T) {
			each(t, taken, func(t *testing.T, executor integrations.Executor, s *service) {
				response := verify(t, executor, s, callback(secret, fields))
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, response.GetOutcome())
				assert.Nil(t, response.GetSms())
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
	failure := func(code int) string { return jsontest.Of(object{"error": "no", "error_code": code}) }
	for name, test := range map[string]struct {
		body    string
		access  v1.CheckState
		issue   v1.IssueKind
		balance *v1.AccountBalance
	}{
		"available": {
			`{"balance":"250.80","currency":"RUR"}`, v1.CheckState_CHECK_STATE_AVAILABLE, 0,
			&v1.AccountBalance{Amount: 250.8, Currency: "RUB"},
		},
		"wrong key":  {failure(2), v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, nil},
		"parameters": {failure(1), v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, nil},
		"rate limit": {failure(9), v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_THROTTLED, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(http.StatusOK, test.body), func(t *testing.T, executor integrations.Executor, s *service) {
				report := check(t, executor, account(map[string]string{"apiKey": apiKey}))
				assert.Equal(t, test.access, report.GetAccess())
				assert.Equal(t, test.issue, report.GetIssue().GetKind())
				assert.Empty(t, cmp.Diff(test.balance, report.GetAccountBalance(), protocmp.Transform()))
				assert.Equal(t, []string{balanceCall}, s.calls)
				assert.Equal(t, []url.Values{{"apikey": {apiKey}, "cur": {"1"}, "fmt": {"3"}, "charset": {"utf-8"}}}, s.forms)
			})
		})
	}
}

// An account saved in each settings version the adapter reads passes its check, sends and takes its callbacks.
func TestSavedSettingsVersions(t *testing.T) {
	s := &service{answer: fixed(http.StatusOK, `{"balance":"1","currency":"RUR","id":17,"cnt":1}`)}
	integrationstest.SettingsVersions(t, registry(t, s), smsc.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			s.calls, s.forms = nil, nil
			saved := account(example.Account)
			saved.SettingsVersion = version
			fields := status("1", "")
			fields.Set("sha1", sha("abc", "12025550101", "1", example.Account["callbackSecret"]))
			request := callback("", fields)
			request.Account = saved
			assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, verify(t, executor, s, request).GetOutcome())

			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, check(t, executor, saved).GetAccess())
			message := sendRequest()
			message.Account, message.Settings = saved, example.Sender
			assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, send(t, executor, message).GetResult().GetOutcome())
			require.Equal(t, []string{balanceCall, sendCall}, s.calls)
			assert.Equal(t, example.Account["apiKey"], s.forms[0].Get("apikey"))
			assert.Equal(t, example.Account["apiKey"], s.forms[1].Get("apikey"))
			assert.Equal(t, example.Sender["from"], s.forms[1].Get("sender"))
		})
}
