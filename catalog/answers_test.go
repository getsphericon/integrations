package catalog_test

import (
	"cmp"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/catalog"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

// serviceAnswer is one answer that any service may give, and what every adapter makes of it.
type serviceAnswer struct {
	status     int
	body       string
	retryAfter string
	want       v1.IssueKind
}

var serviceAnswers = map[string]serviceAnswer{
	// Telegram names the wait in the body.
	"throttle":  {http.StatusTooManyRequests, `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":120}}`, "120", v1.IssueKind_ISSUE_KIND_THROTTLED},
	"outage":    {http.StatusServiceUnavailable, `{}`, "", v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	"a page":    {http.StatusOK, `<!doctype html><title>Sign in</title>`, "", v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	"no fields": {http.StatusOK, `{}`, "", v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
}

// noRequest are the operations that ask the service for nothing, and why.
var noRequest = map[string]string{
	"google-lead-forms check": "it has no API to ask",
	"make check":              "it has no API to ask",
	"n8n check":               "it has no API to ask",
	"pusher-beams check":      "it has no request that only checks",
	"rudderstack check":       "it has no API to ask",
	"segment check":           "it has no API to ask",
	"tilda check":             "it has no API to ask",
	"zapier check":            "it has no API to ask",
}

// notHTTP are the providers that speak another protocol. They are not asked here: they would dial.
var notHTTP = []string{
	"brevo", "mailgun", "mailjet", "postgres", "postmark", "resend", "sendgrid", "smtp", "smtp2go", "socketlabs", "unisender-go",
}

const (
	retailcrmThrottle = "503 is its answer to more than 10 requests a second: https://rest-api-docs.retailcrm.ru/v5/"
	// Only the page of the customers says so. The orders are taken to be alike.
	squareEmpty = "it leaves an empty list out: https://developer.squareup.com/reference/square/customers-api/list-customers"
)

// otherwise are the answers a service means differently, with the documentation that says so.
var otherwise = map[string]struct {
	want v1.IssueKind
	// unsaid is a wait that the adapter cannot tell.
	unsaid bool
	why    string
}{
	"meta check: throttle": {v1.IssueKind_ISSUE_KIND_THROTTLED, true, "the client of Meta's API gives no headers of an answer, and Meta documents no Retry-After: " +
		"https://developers.facebook.com/docs/graph-api/overview/rate-limiting"},
	"retailcrm check: outage":             {v1.IssueKind_ISSUE_KIND_THROTTLED, false, retailcrmThrottle},
	"retailcrm resources: outage":         {v1.IssueKind_ISSUE_KIND_THROTTLED, false, retailcrmThrottle},
	"retailcrm customers: outage":         {v1.IssueKind_ISSUE_KIND_THROTTLED, false, retailcrmThrottle},
	"retailcrm customers changes: outage": {v1.IssueKind_ISSUE_KIND_THROTTLED, false, retailcrmThrottle},
	"retailcrm orders: outage":            {v1.IssueKind_ISSUE_KIND_THROTTLED, false, retailcrmThrottle},
	"retailcrm orders changes: outage":    {v1.IssueKind_ISSUE_KIND_THROTTLED, false, retailcrmThrottle},
	"square resources: no fields":         {v1.IssueKind_ISSUE_KIND_UNSPECIFIED, false, squareEmpty},
	"square customers: no fields":         {v1.IssueKind_ISSUE_KIND_UNSPECIFIED, false, squareEmpty},
	"square customers changes: no fields": {v1.IssueKind_ISSUE_KIND_UNSPECIFIED, false, squareEmpty},
	"square orders: no fields":            {v1.IssueKind_ISSUE_KIND_UNSPECIFIED, false, squareEmpty},
	"square orders changes: no fields":    {v1.IssueKind_ISSUE_KIND_UNSPECIFIED, false, squareEmpty},
}

// importExample is what the first page of an adapter's Import streams is asked with. An adapter keeps it in
// testdata/import/<provider_id>.json, beside its tests.
type importExample struct {
	// AccountID is the account_id its check reports for the saved settings, and the account of an OAuth
	// authorization.
	AccountID string `json:"accountId"`
	// Parameters are those of a stream, by its id.
	Parameters map[string]map[string]string `json:"parameters"`
	// Before are the answers, by "METHOD /path", to what the adapter asks before it asks for records.
	Before map[string]json.RawMessage `json:"before"`
}

// answering gives every request the answer under test, but for those that come before it.
type answering struct {
	serviceAnswer

	executors map[string]integrations.Executor
	before    map[string]json.RawMessage
	mu        sync.Mutex
	asked     []string
}

// newAnswering serves the catalog over itself, embedded and over gRPC.
func newAnswering(t *testing.T) *answering {
	t.Helper()
	service := &answering{}
	client := &http.Client{Transport: service}
	registry, err := catalog.New(catalog.Options{HTTPClient: client, AccountHTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	service.executors = map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)}
	return service
}

func (a *answering) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
	}
	response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Request: req}
	call := req.Method + " " + req.URL.Path
	if body, ok := a.before[call]; ok {
		response.Body = io.NopCloser(strings.NewReader(string(body)))
		return response, nil
	}
	a.mu.Lock()
	a.asked = append(a.asked, call)
	a.mu.Unlock()
	response.StatusCode, response.Body = a.status, io.NopCloser(strings.NewReader(a.body))
	if a.retryAfter != "" {
		response.Header.Set("Retry-After", a.retryAfter)
	}
	return response, nil
}

// An adapter cannot leave these out: a new one is asked as soon as the catalog holds it. An adapter's own
// tests show what its service says beyond them, and what its sends make of an answer.
func TestEveryAdapterReadsACommonAnswerAlike(t *testing.T) {
	service := newAnswering(t)
	for id, manifest := range bundled(t, catalog.Options{}) {
		if slices.Contains(notHTTP, id) {
			continue
		}
		account := savedAccount(t, manifest)
		check := func(executor integrations.Executor) (*v1.CheckConnectionResponse, error) {
			request := &v1.CheckConnectionRequest{ProviderId: id, SettingsVersion: manifest.GetSettingsVersion()}
			request.Credentials, request.Oauth = account.credentials, account.oauth
			return executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), request)
		}
		t.Run(id+" check", func(t *testing.T) {
			service.before = nil
			service.readAlike(t, id+" check", func(executor integrations.Executor) (*v1.Issue, bool, error) {
				report, err := check(executor)
				return report.GetIssue(), report.GetAccess() == v1.CheckState_CHECK_STATE_AVAILABLE, err
			})
		})
		streams := manifest.GetDataSource().GetImportStreams()
		if len(streams) == 0 {
			continue
		}
		// The check goes on once it knows the account: then each resource has its own answer.
		t.Run(id+" resources", func(t *testing.T) {
			service.before = savedImport(t, id).Before
			if len(service.before) == 0 {
				return
			}
			service.readAlike(t, id+" resources", func(executor integrations.Executor) (*v1.Issue, bool, error) {
				report, err := check(executor)
				if report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
					return report.GetIssue(), false, err
				}
				var issue *v1.Issue
				done := false
				for _, resource := range slices.Concat(report.GetImportStreams(), report.GetSubscriptionTopics()) {
					issue = cmp.Or(issue, resource.GetIssue())
					done = done || resource.GetAvailability() == v1.CheckState_CHECK_STATE_AVAILABLE
				}
				return issue, done, err
			})
		})
		for _, stream := range streams {
			read := func(t *testing.T, operation string, window *v1.ImportReadWindow) {
				t.Helper()
				example := savedImport(t, id)
				service.before = example.Before
				service.readAlike(t, operation, func(executor integrations.Executor) (*v1.Issue, bool, error) {
					request := &v1.ReadImportPageRequest{
						ProviderId: id, SettingsVersion: manifest.GetSettingsVersion(), StreamId: stream.GetId(), SyncMode: stream.GetSyncModes()[0],
						AccountId: example.AccountID, Parameters: example.Parameters[stream.GetId()], Window: window,
					}
					request.Credentials, request.Oauth = account.credentials, account.oauth
					page, err := executor.(integrations.ImportStreamReader).ReadImportPage(t.Context(), request)
					return page.GetIssue(), page.GetComplete() || len(page.GetCheckpoint()) != 0, err
				})
			}
			operation := id + " " + stream.GetId()
			t.Run(operation, func(t *testing.T) {
				read(t, operation, &v1.ImportReadWindow{OccurredBefore: "2026-01-02T00:00:00Z"})
			})
			if stream.GetReadsChanges() {
				t.Run(operation+" changes", func(t *testing.T) {
					read(t, operation+" changes", &v1.ImportReadWindow{UpdatedFrom: "2026-01-01T00:00:00Z", UpdatedUntil: "2026-01-02T00:00:00Z"})
				})
			}
		}
	}
}

