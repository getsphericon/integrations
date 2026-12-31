package smsru_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/smsru"
)

const (
	apiID   = "00000000-0000-0000-0000-000000000000"
	message = "000000-10000000"
)

// redirect sends the adapter's requests to the fixture in SMS.ru's place.
type redirect struct{ fixture *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "sms.ru" {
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
	if err := registry.Register(smsru.New(&http.Client{Transport: redirect{address}})); err != nil {
		t.Fatal(err)
	}
	return registry
}

// executors are the adapter embedded and over gRPC, calling the handler in SMS.ru's place.
func executors(t *testing.T, handler http.HandlerFunc) map[string]integrations.Executor {
	t.Helper()
	embedded := registry(t, handler)
	return map[string]integrations.Executor{"embedded": embedded, "remote": integrationstest.Remote(t, embedded)}
}

func credentials() map[string]string { return map[string]string{"apiId": apiID} }

func answer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func number(code int) string {
	return fmt.Sprintf(`{"status":"OK","status_code":100,"sms":{"12025550101":{"status":"ERROR","status_code":%d,"status_text":"12025550101"}}}`, code)
}

func TestSend(t *testing.T) {
	const (
		accepted    = v1.SendOutcome_SEND_OUTCOME_ACCEPTED
		refused     = v1.SendOutcome_SEND_OUTCOME_REFUSED
		unconfirmed = v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED
		ambiguous   = v1.FailureKind_FAILURE_KIND_AMBIGUOUS
	)
	cases := []struct {
		name    string
		status  int
		body    string
		outcome v1.SendOutcome
		kind    v1.FailureKind
		code    int32
	}{
		{"accepted", 200, `{"status":"OK","status_code":100,"sms":{"12025550101":{"status":"OK","status_code":100,"sms_id":"` + message + `"}},"balance":10.5}`, accepted, 0, 0},
		{"wrong key", 200, `{"status":"ERROR","status_code":200}`, refused, v1.FailureKind_FAILURE_KIND_AUTHENTICATION, 200},
		{"funds", 200, number(201), refused, v1.FailureKind_FAILURE_KIND_QUOTA, 201},
		{"number", 200, number(207), refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 207},
		{"own stop list", 200, number(209), refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 209},
		{"provider stop list", 200, number(215), refused, v1.FailureKind_FAILURE_KIND_OPTED_OUT, 215},
		{"content", 200, number(216), refused, v1.FailureKind_FAILURE_KIND_CONTENT, 216},
		{"unavailable", 200, number(220), refused, v1.FailureKind_FAILURE_KIND_THROTTLED, 220},
		{"operator not connected", 200, number(204), refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 204},
		{"sender needed", 200, number(221), refused, v1.FailureKind_FAILURE_KIND_PERMISSION, 221},
		{"account not confirmed", 200, number(302), refused, v1.FailureKind_FAILURE_KIND_PERMISSION, 302},
		{"account daily limit", 200, number(206), refused, v1.FailureKind_FAILURE_KIND_QUOTA, 206},
		{"number daily limit", 200, number(230), refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 230},
		{"same text a minute", 200, number(231), refused, v1.FailureKind_FAILURE_KIND_THROTTLED, 231},
		{"code a short while", 200, number(233), refused, v1.FailureKind_FAILURE_KIND_THROTTLED, 233},
		{"same text a day", 200, number(232), refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 232},
		{"unknown code", 200, number(999), refused, v1.FailureKind_FAILURE_KIND_UNSPECIFIED, 999},
		{"server error", 200, `{"status":"ERROR","status_code":500}`, unconfirmed, ambiguous, 0},
		{"server error of the number", 200, number(500), unconfirmed, ambiguous, 0},
		{"gateway", 502, `no`, unconfirmed, ambiguous, 0},
		{"no id", 200, `{"status":"OK","status_code":100,"sms":{"12025550101":{"status":"OK","status_code":100}}}`, unconfirmed, ambiguous, 0},
		{"no number", 200, `{"status":"OK","status_code":100}`, unconfirmed, ambiguous, 0},
		{"too many requests", 429, ``, refused, v1.FailureKind_FAILURE_KIND_THROTTLED, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
				if err := r.ParseForm(); err != nil || r.Method != http.MethodPost || r.URL.Path != "/sms/send" || r.URL.RawQuery != "" ||
					r.PostForm.Get("api_id") != apiID || r.PostForm.Get("to") != "12025550101" || r.PostForm.Get("msg") != "Example" ||
					r.PostForm.Get("from") != "Example" || r.PostForm.Get("json") != "1" || r.PostForm.Has("test") {
					t.Error("unexpected send request")
				}
				answer(tc.status, tc.body)(w, r)
			}) {
				response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
					Account:  &v1.Account{ProviderId: "smsru", SettingsVersion: 1, Access: integrations.ByCredentials(credentials())},
					Settings: map[string]string{"from": "Example"}, To: "+12025550101", Body: "Example",
					DeliveryCallbackUrl: "https://example.com/hooks/example",
				})
				wantID := ""
				if tc.outcome == accepted {
					wantID = message
				}
				if err != nil || response.GetResult().GetOutcome() != tc.outcome || response.GetResult().GetFailureKind() != tc.kind ||
					response.GetResult().GetErrorCode() != tc.code || response.GetMessageId() != wantID {
					t.Fatalf("%s: unexpected result: %v, %v", mode, response, err)
				}
				if strings.Contains(response.String(), "2025550101") || strings.Contains(response.String(), apiID) {
					t.Fatalf("%s: the result repeats a secret or an address: %v", mode, response)
				}
			}
		})
	}
}

