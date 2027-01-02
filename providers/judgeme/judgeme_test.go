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
	"strings"
	"sync"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/judgeme"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	token   = "jdgm-example-token"
	account = "example.myshopify.com"
	address = "https://app.example.com/hooks/example"
)

var credentials = map[string]string{"shopDomain": account, "apiToken": token}

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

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
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if req.URL.Scheme != "https" || req.URL.Host != "api.judge.me" || req.Header.Get("X-Api-Token") != token ||
		req.URL.Query().Get("shop_domain") != account {
		s.sent = append(s.sent, "unexpected "+req.Method+" "+req.URL.Host)
		return nil, fmt.Errorf("unexpected host, token or shop")
	}
	call := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/api/v1")
	s.sent = append(s.sent, call)
	s.queries[call] = req.URL.Query()
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		s.bodies[call] = string(body)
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
			require.NoError(t, registry.Register(judgeme.New(&http.Client{Transport: s})))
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
	require.NoError(t, err)
	return string(data)
}

// review is the documented review after changes.
func review(t *testing.T, changes ...jsontest.Change) string {
	t.Helper()
	documented := fixture(t, "review.json")
	if len(changes) == 0 {
		return documented
	}
	return jsontest.Edit(t, documented, changes...)
}

// withoutEmail is a change of the review to a reviewer who gave no address.
func withoutEmail() jsontest.Change {
	return jsontest.Replace("/reviewer", object{"name": "private-value"})
}

// reviews is a page of the shop's reviews.
func reviews(perPage int, items ...string) string {
	rows := lo.Map(items, func(item string, _ int) any { return json.RawMessage(item) })
	return jsontest.Of(object{"current_page": 1, "per_page": perPage, "reviews": rows})
}

func noPrivate(t *testing.T, what fmt.Stringer) {
	t.Helper()
	for _, private := range []string{"private-value", token, "+61"} {
		assert.NotContains(t, what.String(), private)
	}
}

func check(t *testing.T, executor integrations.Executor, values map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: judgeme.ID, SettingsVersion: judgeme.SettingsVersion, Access: integrations.ByCredentials(values)},
	})
	require.NoError(t, err)
	return report
}

func TestSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	s := open(map[string]string{"GET /reviews": reviews(1)})
	require.NoError(t, registry.Register(judgeme.New(&http.Client{Transport: s})))
	integrationstest.SettingsVersions(t, registry, judgeme.ID,
		func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
			assert.Equal(t, account, check(t, executor, example.Account).GetAccountId())
		})
}

func TestTheAccountIsTheShopDomain(t *testing.T) {
	fresh := func() *service { return open(map[string]string{"GET /reviews": reviews(1)}) }
	t.Run("pasted from a browser", func(t *testing.T) {
		each(t, fresh, func(t *testing.T, executor integrations.Executor, _ *service) {
			report := check(t, executor, map[string]string{"shopDomain": " https://Example.MyShopify.com/ ", "apiToken": token})
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			assert.Equal(t, account, report.GetAccountId())
		})
	})
	for name, typed := range map[string]string{
		"a bare name": "example", "a path": "example.com/shop", "an email address": "a@example.com", "a query": "example.com?x=1",
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fresh, func(t *testing.T, executor integrations.Executor, s *service) {
				report := check(t, executor, map[string]string{"shopDomain": typed, "apiToken": token})
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, report.GetIssue().GetKind())
				assert.Empty(t, report.GetAccountId())
				assert.Empty(t, s.sent)
			})
		})
	}
}

func TestEveryOperationSaysWhyItWasRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		issue  v1.IssueKind
		access v1.CheckState
	}{
		"a wrong token": {http.StatusUnauthorized, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.CheckState_CHECK_STATE_UNAVAILABLE},
		"no such shop":  {http.StatusNotFound, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, v1.CheckState_CHECK_STATE_UNAVAILABLE},
		"not accepted":  {http.StatusUnprocessableEntity, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, v1.CheckState_CHECK_STATE_UNAVAILABLE},
		// A redirect says nothing of the account.
		"sent elsewhere": {http.StatusFound, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, v1.CheckState_CHECK_STATE_UNKNOWN},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				s := open(nil)
				s.status["GET /reviews"], s.status["GET /webhooks"] = tc.status, tc.status
				return s
			}, func(t *testing.T, executor integrations.Executor, s *service) {
				report := check(t, executor, credentials)
				imported := read(t, executor, nil, nil)
				subscribed := subscribe(t, executor, true)
				assert.Equal(t, tc.issue, report.GetIssue().GetKind())
				assert.Equal(t, tc.access, report.GetAccess())
				assert.Equal(t, tc.issue, imported.GetIssue().GetKind())
				assert.Equal(t, tc.issue, subscribed.GetIssue().GetKind())
				assert.Equal(t, []string{"GET /reviews", "GET /reviews", "GET /webhooks"}, s.sent)
				noPrivate(t, report)
				noPrivate(t, imported)
				noPrivate(t, subscribed)
			})
		})
	}
}

func read(t *testing.T, executor integrations.Executor, checkpoint []byte, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account:  &v1.Account{ProviderId: judgeme.ID, SettingsVersion: judgeme.SettingsVersion, Id: account, Access: integrations.ByCredentials(credentials)},
		StreamId: "reviews", SyncMode: "backfill", Checkpoint: checkpoint, Window: window,
	})
	require.NoError(t, err)
	return page
}

const properties = `{"productId":"7001","productName":"Example product","rating":5,"reviewId":"434","verifiedBuyer":true}`

func TestPastReviewsAreReadToTheEnd(t *testing.T) {
	pages := map[string]string{
		"1": reviews(3, review(t), review(t, jsontest.Replace("/id", 2), jsontest.Replace("/imported", true)),
			review(t, jsontest.Replace("/id", 3), jsontest.Replace("/source", "admin"))),
		"2": reviews(3, review(t, jsontest.Replace("/id", 4), withoutEmail()),
			review(t, jsontest.Replace("/id", 5), jsontest.Replace("/product_external_id", 0), jsontest.Replace("/product_title", nil)),
			review(t, jsontest.Replace("/id", 6), jsontest.Replace("/created_at", "private-value"))),
		"3": reviews(3, review(t, jsontest.Replace("/id", 7))),
		"4": reviews(3),
	}
	each(t, func() *service {
		s := open(nil)
		s.pages = pages
		return s
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		first := read(t, executor, nil, nil)
		assert.False(t, first.GetComplete())
		require.Len(t, first.GetOperations(), 1)
		event := first.GetOperations()[0].GetEvent()
		assert.Equal(t, "review:434", event.GetMessageId())
		assert.Equal(t, "laura@example.com", event.GetEmail())
		assert.Empty(t, event.GetUserId())
		assert.Equal(t, int64(1777711149), event.GetOccurredAt().GetSeconds())
		assert.Equal(t, "Review Submitted", event.GetTrack().GetAction())
		assert.Nil(t, event.GetTrack().GetConsentSubmission())
		jsontest.Same(t, event.GetTrack().GetPropertiesJson(), properties)
		noPrivate(t, first)
		second := read(t, executor, first.GetCheckpoint(), nil)
		operations := second.GetOperations()
		require.Len(t, operations, 3)
		assert.Equal(t, "4", operations[0].GetSkipped().GetExternalId())
		jsontest.Same(t, operations[1].GetEvent().GetTrack().GetPropertiesJson(), `{"rating":5,"reviewId":"5","verifiedBuyer":true}`)
		assert.Equal(t, "6", operations[2].GetSkipped().GetExternalId())
		noPrivate(t, second)
		// A page shorter than asked for is not the end.
		third := read(t, executor, second.GetCheckpoint(), nil)
		assert.Len(t, third.GetOperations(), 1)
		assert.False(t, third.GetComplete())
		last := read(t, executor, third.GetCheckpoint(), nil)
		assert.True(t, last.GetComplete())
		assert.Empty(t, last.GetCheckpoint())
		assert.Equal(t, url.Values{"shop_domain": {account}, "page": {"4"}, "per_page": {"100"}}, s.queries["GET /reviews"])
	})
}