// readAlike runs an operation once for each common answer, embedded and over gRPC. call reports the issue,
// whether the operation counts as done, and its error.
func (a *answering) readAlike(t *testing.T, operation string, call func(integrations.Executor) (issue *v1.Issue, done bool, err error)) {
	t.Helper()
	for name, answer := range serviceAnswers {
		for mode, executor := range a.executors {
			a.serviceAnswer, a.asked = answer, nil
			issue, done, err := call(executor)
			if reason, silent := noRequest[operation]; silent {
				if len(a.asked) != 0 {
					t.Errorf("%s %s: it asked %v, though %s", mode, name, a.asked, reason)
				}
				continue
			}
			if len(a.asked) == 0 {
				t.Errorf("%s %s: it asked for nothing and answered %v, %v", mode, name, issue, err)
				continue
			}
			want, wait := answer.want, answer.retryAfter
			if exception, ok := otherwise[operation+": "+name]; ok {
				if exception.want == want && (!exception.unsaid || issue.GetRetryAfter() != nil) {
					t.Errorf("%s %s: the exception is none: %s", mode, name, exception.why)
				}
				want = exception.want
				if exception.unsaid {
					wait = ""
				}
			}
			if err != nil || issue.GetKind() != want || done && want != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
				t.Errorf("%s %s: issue = %v, done = %v, error = %v, want %v; it asked %v", mode, name, issue, done, err, want, a.asked)
			}
			if wait != "" && fmt.Sprint(issue.GetRetryAfter().GetSeconds()) != wait {
				t.Errorf("%s %s: retry after %v, want the %s seconds the service asked for", mode, name, issue.GetRetryAfter(), wait)
			}
		}
	}
}