func account(credentials map[string]string) *v1.Account {
	return &v1.Account{ProviderId: "smsru", SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}
}

func TestSendRefusesBadInputWithoutARequest(t *testing.T) {
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }) {
		for name, req := range map[string]*v1.SendSMSRequest{
			"no key":    {Account: account(nil), Settings: map[string]string{"from": "Example"}, To: "+12025550101", Body: "Example"},
			"no sender": {Account: account(credentials()), To: "+12025550101", Body: "Example"},
			"number":    {Account: account(credentials()), Settings: map[string]string{"from": "Example"}, To: "+1,+2", Body: "Example"},
			"no text":   {Account: account(credentials()), Settings: map[string]string{"from": "Example"}, To: "+12025550101"},
		} {
			response, err := executor.SendSMS(t.Context(), req)
			if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED ||
				response.GetResult().GetFailureKind() != v1.FailureKind_FAILURE_KIND_VALIDATION {
				t.Fatalf("%s %s: unexpected result: %v, %v", mode, name, response, err)
			}
		}
	}
}

func callback(entries ...string) *v1.VerifyCallbackRequest {
	form := url.Values{}
	for i, entry := range entries {
		form.Set("data["+strconv.Itoa(i)+"]", entry)
	}
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: "smsru", SettingsVersion: 1, Access: integrations.ByCredentials(credentials())}, Method: http.MethodPost, Url: "https://example.com/hooks/example",
		Body: []byte(form.Encode()),
	}
}

func TestCallbackReadsTheStatusesBack(t *testing.T) {
	for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil || r.URL.Path != "/sms/status" || r.PostForm.Get("api_id") != apiID ||
			r.PostForm.Get("sms_id") != "1-1,1-2,1-3,1-4" {
			t.Errorf("unexpected status request: %s", r.PostForm.Get("sms_id"))
		}
		// 1-3 was claimed delivered and is not the account's; 1-4 is still on its way.
		_, _ = io.WriteString(w, `{"status":"OK","status_code":100,"sms":{
			"1-1":{"status":"OK","status_code":103},"1-2":{"status":"OK","status_code":150},
			"1-3":{"status":"ERROR","status_code":-1},"1-4":{"status":"OK","status_code":102}}}`)
	}) {
		// The callback's own status of 1-2 is not what is reported.
		response, err := executor.VerifyCallback(t.Context(), callback(
			"sms_status\n1-1\n103\n1700000000", "sms_status\n1-2\n103", "sms_status\n1-3\n103", "sms_status\n1-4\n104",
			"sms_status\n1-5\n102", "other_event\n1-6\n103", "sms_status\n1-1\n103",
		))
		notices := response.GetSms().GetNotices()
		if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED ||
			response.GetAcknowledgement() != nil || len(notices) != 2 {
			t.Fatalf("%s: unexpected result: %v, %v", mode, response, err)
		}
		if notices[0].GetMessageId() != "1-1" || notices[0].GetStatus() != v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED ||
			notices[0].GetEventId() != "1-1/103" || notices[1].GetStatus() != v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED ||
			notices[1].GetFailureKind() != v1.FailureKind_FAILURE_KIND_DESTINATION || notices[1].GetCode() != "150" {
			t.Fatalf("%s: unexpected notices: %v", mode, notices)
		}
	}
}

// A final report is not lost to an account that does not say it yet: without the acknowledgement the
// callback stays unanswered, and what is final is reported all the same.
func TestCallbackIsAcknowledgedOnlyWhenEveryMessageIsSettled(t *testing.T) {
	for name, tc := range map[string]struct {
		second       string
		acknowledged bool
	}{
		"delivered":     {`"1-2":{"status":"OK","status_code":103}`, true},
		"not found":     {`"1-2":{"status":"ERROR","status_code":-1}`, true},
		"still sending": {`"1-2":{"status":"OK","status_code":102}`, false},
		"its own error": {`"1-2":{"status":"ERROR","status_code":500}`, false},
		"left out":      {`"1-3":{"status":"OK","status_code":103}`, false},
	} {
		body := `{"status":"OK","status_code":100,"sms":{"1-1":{"status":"OK","status_code":103},` + tc.second + `}}`
		for mode, executor := range executors(t, answer(200, body)) {
			response, err := executor.VerifyCallback(t.Context(),
				callback("sms_status\n1-1\n103", "sms_status\n1-2\n104"))
			want := ""
			if tc.acknowledged {
				want = "100"
			}
			if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED ||
				string(response.GetAcknowledgement().GetBody()) != want || len(response.GetSms().GetNotices()) == 0 {
				t.Fatalf("%s %s: unexpected result: %v, %v", mode, name, response, err)
			}
		}
	}
}

