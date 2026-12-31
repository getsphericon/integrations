package smsc_test

import (
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/smsc"
	"golang.org/x/text/encoding/charmap"
)

const (
	apiKey = "example-key"
	secret = "example-callback-secret"
)

var randomID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// redirect sends the adapter's requests to the fixture in SMSC's place.
type redirect struct{ fixture *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "smsc.ru" {
		return nil, fmt.Errorf("unexpected address %s", req.URL.Host)
	}
	clone := req.Clone(req.Context())
	clone.URL.Scheme, clone.URL.Host = r.fixture.Scheme, r.fixture.Host
	return http.DefaultTransport.RoundTrip(clone)
}

func registry(t *testing.T, handler http.HandlerFunc) *executor.Registry {
	t.Helper()
	fixture := httptest.NewServer(handler)
	t.Cleanup(fixture.Close)
	address, err := url.Parse(fixture.URL)
	if err != nil {
		t.Fatal(err)
	}
	registry := executor.NewRegistry()
	if err := registry.Register(smsc.New(&http.Client{Transport: redirect{address}})); err != nil {
		t.Fatal(err)
	}
	return registry
}

// executors are the adapter embedded and over gRPC, calling the handler in SMSC's place.
func executors(t *testing.T, handler http.HandlerFunc) map[string]integrations.Executor {
	t.Helper()
	embedded := registry(t, handler)
	return map[string]integrations.Executor{"embedded": embedded, "remote": integrationstest.Remote(t, embedded)}
}

func answer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func sendRequest() *v1.SendSMSRequest {
	return &v1.SendSMSRequest{
		Account:  &v1.Account{ProviderId: "smsc", SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"apiKey": apiKey})},
		Settings: map[string]string{"from": "Example"}, To: "+12025550101", Body: "Example",
		DeliveryCallbackUrl: "https://example.com/hooks/example",
	}
}

func TestSendGivesEachMessageItsOwnID(t *testing.T) {
	ids := map[string]bool{}
	for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil || r.Method != http.MethodPost || r.URL.Path != "/sys/send.php" || r.URL.RawQuery != "" ||
			r.PostForm.Get("apikey") != apiKey || r.PostForm.Get("phones") != "+12025550101" || r.PostForm.Get("mes") != "Example" ||
			r.PostForm.Get("sender") != "Example" || r.PostForm.Get("fmt") != "3" || r.PostForm.Get("charset") != "utf-8" ||
			!randomID.MatchString(r.PostForm.Get("id")) {
			t.Error("unexpected send request")
		}
		_, _ = fmt.Fprintf(w, `{"id":%q,"cnt":1}`, r.PostForm.Get("id"))
	}) {
		for range 2 {
			response, err := executor.SendSMS(t.Context(), sendRequest())
			if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED || !randomID.MatchString(response.GetMessageId()) ||
				ids[response.GetMessageId()] {
				t.Fatalf("%s: unexpected result: %v, %v", mode, response, err)
			}
			ids[response.GetMessageId()] = true
		}
	}
}

