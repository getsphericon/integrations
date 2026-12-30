package judgeme_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/judgeme"
)

const (
	token   = "jdgm-example-token"
	account = "example.myshopify.com"
	address = "https://app.example.com/hooks/example"
)

var credentials = map[string]string{"shopDomain": account, "apiToken": token}

// service answers "METHOD /path" and keeps the requests it was sent.
type service struct {
	answers map[string]string
	status  map[string]int
	pages   map[string]string
	mutex   sync.Mutex
	sent    []string
	bodies  map[string]string
	queries map[string]url.Values
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "api.judge.me" || req.Header.Get("X-Api-Token") != token ||
		req.URL.Query().Get("shop_domain") != account {
		return nil, fmt.Errorf("unexpected host, token or shop")
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	call := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/api/v1")
	s.sent = append(s.sent, call)
	s.queries[call] = req.URL.Query()
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		s.bodies[call] = strings.TrimSpace(string(body))
	}
	status, answer := http.StatusNotFound, `{}`
	if known, ok := s.answers[call]; ok {
		status, answer = http.StatusOK, known
	}
	if known, ok := s.pages[req.URL.Query().Get("page")]; ok && call == "GET /reviews" {
		status, answer = http.StatusOK, known
	}
	if set := s.status[call]; set != 0 {
		status, answer = set, `{"error":"private-value"}`
	}
	header := http.Header{"Content-Type": {"application/json"}}
	if status == http.StatusFound {
		header.Set("Location", "https://elsewhere.example.com/")
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

func open(answers map[string]string) *service {
	return &service{answers: answers, status: map[string]int{}, pages: map[string]string{}, bodies: map[string]string{}, queries: map[string]url.Values{}}
}

// each runs a test against the adapter embedded and over gRPC, with a service of its own.
func each(t *testing.T, fresh func() *service, run func(t *testing.T, executor integrations.Executor, s *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := fresh()
			registry := executor.NewRegistry()
			if err := registry.Register(judgeme.New(&http.Client{Transport: s})); err != nil {
				t.Fatal(err)
			}
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// review is the documented review with some of its fields replaced.
func review(t *testing.T, changes map[string]any) string {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal([]byte(fixture(t, "review.json")), &fields); err != nil {
		t.Fatal(err)
	}
	for name, value := range changes {
		fields[name] = value
	}
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func list(perPage int, reviews ...string) string {
	return `{"current_page":1,"per_page":` + strconv.Itoa(perPage) + `,"reviews":[` + strings.Join(reviews, ",") + `]}`
}

func noPrivate(t *testing.T, what fmt.Stringer) {
	t.Helper()
	if text := what.String(); strings.Contains(text, "private-value") || strings.Contains(text, token) || strings.Contains(text, "+61") {
		t.Fatalf("private data in %s", text)
	}
}

func check(t *testing.T, executor integrations.Executor, values map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: judgeme.ID, SettingsVersion: judgeme.SettingsVersion, Access: integrations.ByCredentials(values)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func TestSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	s := open(map[string]string{"GET /reviews": list(1)})
	if err := registry.Register(judgeme.New(&http.Client{Transport: s})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, judgeme.ID,
		func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
			if report := check(t, executor, example.Account); report.GetAccountId() != account {
				t.Fatalf("report = %v", report)
			}
		})
}

func TestTheAccountIsTheShopDomain(t *testing.T) {
	each(t, func() *service { return open(map[string]string{"GET /reviews": list(1)}) },
		func(t *testing.T, executor integrations.Executor, _ *service) {
			report := check(t, executor, map[string]string{"shopDomain": " https://Example.MyShopify.com/ ", "apiToken": token})
			if report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || report.GetAccountId() != account {
				t.Fatalf("report = %v", report)
			}
			for _, name := range []string{"example", "example.com/shop", "a@example.com", "example.com?x=1"} {
				report := check(t, executor, map[string]string{"shopDomain": name, "apiToken": token})
				if report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED || report.GetAccountId() != "" {
					t.Fatalf("%s: report = %v", name, report)
				}
			}
		})
}

func TestEveryOperationSaysWhyItWasRefused(t *testing.T) {
	for _, tc := range []struct {
		status int
		issue  v1.IssueKind
	}{
		{http.StatusUnauthorized, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		{http.StatusNotFound, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		{http.StatusUnprocessableEntity, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		{http.StatusFound, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED},
	} {
		each(t, func() *service {
			s := open(nil)
			s.status["GET /reviews"], s.status["GET /webhooks"] = tc.status, tc.status
			return s
		}, func(t *testing.T, executor integrations.Executor, s *service) {
			report := check(t, executor, credentials)
			imported := read(t, executor, nil, nil)
			subscribed := subscribe(t, executor, true)
			if report.GetIssue().GetKind() != tc.issue || imported.GetIssue().GetKind() != tc.issue || subscribed.GetIssue().GetKind() != tc.issue || len(s.sent) != 3 {
				t.Fatalf("%d: %v, %v, %v after %v", tc.status, report, imported, subscribed, s.sent)
			}
			// A redirect says nothing of the account.
			if tc.status == http.StatusFound && report.GetAccess() != v1.CheckState_CHECK_STATE_UNKNOWN {
				t.Fatalf("access = %v", report.GetAccess())
			}
			noPrivate(t, report)
		})
	}
}

func read(t *testing.T, executor integrations.Executor, checkpoint []byte, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account:  &v1.Account{ProviderId: judgeme.ID, SettingsVersion: judgeme.SettingsVersion, Id: account, Access: integrations.ByCredentials(credentials)},
		StreamId: "reviews", SyncMode: "backfill", Checkpoint: checkpoint, Window: window,
	})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

const properties = `{"productId":"7001","productName":"Example product","rating":5,"reviewId":"434","verifiedBuyer":true}`

func TestPastReviewsAreReadToTheEnd(t *testing.T) {
	each(t, func() *service {
		s := open(nil)
		s.pages["1"] = list(3, review(t, nil), review(t, map[string]any{"id": 2, "imported": true}), review(t, map[string]any{"id": 3, "source": "admin"}))
		s.pages["2"] = list(3, review(t, map[string]any{"id": 4, "reviewer": map[string]any{"name": "private-value"}}),
			review(t, map[string]any{"id": 5, "product_external_id": 0, "product_title": nil}), review(t, map[string]any{"id": 6, "created_at": "private-value"}))
		s.pages["3"] = list(3, review(t, map[string]any{"id": 7}))
		s.pages["4"] = list(3)
		return s
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		first := read(t, executor, nil, nil)
		if len(first.GetOperations()) != 1 || first.GetComplete() {
			t.Fatalf("first = %v", first)
		}
		event := first.GetOperations()[0].GetEvent()
		if event.GetMessageId() != "review:434" || event.GetEmail() != "laura@example.com" || event.GetUserId() != "" ||
			event.GetOccurredAt().GetSeconds() != 1777711149 || event.GetTrack().GetAction() != "Review Submitted" ||
			event.GetTrack().GetConsentSubmission() != nil || string(event.GetTrack().GetPropertiesJson()) != properties {
			t.Fatalf("event = %v", event)
		}
		noPrivate(t, first)
		second := read(t, executor, first.GetCheckpoint(), nil)
		operations := second.GetOperations()
		if len(operations) != 3 || operations[0].GetSkipped().GetExternalId() != "4" || operations[2].GetSkipped().GetExternalId() != "6" ||
			string(operations[1].GetEvent().GetTrack().GetPropertiesJson()) != `{"rating":5,"reviewId":"5","verifiedBuyer":true}` {
			t.Fatalf("second = %v", second)
		}
		noPrivate(t, second)
		// A page shorter than asked for is not the end.
		third := read(t, executor, second.GetCheckpoint(), nil)
		short := read(t, executor, third.GetCheckpoint(), nil)
		if len(third.GetOperations()) != 1 || third.GetComplete() || !short.GetComplete() {
			t.Fatalf("third = %v, then %v", third, short)
		}
		last := short
		if !last.GetComplete() || len(last.GetCheckpoint()) != 0 || s.queries["GET /reviews"].Get("page") != "4" ||
			s.queries["GET /reviews"].Get("per_page") != "100" {
			t.Fatalf("last = %v", last)
		}
	})
}

func TestTheBoundIsExclusive(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{"GET /reviews": list(100,
			review(t, map[string]any{"id": 1, "created_at": "2026-05-02T08:39:09+00:00"}),
			review(t, map[string]any{"id": 2, "created_at": "2026-05-02T10:39:08+02:00"}))})
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		page := read(t, executor, nil, &v1.ImportReadWindow{OccurredBefore: "2026-05-02T08:39:09Z"})
		if len(page.GetOperations()) != 1 || page.GetOperations()[0].GetEvent().GetMessageId() != "review:2" {
			t.Fatalf("page = %v", page)
		}
	})
}

func signed(body string) *v1.VerifyCallbackRequest {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte(body))
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: judgeme.ID, SettingsVersion: judgeme.SettingsVersion}, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: map[string]string{"signingKey": token},
		Headers:  []*v1.CallbackHeader{{Name: "JUDGEME-HMAC-SHA256", Values: [][]byte{[]byte(hex.EncodeToString(mac.Sum(nil)))}}},
	}
}

