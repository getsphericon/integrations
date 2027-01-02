package exchange_test

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/jsontest"
)

func serve(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server.URL
}

func do(t *testing.T, address string, output any, options ...exchange.Option) exchange.Answer {
	t.Helper()
	service := exchange.New(nil, options...)
	answer, err := service.Do(service.Request(t.Context()), http.MethodGet, address, output)
	if err != nil {
		t.Fatal(err)
	}
	return answer
}

func status(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}
}

// cut promises more than it sends.
func cut(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, `{"id":"1"}`)
	}
}

// lost takes the request and closes the connection.
func lost(w http.ResponseWriter, _ *http.Request) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

const large = `{"id":"0123456789"}`

func TestWhatAnAnswerMeans(t *testing.T) {
	const (
		done      = v1.IssueKind_ISSUE_KIND_UNSPECIFIED
		refused   = v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED
		later     = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
		badKey    = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
		denied    = v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
		throttled = v1.IssueKind_ISSUE_KIND_THROTTLED
		setup     = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	)
	tiny := exchange.Limit(int64(len(large)) - 1)
	for name, tc := range map[string]struct {
		handler http.HandlerFunc
		options []exchange.Option
		want    v1.IssueKind
	}{
		"success": {status(200, `{"id":"1"}`), nil, done},
		"created": {status(201, `{"id":"1"}`), nil, done},
		"over the limit, explained": {
			status(200, large), []exchange.Option{tiny, exchange.Explain(func(exchange.Answer) *v1.Issue {
				return &v1.Issue{Kind: later}
			})}, refused,
		},
		"byte order mark":         {status(200, "\xef\xbb\xbf{\"id\":\"1\"}"), nil, done},
		"exactly the limit":       {status(200, large), []exchange.Option{exchange.Limit(int64(len(large)))}, done},
		"over the limit":          {status(200, large), []exchange.Option{tiny}, refused},
		"refusal over the limit":  {status(401, large), []exchange.Option{tiny}, badKey},
		"not JSON":                {status(200, `<html>`), nil, later},
		"empty":                   {status(200, ``), nil, later},
		"cut off":                 {cut(200), nil, later},
		"refusal cut off":         {cut(403), nil, denied},
		"no answer":               {lost, nil, later},
		"redirect":                {status(302, ``), nil, refused},
		"redirect of an entered":  {status(302, ``), []exchange.Option{exchange.EnteredAddress()}, setup},
		"bad request":             {status(400, `{}`), nil, refused},
		"refused credentials":     {status(401, `{}`), nil, badKey},
		"unpaid":                  {status(402, `{}`), nil, setup},
		"no permission":           {status(403, `{}`), nil, denied},
		"not found":               {status(404, `{}`), nil, refused},
		"timed out at the server": {status(408, `{}`), nil, later},
		"unknown refusal":         {status(418, `<html>`), nil, refused},
		"throttled":               {status(429, `{}`), nil, throttled},
		"server failure":          {status(500, `{}`), nil, later},
		"unknown status":          {status(600, `{}`), nil, later},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			address := serve(t, func(w http.ResponseWriter, r *http.Request) { calls++; tc.handler(w, r) })
			var output struct{ ID string }
			answer := do(t, address, &output, tc.options...)
			if answer.Issue.GetKind() != tc.want || (answer.Issue == nil) != (tc.want == done) {
				t.Errorf("want %v, got %v", tc.want, answer.Issue)
			}
			if tc.want == done && output.ID == "" {
				t.Error("a successful answer was not decoded")
			}
			if calls != 1 {
				t.Errorf("made %d requests", calls)
			}
		})
	}
}

func TestACompressedAnswerIsLimitedByItsRealSize(t *testing.T) {
	address := serve(t, func(w http.ResponseWriter, r *http.Request) {
		// Resty cannot read the deflate that servers send.
		if offered := r.Header.Get("Accept-Encoding"); offered != "gzip" {
			t.Errorf("Accept-Encoding = %q", offered)
		}
		w.Header().Set("Content-Encoding", "gzip")
		zipped := gzip.NewWriter(w)
		_, _ = io.WriteString(zipped, jsontest.Of(map[string]string{"id": strings.Repeat("1", 10_000)}))
		_ = zipped.Close()
	})
	var output struct{ ID string }
	if answer := do(t, address, &output); answer.Issue != nil || len(output.ID) != 10_000 {
		t.Fatalf("answer = %v", answer.Issue)
	}
	if answer := do(t, address, &output, exchange.Limit(5000)); answer.Issue.GetKind() != v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED {
		t.Fatalf("answer = %v", answer.Issue)
	}
}