func TestSendOutcomes(t *testing.T) {
	const (
		accepted    = v1.SendOutcome_SEND_OUTCOME_ACCEPTED
		refused     = v1.SendOutcome_SEND_OUTCOME_REFUSED
		unconfirmed = v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED
		ambiguous   = v1.FailureKind_FAILURE_KIND_AMBIGUOUS
	)
	failure := func(code int) string {
		return fmt.Sprintf(`{"error":"message to 12025550101","error_code":%d,"id":17}`, code)
	}
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		outcome v1.SendOutcome
		kind    v1.FailureKind
		code    int32
		id      string
	}{
		{"numeric id", 200, `{"id":17,"cnt":2}`, accepted, 0, 0, "17"},
		{"parameters", 200, failure(1), refused, v1.FailureKind_FAILURE_KIND_VALIDATION, 1, ""},
		{"wrong key", 200, failure(2), refused, v1.FailureKind_FAILURE_KIND_AUTHENTICATION, 2, ""},
		{"funds", 200, failure(3), refused, v1.FailureKind_FAILURE_KIND_QUOTA, 3, ""},
		{"blocked address", 200, failure(4), refused, v1.FailureKind_FAILURE_KIND_THROTTLED, 4, ""},
		{"forbidden", 200, failure(6), refused, v1.FailureKind_FAILURE_KIND_UNSPECIFIED, 6, ""},
		{"number", 200, failure(7), refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 7, ""},
		{"duplicate", 200, failure(9), refused, v1.FailureKind_FAILURE_KIND_THROTTLED, 9, ""},
		{"rate limit", 429, ``, refused, v1.FailureKind_FAILURE_KIND_THROTTLED, 0, ""},
		{"gateway", 502, ``, unconfirmed, ambiguous, 0, ""},
		{"nothing sent", 200, `{"id":17,"cnt":0}`, unconfirmed, ambiguous, 0, ""},
		{"no id", 200, `{"cnt":1}`, unconfirmed, ambiguous, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for mode, executor := range executors(t, answer(tc.status, tc.body)) {
				response, err := executor.SendSMS(t.Context(), sendRequest())
				if err != nil || response.GetResult().GetOutcome() != tc.outcome || response.GetResult().GetFailureKind() != tc.kind ||
					response.GetResult().GetErrorCode() != tc.code || response.GetMessageId() != tc.id || strings.Contains(response.String(), "2025550101") {
					t.Fatalf("%s: unexpected result: %v, %v", mode, response, err)
				}
			}
		})
	}
}

func TestSendRefusesBadInputWithoutARequest(t *testing.T) {
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }) {
		for name, change := range map[string]func(*v1.SendSMSRequest){
			"no key":    func(r *v1.SendSMSRequest) { r.Account.Access = integrations.ByCredentials(nil) },
			"no sender": func(r *v1.SendSMSRequest) { r.Settings = nil },
			"a list":    func(r *v1.SendSMSRequest) { r.To = "+12025550101,+12025550103" },
			"long text": func(r *v1.SendSMSRequest) { r.Body = strings.Repeat("a", 1001) },
		} {
			req := sendRequest()
			change(req)
			response, err := executor.SendSMS(t.Context(), req)
			if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED {
				t.Fatalf("%s %s: unexpected result: %v, %v", mode, name, response, err)
			}
		}
	}
}