func TestTheBoundIsExclusive(t *testing.T) {
	page := reviews(100,
		review(t, jsontest.Replace("/id", 1), jsontest.Replace("/created_at", "2026-05-02T08:39:09+00:00")),
		review(t, jsontest.Replace("/id", 2), jsontest.Replace("/created_at", "2026-05-02T10:39:08+02:00")))
	each(t, func() *service { return open(map[string]string{"GET /reviews": page}) },
		func(t *testing.T, executor integrations.Executor, _ *service) {
			operations := read(t, executor, nil, &v1.ImportReadWindow{OccurredBefore: "2026-05-02T08:39:09Z"}).GetOperations()
			require.Len(t, operations, 1)
			assert.Equal(t, "review:2", operations[0].GetEvent().GetMessageId())
		})
}

func signed(body string) *v1.VerifyCallbackRequest { return signedWith(body, token) }

func signedWith(body, with string) *v1.VerifyCallbackRequest {
	mac := hmac.New(sha256.New, []byte(with))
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
	require.NoError(t, err)
	return reply
}

func resolve(t *testing.T, executor integrations.Executor, ref *v1.NotificationReference) *v1.ResolveNotificationResponse {
	t.Helper()
	reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: judgeme.ID, SettingsVersion: judgeme.SettingsVersion, Id: account, Access: integrations.ByCredentials(credentials)}, Reference: ref,
	})
	require.NoError(t, err)
	return reply
}

// found is the answer about one review.
func found(review string) string {
	return jsontest.Of(object{"review": json.RawMessage(review)})
}

func TestANewReviewIsReadAndReportedOnce(t *testing.T) {
	each(t, func() *service { return open(map[string]string{"GET /reviews/434": found(review(t))}) },
		func(t *testing.T, executor integrations.Executor, s *service) {
			req := signed(fixture(t, "webhook.json"))
			reply := callback(t, executor, req)
			assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, reply.GetOutcome())
			references := reply.GetBusinessEvents().GetNotificationReferences()
			require.Len(t, references, 1)
			assert.Equal(t, "review:434", references[0].GetDeliveryId())
			assert.Empty(t, references[0].GetFacts())
			assert.Empty(t, s.sent)
			noPrivate(t, reply)
			// Judge.me signs no time, so a replay is the same occurrence.
			again := callback(t, executor, req).GetBusinessEvents().GetNotificationReferences()
			require.Len(t, again, 1)
			assert.Equal(t, "review:434", again[0].GetDeliveryId())
			resolved := resolve(t, executor, references[0])
			items := resolved.GetOperations().GetItems()
			require.Len(t, items, 2)
			for _, item := range items {
				assert.Equal(t, "review:434", item.GetMessageId())
				assert.Equal(t, "laura@example.com", item.GetEmail())
			}
			jsontest.Same(t, items[0].GetIdentify().GetTraitsJson(), `{"email":"laura@example.com"}`)
			jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), properties)
			noPrivate(t, resolved)
		})
}