func callback(t *testing.T, executor integrations.Executor, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func resolve(t *testing.T, executor integrations.Executor, ref *v1.NotificationReference) *v1.ResolveNotificationResponse {
	t.Helper()
	reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: judgeme.ID, SettingsVersion: judgeme.SettingsVersion, Id: account, Access: integrations.ByCredentials(credentials)}, Reference: ref,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestANewReviewIsReadAndReportedOnce(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{"GET /reviews/434": `{"review":` + review(t, nil) + `}`})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		req := signed(fixture(t, "webhook.json"))
		reply := callback(t, executor, req)
		references := reply.GetBusinessEvents().GetNotificationReferences()
		if reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(references) != 1 || len(s.sent) != 0 ||
			references[0].GetDeliveryId() != "review:434" || len(references[0].GetFacts()) != 0 {
			t.Fatalf("reply = %v", reply)
		}
		noPrivate(t, reply)
		// Judge.me signs no time, so a replay is the same occurrence.
		if again := callback(t, executor, req).GetBusinessEvents().GetNotificationReferences(); again[0].GetDeliveryId() != "review:434" {
			t.Fatalf("again = %v", again)
		}
		resolved := resolve(t, executor, references[0])
		items := resolved.GetOperations().GetItems()
		if len(items) != 2 || items[0].GetMessageId() != "review:434" || items[1].GetMessageId() != "review:434" ||
			string(items[0].GetIdentify().GetTraitsJson()) != `{"email":"laura@example.com"}` ||
			string(items[1].GetTrack().GetPropertiesJson()) != properties || items[1].GetEmail() != "laura@example.com" {
			t.Fatalf("resolved = %v", resolved)
		}
		noPrivate(t, resolved)
	})
}