func TestSendRefusesTextSMSCReadsAsACommand(t *testing.T) {
	for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"id":17,"cnt":1}`)
	}) {
		for _, body := range []string{
			"Hello\n~~~\nnot sent", "Hello\r\n~~~\r\nnot sent", "~~~\nnot sent", "Hello\n~~~",
			"__CALL__: Hello", "__VIBER__: Hello", "__SOC__: Hello", "__MAIL__: Hello", "__BOT__: Hello",
			"__PING__", "__HLR__", "__auth__", " \r\n__ping__",
		} {
			req := sendRequest()
			req.Body = body
			response, err := executor.SendSMS(t.Context(), req)
			if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED ||
				response.GetResult().GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE ||
				response.GetResult().GetFailureKind() != v1.FailureKind_FAILURE_KIND_CONTENT {
				t.Fatalf("%s %q: unexpected result: %v, %v", mode, body, response, err)
			}
		}
		for _, body := range []string{"About ~~~ waves", "Hello\n~~~~\nmore", "The __PING__ word", "__init is not one"} {
			req := sendRequest()
			req.Body = body
			response, err := executor.SendSMS(t.Context(), req)
			if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
				t.Fatalf("%s %q: unexpected result: %v, %v", mode, body, response, err)
			}
		}
	}
}

// The hash of a report leaves most of its body out, so the caller holds it to one body. Two equal
// replies share a hash, so a reply is not held.
func TestSignedNonce(t *testing.T) {
	report := status("1", "")
	shouted := status("1", "")
	shouted.Set("sha1", strings.ToUpper(report.Get("sha1")))
	call := url.Values{"waitcall": {"1"}, "phone": {"12025550101"}, "ts": {"1"}, "sha1": {sha("12025550101", "1")}}
	reply := url.Values{"id": {"91"}, "phone": {"12025550101"}, "mes": {"STOP"}, "to": {"12025550102"},
		"sha1": {sha("12025550101", "STOP", "12025550102")}}
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) {}) {
		for name, tc := range map[string]struct {
			fields url.Values
			want   string
		}{
			"report":            {report, report.Get("sha1")},
			"in capital digits": {shouted, report.Get("sha1")},
			"call":              {call, call.Get("sha1")},
			"reply":             {reply, ""},
		} {
			response, err := executor.VerifyCallback(t.Context(), callback(tc.fields))
			if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || response.GetSignedNonce() != tc.want {
				t.Fatalf("%s %s: unexpected result: %v, %v", mode, name, response, err)
			}
		}
	}
}

func callback(fields url.Values) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: "smsc", SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"callbackSecret": secret})}, Method: http.MethodPost, Url: "https://example.com/hooks/example",
		Body: []byte(fields.Encode()),
	}
}

func sha(parts ...string) string {
	sum := sha1.Sum([]byte(strings.Join(append(parts, secret), ":")))
	return hex.EncodeToString(sum[:])
}

func status(code, errCode string) url.Values {
	fields := url.Values{"id": {"abc"}, "phone": {"12025550101"}, "status": {code}, "type": {"0"}, "sha1": {sha("abc", "12025550101", code)}}
	if errCode != "" {
		fields.Set("err", errCode)
	}
	return fields
}

func TestDeliveryStatuses(t *testing.T) {
	const (
		delivered   = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
		undelivered = v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
	)
	executors := executors(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") })
	for _, tc := range []struct {
		status, err string
		want        v1.DeliveryStatus
		kind        v1.FailureKind
	}{
		{"-1", "", 0, 0},
		{"0", "", 0, 0},
		{"1", "", delivered, 0},
		{"4", "", delivered, 0},
		{"1", "200", undelivered, 0},
		{"3", "", undelivered, 0},
		{"20", "1", undelivered, v1.FailureKind_FAILURE_KIND_DESTINATION},
		{"20", "245", 0, 0},
		{"22", "", undelivered, v1.FailureKind_FAILURE_KIND_DESTINATION},
		{"23", "", undelivered, 0},
		{"23", "253", undelivered, v1.FailureKind_FAILURE_KIND_CONTENT},
		{"24", "", undelivered, v1.FailureKind_FAILURE_KIND_QUOTA},
		{"25", "248", undelivered, v1.FailureKind_FAILURE_KIND_DESTINATION},
	} {
		for mode, executor := range executors {
			response, err := executor.VerifyCallback(t.Context(), callback(status(tc.status, tc.err)))
			notices := response.GetSms().GetNotices()
			if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED {
				t.Fatalf("%s %v: %v, %v", mode, tc, response, err)
			}
			if tc.want == 0 {
				if len(notices) != 0 {
					t.Fatalf("%s %v: unexpected notice %v", mode, tc, notices)
				}
				continue
			}
			if len(notices) != 1 || notices[0].GetStatus() != tc.want || notices[0].GetFailureKind() != tc.kind ||
				notices[0].GetMessageId() != "abc" || notices[0].GetEventId() != "abc/"+tc.status ||
				notices[0].GetDestination() != "+12025550101" || notices[0].GetCode() != tc.err {
				t.Fatalf("%s %v: unexpected notices %v", mode, tc, notices)
			}
		}
	}
}

func TestReplies(t *testing.T) {
	signed := func(text string) url.Values {
		sum := md5.Sum([]byte("12025550101:" + text + ":12025550102:" + secret))
		return url.Values{"id": {"91"}, "sms_id": {"abc"}, "phone": {"12025550101"}, "mes": {text}, "to": {"12025550102"}, "md5": {hex.EncodeToString(sum[:])}}
	}
	legacy, err := charmap.Windows1251.NewEncoder().String("стоп")
	if err != nil {
		t.Fatal(err)
	}
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) {}) {
		for text, want := range map[string]string{"STOP": "STOP", "стоп": "стоп", legacy: "стоп"} {
			response, err := executor.VerifyCallback(t.Context(), callback(signed(text)))
			updates := response.GetSms().GetUpdates()
			if err != nil || len(updates) != 1 || updates[0].GetText() != want || updates[0].GetMessageId() != "91" ||
				updates[0].GetEventId() != "reply/91" || updates[0].GetDestination() != "+12025550101" || updates[0].GetOptedOut() {
				t.Fatalf("%s: unexpected result: %v, %v", mode, response, err)
			}
		}
	}
}

func TestCallbackRefusals(t *testing.T) {
	forged := status("1", "")
	forged.Set("phone", "12025550103")
	unsigned := status("1", "")
	unsigned.Del("sha1")
	other := callback(status("1", ""))
	other.Account.Access = integrations.ByCredentials(map[string]string{"callbackSecret": "another-account-secret"})
	none := callback(status("1", ""))
	none.Account.Access = integrations.ByCredentials(nil)
	get := callback(status("1", ""))
	get.Method = http.MethodGet
	messenger := status("1", "")
	messenger.Set("type", "10")
	const (
		unauthentic = v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
		malformed   = v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
		verified    = v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
	)
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) {}) {
		for name, tc := range map[string]struct {
			req     *v1.VerifyCallbackRequest
			outcome v1.CallbackOutcome
		}{
			"forged":        {callback(forged), unauthentic},
			"unsigned":      {callback(unsigned), unauthentic},
			"other account": {other, unauthentic},
			"no secret":     {none, unauthentic},
			"get":           {get, malformed},
			"not a form":    {&v1.VerifyCallbackRequest{Account: &v1.Account{ProviderId: "smsc", SettingsVersion: 1}, Method: http.MethodPost, Body: []byte("%zz")}, malformed},
			"messenger":     {callback(messenger), verified},
			"call":          {callback(url.Values{"waitcall": {"1"}, "phone": {"12025550101"}, "ts": {"1"}, "sha1": {sha("12025550101", "1")}}), verified},
		} {
			response, err := executor.VerifyCallback(t.Context(), tc.req)
			if err != nil || response.GetOutcome() != tc.outcome || response.GetSms() != nil {
				t.Fatalf("%s %s: unexpected result: %v, %v", mode, name, response, err)
			}
		}
	}
}

func TestCheckConnection(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		access v1.CheckState
		issue  v1.IssueKind
	}{
		"available":  {200, `{"balance":"250.80","currency":"RUR"}`, v1.CheckState_CHECK_STATE_AVAILABLE, 0},
		"wrong key":  {200, `{"error":"no","error_code":2}`, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"parameters": {200, `{"error":"no","error_code":1}`, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED},
		"rate limit": {200, `{"error":"no","error_code":9}`, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/sys/balance.php" || r.PostFormValue("apikey") != apiKey || r.PostFormValue("cur") != "1" {
				t.Error("unexpected check request")
			}
			answer(tc.status, tc.body)(w, r)
		}) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: "smsc", SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"apiKey": apiKey})},
			})
			if err != nil || report.GetAccess() != tc.access || report.GetIssue().GetKind() != tc.issue ||
				(tc.issue == 0 && (report.GetAccountBalance().GetAmount() != 250.8 || report.GetAccountBalance().GetCurrency() != "RUB")) {
				t.Fatalf("%s %s: unexpected report: %v, %v", mode, name, report, err)
			}
		}
	}
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	saved := registry(t, answer(200, `{"balance":"1","currency":"RUR"}`))
	integrationstest.SettingsVersions(t, saved, "smsc",
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: "smsc", SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}