func TestAReviewThatIsNotTheReviewersOwnIsIgnored(t *testing.T) {
	for name, tc := range map[string]struct {
		change jsontest.Change
		reason string
	}{
		"imported": {jsontest.Replace("/imported", true), "imported"},
		"admin":    {jsontest.Replace("/source", "admin"), "the store made"},
		"no email": {withoutEmail(), "no email address"},
	} {
		t.Run(name, func(t *testing.T) {
			answer := found(review(t, tc.change))
			each(t, func() *service { return open(map[string]string{"GET /reviews/434": answer}) },
				func(t *testing.T, executor integrations.Executor, _ *service) {
					reply := resolve(t, executor, &v1.NotificationReference{Kind: "review", Id: "434", DeliveryId: "review:434"})
					items := reply.GetOperations().GetItems()
					require.Len(t, items, 1)
					assert.Contains(t, items[0].GetIgnore().GetReason(), tc.reason)
					noPrivate(t, reply)
				})
		})
	}
}

func TestAReviewThatCannotBeRead(t *testing.T) {
	ref := &v1.NotificationReference{Kind: "review", Id: "434", DeliveryId: "review:434"}
	for name, tc := range map[string]struct {
		status  int
		ignored v1.NotificationIgnoreReason
		issue   v1.IssueKind
	}{
		"gone":          {http.StatusNotFound, v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
		"not allowed":   {http.StatusForbidden, v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
		"a wrong token": {http.StatusUnauthorized, v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_UNSPECIFIED, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				s := open(nil)
				s.status["GET /reviews/434"] = tc.status
				return s
			}, func(t *testing.T, executor integrations.Executor, s *service) {
				reply := resolve(t, executor, ref)
				assert.Equal(t, tc.ignored, reply.GetIgnored())
				assert.Equal(t, tc.issue, reply.GetIssue().GetKind())
				assert.Equal(t, []string{"GET /reviews/434"}, s.sent)
			})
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
	for name, tc := range map[string]struct {
		req  *v1.VerifyCallbackRequest
		want v1.CallbackOutcome
	}{
		"forged":      {forged, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"unsigned":    {unsigned, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"other token": {other, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"updated":     {signed(`{"event":"review/updated","review":{"id":434}}`), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		"not JSON":    {signed(`private-value`), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"no review":   {signed(`{"event":"review/created"}`), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, _ *service) {
				reply := callback(t, executor, tc.req)
				assert.Equal(t, tc.want, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"signingKey": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, _ *service) {
				// Anyone can sign with an empty key.
				req := signedWith(`{"event":"review/created","shop_domain":"example.myshopify.com","review":{"id":434}}`, "")
				req.Settings = settings
				reply := callback(t, executor, req)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool, earlier ...string) *v1.TopicSubscriptionResponse {
	t.Helper()
	settings := map[string]string{}
	for _, key := range earlier {
		settings["signingKey"] = key
	}
	reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: judgeme.ID, SettingsVersion: judgeme.SettingsVersion, Id: account, Access: integrations.ByCredentials(credentials)}, TopicId: "reviews", Url: address,
		Active: active, VerificationSettings: settings,
	})
	require.NoError(t, err)
	return reply
}

func hook(url string, failures int) object {
	return object{"id": 1, "key": "review/created", "url": url, "failure_count": failures}
}

// hooked is a shop with webhooks.
func hooked(hooks ...any) *service {
	return open(map[string]string{
		"GET /webhooks": jsontest.Of(object{"webhooks": append(list{}, hooks...)}), "POST /webhooks": `{}`, "DELETE /webhooks": `{}`,
	})
}

func TestOneWebhookIsKeptToTheAddress(t *testing.T) {
	other := hook("https://other.example.com/", 0)
	for name, tc := range map[string]struct {
		hooks  list
		active bool
		key    string
		want   []string
	}{
		"none":            {list{other}, true, "", []string{"GET /webhooks", "POST /webhooks"}},
		"there":           {list{hook(address, 0)}, true, token, []string{"GET /webhooks"}},
		"key unknown":     {list{hook(address, 0)}, true, "", []string{"GET /webhooks", "DELETE /webhooks", "POST /webhooks"}},
		"failing":         {list{hook(address, 3)}, true, token, []string{"GET /webhooks", "DELETE /webhooks", "POST /webhooks"}},
		"twice":           {list{hook(address, 0), hook(address, 0)}, true, token, []string{"GET /webhooks", "DELETE /webhooks", "POST /webhooks"}},
		"turned off":      {list{hook(address, 0), other}, false, "", []string{"GET /webhooks", "DELETE /webhooks"}},
		"nothing to drop": {list{other}, false, "", []string{"GET /webhooks"}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return hooked(tc.hooks...) }, func(t *testing.T, executor integrations.Executor, s *service) {
				reply := subscribe(t, executor, tc.active, tc.key)
				assert.Nil(t, reply.GetIssue())
				if tc.active {
					assert.Equal(t, token, reply.GetVerificationSettings()["signingKey"])
				} else {
					assert.Empty(t, reply.GetVerificationSettings())
				}
				require.Equal(t, tc.want, s.sent)
				named := object{"key": "review/created", "url": address}
				if slices.Contains(tc.want, "POST /webhooks") {
					jsontest.Same(t, []byte(s.bodies["POST /webhooks"]), jsontest.Of(object{"webhook": named}))
				}
				if slices.Contains(tc.want, "DELETE /webhooks") {
					jsontest.Same(t, []byte(s.bodies["DELETE /webhooks"]), jsontest.Of(named))
				}
			})
		})
	}
}

// The key a subscription returns verifies the callbacks, which carry no credentials, and a
// replaced token takes its place.
func TestTheSigningKeyFollowsTheToken(t *testing.T) {
	each(t, func() *service { return hooked(hook(address, 0)) }, func(t *testing.T, executor integrations.Executor, s *service) {
		reply := subscribe(t, executor, true, "replaced-token")
		assert.Equal(t, token, reply.GetVerificationSettings()["signingKey"])
		assert.Equal(t, []string{"GET /webhooks", "DELETE /webhooks", "POST /webhooks"}, s.sent)
		req := signed(`{"event":"review/created","review":{"id":434}}`)
		req.Settings = reply.GetVerificationSettings()
		require.Empty(t, req.GetAccount().GetCredentials().GetValues())
		assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, callback(t, executor, req).GetOutcome())
	})
}

func TestAnotherShopIsNotReached(t *testing.T) {
	another := &v1.Account{
		ProviderId: judgeme.ID, SettingsVersion: judgeme.SettingsVersion, Id: "other.myshopify.com", Access: integrations.ByCredentials(credentials),
	}
	for name, issue := range map[string]func(t *testing.T, executor integrations.Executor) (*v1.Issue, error){
		"import": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{Account: another, StreamId: "reviews", SyncMode: "backfill"})
			return page.GetIssue(), err
		},
		"subscription": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{Account: another, TopicId: "reviews", Url: address, Active: true})
			return reply.GetIssue(), err
		},
		"notification": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			resolved, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
				Account: another, Reference: &v1.NotificationReference{Kind: "review", Id: "434", DeliveryId: "review:434"},
			})
			return resolved.GetIssue(), err
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, s *service) {
				got, err := issue(t, executor)
				require.NoError(t, err)
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, got.GetKind())
				assert.Empty(t, s.sent)
			})
		})
	}
}

func TestAPageWithoutItsReviewsIsNotTheEnd(t *testing.T) {
	for name, tc := range map[string]struct {
		body     string
		issue    v1.IssueKind
		complete bool
	}{
		"empty":   {reviews(3), v1.IssueKind_ISSUE_KIND_UNSPECIFIED, true},
		"missing": {`{"current_page":1,"per_page":100}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, false},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return open(map[string]string{"GET /reviews": tc.body}) },
				func(t *testing.T, executor integrations.Executor, _ *service) {
					page := read(t, executor, nil, nil)
					assert.Equal(t, tc.issue, page.GetIssue().GetKind())
					assert.Equal(t, tc.complete, page.GetComplete())
				})
		})
	}
}