func TestTheServicesOwnReasonComesFirst(t *testing.T) {
	setup := v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	explain := exchange.Explain(func(answer exchange.Answer) *v1.Issue {
		var refusal struct{ Why string }
		if json.Unmarshal(answer.Body, &refusal) == nil && refusal.Why == "moved" {
			return &v1.Issue{Kind: setup, ErrorCode: 7}
		}
		return nil
	})
	for body, want := range map[string]v1.IssueKind{`{"why":"moved"}`: setup, `{}`: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED} {
		address := serve(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, body)
		})
		if got := do(t, address, nil, explain).Issue; got.GetKind() != want || got.GetRetryAfter().GetSeconds() != 30 {
			t.Errorf("%s: want %v in 30 s, got %v", body, want, got)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	for value, want := range map[string]time.Duration{
		"":                     0,
		"120":                  2 * time.Minute,
		"0":                    0,
		"-5":                   0,
		"99999999999999999999": 0,
		"soon":                 0,
		time.Now().Add(time.Hour).UTC().Format(http.TimeFormat):  time.Hour,
		time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat): 0,
	} {
		address := serve(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", value)
			w.WriteHeader(http.StatusTooManyRequests)
		})
		answer := do(t, address, nil)
		got := answer.Issue.GetRetryAfter()
		if (got == nil) != (want == 0) || (got.AsDuration()-want).Abs() > time.Minute {
			t.Errorf("%q: want %v, got %v", value, want, got)
		}
		if sent := answer.Failure().GetRetryAfter(); (sent == nil) != (want == 0) {
			t.Errorf("%q: the send waits %v", value, sent)
		}
	}
}

func TestWhetherAMessageWasTaken(t *testing.T) {
	const refused, unconfirmed = v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED
	const ambiguous = v1.FailureKind_FAILURE_KIND_AMBIGUOUS
	const rejected, unexpected = v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS
	for name, tc := range map[string]struct {
		handler    http.HandlerFunc
		outcome    v1.SendOutcome
		diagnostic v1.Diagnostic
		kind       v1.FailureKind
	}{
		"unreadable success": {status(200, `<html>`), unconfirmed, v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE, ambiguous},
		"success cut off":    {cut(202), unconfirmed, v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE, ambiguous},
		"no answer":          {lost, unconfirmed, v1.Diagnostic_DIAGNOSTIC_PROVIDER_TRANSPORT, ambiguous},
		"redirect":           {status(307, ``), unconfirmed, unexpected, ambiguous},
		"timeout":            {status(408, `{}`), unconfirmed, unexpected, ambiguous},
		"conflict":           {status(409, `{}`), unconfirmed, unexpected, ambiguous},
		"canceled":           {status(499, `{}`), unconfirmed, unexpected, ambiguous},
		"server failure":     {status(503, `{}`), unconfirmed, unexpected, ambiguous},
		"bad request":        {status(400, `{}`), refused, rejected, v1.FailureKind_FAILURE_KIND_VALIDATION},
		"bad values":         {status(422, `{}`), refused, rejected, v1.FailureKind_FAILURE_KIND_VALIDATION},
		"bad key":            {status(401, `{}`), refused, v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
		"no money":           {status(402, `{}`), refused, v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, v1.FailureKind_FAILURE_KIND_QUOTA},
		"no permission":      {status(403, `{}`), refused, v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, v1.FailureKind_FAILURE_KIND_PERMISSION},
		"throttled":          {status(429, `{}`), refused, v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED},
		"another refusal":    {status(418, `{}`), refused, rejected, v1.FailureKind_FAILURE_KIND_UNSPECIFIED},
	} {
		t.Run(name, func(t *testing.T) {
			answer := do(t, serve(t, tc.handler), new(struct{}))
			got := answer.Failure()
			if got.GetOutcome() != tc.outcome || got.GetDiagnostic() != tc.diagnostic || got.GetFailureKind() != tc.kind {
				t.Errorf("got %v", got)
			}
			if answer.Refused() != (tc.outcome == refused) {
				t.Errorf("refused = %v", answer.Refused())
			}
		})
	}
}

// A message that found no connection was not taken, so the caller may send it later.
func TestARequestThatFoundNoConnectionIsRefused(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := "http://" + listener.Addr().String()
	_ = listener.Close()
	untrusted := httptest.NewTLSServer(status(200, `{}`))
	// The refused handshake is the test's own.
	untrusted.Config.ErrorLog = log.New(io.Discard, "", 0)
	t.Cleanup(untrusted.Close)
	for name, address := range map[string]string{"nobody listens": address, "untrusted certificate": untrusted.URL} {
		answer := do(t, address, nil)
		failure := answer.Failure()
		if answer.Issue.GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE ||
			failure.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED || failure.GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE {
			t.Errorf("%s: %v, %v", name, answer.Issue, failure)
		}
	}
}

func TestOnlyTheCallersOwnFailureIsAnError(t *testing.T) {
	service := exchange.New(nil)
	hang := serve(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := service.Do(service.Request(ctx), http.MethodGet, hang, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v", err)
	}
	const secret = "private-key"
	address := "https://example.com/%zz?key=" + secret
	if _, err := service.Do(service.Request(t.Context()), http.MethodGet, address, nil); err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("address: error = %v", err)
	}
	request := service.Request(t.Context()).SetBody(map[string]any{secret: func() {}})
	if _, err := service.Do(request, http.MethodPost, hang, nil); err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("body: error = %v", err)
	}
}