func TestSenderIsAtMostElevenCharacters(t *testing.T) {
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }) {
		response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
			Account:  &v1.Account{ProviderId: "smsru", SettingsVersion: 1, Access: integrations.ByCredentials(credentials())},
			Settings: map[string]string{"from": "TwelveLetter"}, To: "+12025550101", Body: "Example",
		})
		if err != nil || response.GetResult().GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS {
			t.Fatalf("%s: unexpected result: %v, %v", mode, response, err)
		}
	}
	schema := smsru.New(nil).Manifest.GetUseSchemasJson()[v1.Capability_CAPABILITY_SMS_SEND.String()]
	if strings.Contains(schema, "15") || !strings.Contains(schema, `"maxLength": 11`) {
		t.Fatalf("the schema allows a longer sender: %s", schema)
	}
}

func TestCallbackReadsMoreThanOneBatch(t *testing.T) {
	var entries []string
	for i := range 250 {
		entries = append(entries, fmt.Sprintf("sms_status\n1-%d\n103", i))
	}
	for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
		ids := strings.Split(r.PostFormValue("sms_id"), ",")
		if len(ids) > 100 {
			t.Errorf("%d ids in one request", len(ids))
		}
		for i, id := range ids {
			ids[i] = `"` + id + `":{"status":"OK","status_code":103}`
		}
		_, _ = io.WriteString(w, `{"status":"OK","status_code":100,"sms":{`+strings.Join(ids, ",")+`}}`)
	}) {
		response, err := executor.VerifyCallback(t.Context(), callback(entries...))
		if err != nil || len(response.GetSms().GetNotices()) != 250 {
			t.Fatalf("%s: %d notices, %v", mode, len(response.GetSms().GetNotices()), err)
		}
	}
}

func TestCallbackIsNotAcknowledgedWithoutTheStatuses(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"revoked key": answer(200, `{"status":"ERROR","status_code":200}`),
		"rate limit":  answer(429, ``),
		"malformed":   answer(200, `no`),
	} {
		for mode, executor := range executors(t, handler) {
			response, err := executor.VerifyCallback(t.Context(), callback("sms_status\n1-1\n103"))
			if err == nil || response.GetAcknowledgement() != nil || strings.Contains(err.Error(), apiID) {
				t.Fatalf("%s %s: unexpected result: %v, %v", mode, name, response, err)
			}
		}
	}
}

func TestCallbackRefusals(t *testing.T) {
	noKey := callback("sms_status\n1-1\n103")
	noKey.Account.Access = integrations.ByCredentials(nil)
	empty := callback()
	get := callback("sms_status\n1-1\n103")
	get.Method = http.MethodGet
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }) {
		for name, tc := range map[string]struct {
			req     *v1.VerifyCallbackRequest
			outcome v1.CallbackOutcome
		}{
			"no key":   {noKey, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"no data":  {empty, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
			"get":      {get, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
			"progress": {callback("sms_status\n1-1\n101"), v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED},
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
		"available":   {200, `{"status":"OK","status_code":100,"balance":4762.58}`, v1.CheckState_CHECK_STATE_AVAILABLE, 0},
		"wrong key":   {200, `{"status":"ERROR","status_code":301}`, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"unconfirmed": {200, `{"status":"ERROR","status_code":302}`, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"refused":     {200, `{"status":"ERROR","status_code":210}`, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED},
		"rate limit":  {429, ``, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"failure":     {200, `{"status":"ERROR","status_code":500}`, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/my/balance" || r.PostFormValue("api_id") != apiID {
				t.Error("unexpected check request")
			}
			answer(tc.status, tc.body)(w, r)
		}) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: "smsru", SettingsVersion: 1, Access: integrations.ByCredentials(credentials())},
			})
			if err != nil || report.GetAccess() != tc.access || report.GetIssue().GetKind() != tc.issue ||
				(tc.issue == 0 && report.GetAccountBalance().GetAmount() != 4762.58) {
				t.Fatalf("%s %s: unexpected report: %v, %v", mode, name, report, err)
			}
		}
	}
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	saved := registry(t, answer(200, `{"status":"OK","status_code":100,"balance":1}`))
	integrationstest.SettingsVersions(t, saved, "smsru",
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: "smsru", SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}