func TestAReviewThatIsNotTheReviewersOwnIsIgnored(t *testing.T) {
	for name, changes := range map[string]map[string]any{
		"imported": {"imported": true},
		"admin":    {"source": "admin"},
		"no email": {"reviewer": map[string]any{"name": "private-value"}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				return open(map[string]string{"GET /reviews/434": `{"review":` + review(t, changes) + `}`})
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				reply := resolve(t, executor, &v1.NotificationReference{Kind: "review", Id: "434", DeliveryId: "review:434"})
				items := reply.GetOperations().GetItems()
				if len(items) != 1 || items[0].GetIgnore().GetReason() == "" {
					t.Fatalf("reply = %v", reply)
				}
				noPrivate(t, reply)
			})
		})
	}
}

func TestAReviewThatCannotBeRead(t *testing.T) {
	ref := &v1.NotificationReference{Kind: "review", Id: "434", DeliveryId: "review:434"}
	for _, tc := range []struct {
		status  int
		ignored v1.NotificationIgnoreReason
		issue   v1.IssueKind
	}{
		{http.StatusNotFound, v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND, 0},
		{http.StatusForbidden, v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED, 0},
		{http.StatusUnauthorized, 0, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
	} {
		each(t, func() *service {
			s := open(nil)
			s.status["GET /reviews/434"] = tc.status
			return s
		}, func(t *testing.T, executor integrations.Executor, s *service) {
			reply := resolve(t, executor, ref)
			if reply.GetIgnored() != tc.ignored || reply.GetIssue().GetKind() != tc.issue || len(s.sent) != 1 {
				t.Fatalf("%d: reply = %v", tc.status, reply)
			}
		})
	}
}

func TestCallbacksThatAreNotTaken(t *testing.T) {
	body := `{"event":"review/created","shop_domain":"example.myshopify.com","review":{"id":434}}`
	forged := signed(body)
	forged.Body = []byte(strings.Replace(body, "434", "435", 1))
	unsigned := signed(body)
	unsigned.Headers = nil
	other := signed(body)
	other.Settings = map[string]string{"signingKey": "another-token"}
	unkeyed := signed(body)
	unkeyed.Settings = nil
	each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, _ *service) {
		for name, tc := range map[string]struct {
			req  *v1.VerifyCallbackRequest
			want v1.CallbackOutcome
		}{
			"forged":      {forged, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"unsigned":    {unsigned, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"other token": {other, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"no key":      {unkeyed, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"updated":     {signed(`{"event":"review/updated","review":{"id":434}}`), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
			"not JSON":    {signed(`private-value`), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
			"no review":   {signed(`{"event":"review/created"}`), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		} {
			if reply := callback(t, executor, tc.req); reply.GetOutcome() != tc.want {
				t.Errorf("%s: reply = %v", name, reply)
			}
		}
	})
}

func subscribe(t *testing.T, executor integrations.Executor, active bool, earlier ...string) *v1.TopicSubscriptionResponse {
	t.Helper()
	settings := map[string]string{}
	for _, key := range earlier {
		settings["signingKey"] = key
	}
	t.Helper()
	reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: judgeme.ID, SettingsVersion: judgeme.SettingsVersion, Id: account, Access: integrations.ByCredentials(credentials)}, TopicId: "reviews", Url: address,
		Active: active, VerificationSettings: settings,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestOneWebhookIsKeptToTheAddress(t *testing.T) {
	hook := func(url string, failures int) string {
		return `{"id":1,"key":"review/created","url":"` + url + `","failure_count":` + strconv.Itoa(failures) + `}`
	}
	other := hook("https://other.example.com/", 0)
	for name, tc := range map[string]struct {
		hooks  []string
		active bool
		key    string
		want   []string
	}{
		"none":            {[]string{other}, true, "", []string{"GET /webhooks", "POST /webhooks"}},
		"there":           {[]string{hook(address, 0)}, true, token, []string{"GET /webhooks"}},
		"key unknown":     {[]string{hook(address, 0)}, true, "", []string{"GET /webhooks", "DELETE /webhooks", "POST /webhooks"}},
		"failing":         {[]string{hook(address, 3)}, true, token, []string{"GET /webhooks", "DELETE /webhooks", "POST /webhooks"}},
		"twice":           {[]string{hook(address, 0), hook(address, 0)}, true, token, []string{"GET /webhooks", "DELETE /webhooks", "POST /webhooks"}},
		"turned off":      {[]string{hook(address, 0), other}, false, "", []string{"GET /webhooks", "DELETE /webhooks"}},
		"nothing to drop": {[]string{other}, false, "", []string{"GET /webhooks"}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				return open(map[string]string{
					"GET /webhooks": `{"webhooks":[` + strings.Join(tc.hooks, ",") + `]}`, "POST /webhooks": `{}`, "DELETE /webhooks": `{}`,
				})
			}, func(t *testing.T, executor integrations.Executor, s *service) {
				want := ""
				if tc.active {
					want = token
				}
				if reply := subscribe(t, executor, tc.active, tc.key); reply.GetIssue().GetKind() != 0 || reply.GetVerificationSettings()["signingKey"] != want || !slices.Equal(s.sent, tc.want) {
					t.Fatalf("reply = %v after %v", reply, s.sent)
				}
				if body := s.bodies["POST /webhooks"]; body != "" && body != `{"webhook":{"key":"review/created","url":"`+address+`"}}` {
					t.Fatalf("created %s", body)
				}
				if body := s.bodies["DELETE /webhooks"]; body != "" && body != `{"key":"review/created","url":"`+address+`"}` {
					t.Fatalf("removed %s", body)
				}
			})
		})
	}
}

// The key a subscription returns verifies the callbacks, which carry no credentials, and a
// replaced token takes its place.
func TestTheSigningKeyFollowsTheToken(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			"GET /webhooks":  `{"webhooks":[{"id":1,"key":"review/created","url":"` + address + `","failure_count":0}]}`,
			"POST /webhooks": `{}`, "DELETE /webhooks": `{}`,
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		reply := subscribe(t, executor, true, "replaced-token")
		if reply.GetVerificationSettings()["signingKey"] != token || !slices.Equal(s.sent, []string{"GET /webhooks", "DELETE /webhooks", "POST /webhooks"}) {
			t.Fatalf("reply = %v after %v", reply, s.sent)
		}
		req := signed(`{"event":"review/created","review":{"id":434}}`)
		req.Settings = reply.GetVerificationSettings()
		if got := callback(t, executor, req); got.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(req.GetAccount().GetCredentials().GetValues()) != 0 {
			t.Fatalf("callback = %v", got)
		}
	})
}

func TestAnotherShopIsNotReached(t *testing.T) {
	each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, s *service) {
		page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
			Account:  &v1.Account{ProviderId: judgeme.ID, SettingsVersion: judgeme.SettingsVersion, Id: "other.myshopify.com", Access: integrations.ByCredentials(credentials)},
			StreamId: "reviews", SyncMode: "backfill",
		})
		if err != nil || page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
			t.Fatalf("page = %v, %v", page, err)
		}
		reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
			Account: &v1.Account{ProviderId: judgeme.ID, SettingsVersion: judgeme.SettingsVersion, Id: "other.myshopify.com", Access: integrations.ByCredentials(credentials)}, TopicId: "reviews",
			Url: address, Active: true,
		})
		if err != nil || reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
			t.Fatalf("subscription = %v, %v", reply, err)
		}
		resolved, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
			Account:   &v1.Account{ProviderId: judgeme.ID, SettingsVersion: judgeme.SettingsVersion, Id: "other.myshopify.com", Access: integrations.ByCredentials(credentials)},
			Reference: &v1.NotificationReference{Kind: "review", Id: "434", DeliveryId: "review:434"},
		})
		if err != nil || resolved.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || len(s.sent) != 0 {
			t.Fatalf("resolved = %v, %v after %v", resolved, err, s.sent)
		}
	})
}

func TestAPageWithoutItsReviewsIsNotTheEnd(t *testing.T) {
	for body, complete := range map[string]bool{list(3): true, `{"current_page":1,"per_page":100}`: false} {
		each(t, func() *service { return open(map[string]string{"GET /reviews": body}) },
			func(t *testing.T, executor integrations.Executor, _ *service) {
				if page := read(t, executor, nil, nil); page.GetComplete() != complete || (page.GetIssue() == nil) != complete {
					t.Errorf("%s: page = %v", body, page)
				}
			})
	}
}