func TestAPageIsNoAnswerToARead(t *testing.T) {
	if answer := do(t, serve(t, status(200, "<html>")), nil); answer.Issue.GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
		t.Errorf("answer = %v", answer.Issue)
	}
}

func TestAnAnswerWithNoContent(t *testing.T) {
	output := []string{"kept"}
	nothing := serve(t, status(http.StatusNoContent, ""))
	if answer := do(t, nothing, &output, exchange.NoContent()); answer.Issue != nil || len(output) != 1 {
		t.Errorf("answer = %v, output = %v", answer.Issue, output)
	}
	service := exchange.New(nil)
	if answer, err := service.Do(service.Request(t.Context()), http.MethodPut, nothing, nil); err != nil || answer.Issue != nil {
		t.Errorf("a change: %v, %v", answer.Issue, err)
	}
	// It would pass for an empty list.
	if answer := do(t, nothing, &output); answer.Issue.GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
		t.Errorf("another service: %v", answer.Issue)
	}
}

func TestADeleteCarriesItsBody(t *testing.T) {
	address := serve(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !maps.Equal(body, map[string]string{"id": "1"}) {
			t.Errorf("body = %q, %v", body, err)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	service := exchange.New(nil)
	request := service.Request(t.Context()).SetBody(map[string]string{"id": "1"})
	if answer, err := service.Do(request, http.MethodDelete, address, nil); err != nil || answer.Issue != nil {
		t.Fatalf("answer = %v, %v", answer.Issue, err)
	}
}

func TestAnAnswerWithoutItsListIsNoAnswer(t *testing.T) {
	type record struct {
		ID string `json:"id" exchange:"required"`
	}
	type page struct {
		Items []record `json:"items" exchange:"required"`
		Next  string   `json:"next"`
	}
	type wrapped struct {
		Data struct {
			Page *page `json:"page"`
		} `json:"data"`
	}
	for name, tc := range map[string]struct {
		body   string
		output any
		read   bool
	}{
		"the list":                      {`{"items":[{"id":"1"}]}`, &page{}, true},
		"an empty list":                 {`{"items":[]}`, &page{}, true},
		"no list":                       {`{}`, &page{}, false},
		"a null list":                   {`{"items":null,"next":"2"}`, &page{}, false},
		"no list within":                {`{"data":{"page":{}}}`, &wrapped{}, false},
		"an untagged field that is not": {`{"data":{}}`, &wrapped{}, true},
		"a record that lacks a field":   {`{"items":[{}]}`, &page{}, true},
		"a bare list":                   {`[]`, &[]record{}, true},
		"null for a bare list":          {`null`, &[]record{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			answer := do(t, serve(t, status(http.StatusOK, tc.body)), tc.output)
			want := v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
			if tc.read {
				want = v1.IssueKind_ISSUE_KIND_UNSPECIFIED
			}
			if kind := answer.Issue.GetKind(); kind != want {
				t.Errorf("issue = %v, want %v", kind, want)
			}
		})
	}
}