// An exception names an operation the catalog has, so that none outlives its adapter.
func TestEveryExceptionIsOfAnOperation(t *testing.T) {
	var operations []string
	for id, manifest := range bundled(t, catalog.Options{}) {
		operations = append(operations, id+" check", id+" resources")
		for _, stream := range manifest.GetDataSource().GetImportStreams() {
			operations = append(operations, id+" "+stream.GetId(), id+" "+stream.GetId()+" changes")
		}
	}
	for _, id := range notHTTP {
		if !slices.Contains(operations, id+" check") {
			t.Errorf("the catalog has no %q", id)
		}
	}
	for operation := range noRequest {
		if !slices.Contains(operations, operation) {
			t.Errorf("the catalog has no %q", operation)
		}
	}
	for exception := range otherwise {
		operation, answer, _ := strings.Cut(exception, ": ")
		if _, ok := serviceAnswers[answer]; !ok || !slices.Contains(operations, operation) {
			t.Errorf("the catalog has no %q", exception)
		}
	}
}

func bundled(t *testing.T, options catalog.Options) map[string]*v1.ProviderManifest {
	t.Helper()
	registry, err := catalog.New(options)
	if err != nil {
		t.Fatal(err)
	}
	return listByID(t, registry)
}

type account struct {
	credentials map[string]string
	oauth       *v1.OAuthConnection
}

// savedAccount is the account of the provider's saved settings, with a token where it authorizes by OAuth. A
// private key is made here: one in a file would be taken for a leaked secret.
func savedAccount(t *testing.T, manifest *v1.ProviderManifest) account {
	t.Helper()
	var saved integrationstest.SettingsExample
	readExample(t, "settings", fmt.Sprintf("%s/v%d.json", manifest.GetProviderId(), manifest.GetSettingsVersion()), &saved)
	const noKey = `"private_key":"example-private-key"`
	for name, value := range saved.Account {
		if strings.Contains(value, noKey) {
			saved.Account[name] = strings.Replace(value, noKey, `"private_key":`+privateKey(t), 1)
		}
	}
	if manifest.GetOauth() == nil {
		return account{credentials: saved.Account}
	}
	example := importExample{AccountID: "example-account"}
	readExample(t, "import", manifest.GetProviderId()+".json", &example)
	return account{oauth: &v1.OAuthConnection{Account: example.AccountID, AccessToken: "example-token", Settings: saved.Account}}
}

// privateKey is a new RSA key as a JSON string.
func privateKey(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	quoted, err := json.Marshal(string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})))
	if err != nil {
		t.Fatal(err)
	}
	return string(quoted)
}

func savedImport(t *testing.T, id string) importExample {
	t.Helper()
	var example importExample
	if !readExample(t, "import", id+".json", &example) {
		t.Fatalf("no testdata/import/%s.json says how its import is asked", id)
	}
	return example
}

// readExample reads the one file of that name that an adapter keeps, and says whether there is one.
func readExample(t *testing.T, kind, name string, example any) bool {
	t.Helper()
	found, err := filepath.Glob(filepath.Join("..", "providers", "*", "testdata", kind, name))
	if err != nil || len(found) != 1 {
		return false
	}
	raw, err := os.ReadFile(found[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, example); err != nil {
		t.Fatalf("%s: %v", found[0], err)
	}
	return true
}
