package zendesk_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/zendesk"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

const scopes = "webhooks:read webhooks:write"

type hook struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Status        string   `json:"status"`
	Endpoint      string   `json:"endpoint"`
	HTTPMethod    string   `json:"http_method"`
	RequestFormat string   `json:"request_format"`
	Subscriptions []string `json:"subscriptions"`
}

// hooks answers the Webhooks API as documented, one webhook to a page, and keeps what it was asked
// to change, with the requests that it does not take. Each webhook is signed with "secret-" and its id.
type hooks struct {
	list    []hook
	made    int
	changes []string
	scopes  []string
	refused map[string]int
	// answers are the bodies given in place of the webhooks' own, by call.
	answers map[string]any
	// hangs is the call, or the scope of a token, that is never answered.
	hangs   string
	refusal any
	// room is how many webhooks the account may have, without a limit when zero.
	room int
}

func (h *hooks) RoundTrip(req *http.Request) (*http.Response, error) {
	if !expected(req) {
		h.changes = append(h.changes, "unexpected "+req.Method+" "+req.URL.Host)
		return unexpected(req), nil
	}
	answer := func(status int, body any) (*http.Response, error) {
		payload, err := json.Marshal(body)
		if status == http.StatusNoContent {
			payload = nil
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(payload))), Request: req}, err
	}
	var input struct {
		Scope   string
		Webhook hook
	}
	if req.Body != nil {
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
			return nil, err
		}
	}
	call := req.Method + " " + req.URL.Path
	if h.hangs != "" && (h.hangs == call || h.hangs == input.Scope) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	if status := h.refused[call]; status != 0 {
		if h.refusal != nil {
			return answer(status, h.refusal)
		}
		return answer(status, map[string]string{"error": "refused"})
	}
	if body, given := h.answers[call]; given {
		return answer(http.StatusOK, body)
	}
	switch {
	case call == token:
		h.scopes = append(h.scopes, input.Scope)
		if status := h.refused[input.Scope]; status != 0 {
			return answer(status, map[string]string{"error": "invalid_scope"})
		}
		return answer(http.StatusOK, map[string]string{"access_token": "example-token"})
	case call == me:
		return answer(http.StatusOK, map[string]any{"user": map[string]any{"id": 1, "role": "admin"}})
	case call == "GET /api/v2/webhooks":
		from := 0
		if after := req.URL.Query().Get("page[after]"); after != "" {
			from = slices.IndexFunc(h.list, func(w hook) bool { return w.ID == after }) + 1
		}
		page, meta := h.list[from:], map[string]any{"has_more": false}
		if len(page) > 1 {
			page, meta = page[:1], map[string]any{"has_more": true, "after_cursor": page[0].ID}
		}
		return answer(http.StatusOK, map[string]any{"webhooks": page, "meta": meta})
	case call == "POST /api/v2/webhooks" && h.room != 0 && len(h.list) >= h.room:
		return answer(http.StatusForbidden, h.refusal)
	case call == "POST /api/v2/webhooks":
		h.made++
		input.Webhook.ID = fmt.Sprintf("new%d", h.made)
		h.list = append(h.list, input.Webhook)
		h.changes = append(h.changes, "create "+input.Webhook.ID)
		return answer(http.StatusCreated, map[string]any{"webhook": input.Webhook})
	}
	id, secret := strings.CutSuffix(strings.TrimPrefix(req.URL.Path, "/api/v2/webhooks/"), "/signing_secret")
	index := slices.IndexFunc(h.list, func(w hook) bool { return w.ID == id })
	if index < 0 {
		return answer(http.StatusNotFound, map[string]string{"error": "RecordNotFound"})
	}
	switch {
	case secret && req.Method == http.MethodGet:
		return answer(http.StatusOK, map[string]any{"signing_secret": map[string]string{"algorithm": "SHA256", "secret": "secret-" + id}})
	case req.Method == http.MethodPatch:
		h.list[index].Status = input.Webhook.Status
		h.changes = append(h.changes, input.Webhook.Status+" "+id)
		return answer(http.StatusNoContent, nil)
	case req.Method == http.MethodDelete:
		h.list = slices.Delete(h.list, index, index+1)
		h.changes = append(h.changes, "delete "+id)
		return answer(http.StatusNoContent, nil)
	}
	h.changes = append(h.changes, "unexpected "+call)
	return answer(http.StatusNotFound, nil)
}

func ticketHook(id, endpoint, status string) hook {
	return hook{ID: id, Name: "Any", Status: status, Endpoint: endpoint, HTTPMethod: http.MethodPost, RequestFormat: "json",
		Subscriptions: []string{"zen:event-type:ticket.status_changed", "zen:event-type:ticket.created"}}
}

// against runs a test against the adapter embedded and over gRPC, with the webhooks of its own.
func against(t *testing.T, open func() *hooks, run func(t *testing.T, executor integrations.Executor, h *hooks)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			h := open()
			run(t, executorOf(t, mode, &http.Client{Transport: h}), h)
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool) *v1.TopicSubscriptionResponse {
	t.Helper()
	return subscribeWithin(t.Context(), t, executor, active)
}

func subscribeWithin(ctx context.Context, t *testing.T, executor integrations.Executor, active bool) *v1.TopicSubscriptionResponse {
	t.Helper()
	response, err := executor.SetTopicSubscription(ctx, &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: zendesk.ID, SettingsVersion: zendesk.SettingsVersion, Id: "example", Access: integrations.ByCredentials(credentials)}, TopicId: "tickets",
		Url: address, Active: active,
	})
	require.NoError(t, err)
	return response
}

// signedWith is the answer that gives the secret of a webhook.
func signedWith(secret string) *v1.TopicSubscriptionResponse {
	return &v1.TopicSubscriptionResponse{VerificationSettings: map[string]string{"signingSecret": secret}}
}

func refusedWith(kind v1.IssueKind) *v1.TopicSubscriptionResponse {
	return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: kind}}
}

// partial is a webhook of the address that lacks an event.
func partial() hook {
	lacking := ticketHook("partial", address, "active")
	lacking.Subscriptions = lacking.Subscriptions[:1]
	return lacking
}

func TestASubscriptionKeepsOneWebhook(t *testing.T) {
	other := ticketHook("other", "https://example.com/elsewhere", "active")
	against(t, func() *hooks { return &hooks{list: []hook{other}} },
		func(t *testing.T, executor integrations.Executor, h *hooks) {
			assert.Empty(t, cmp.Diff(signedWith("secret-new1"), subscribe(t, executor, true), protocmp.Transform()))
			made := hook{
				ID: "new1", Name: "Sphericon", Status: "active", Endpoint: address, HTTPMethod: http.MethodPost, RequestFormat: "json",
				Subscriptions: []string{"zen:event-type:ticket.created", "zen:event-type:ticket.status_changed"},
			}
			require.Equal(t, []hook{other, made}, h.list)
			assert.Equal(t, []string{scopes}, h.scopes)
			assert.Empty(t, cmp.Diff(signedWith("secret-new1"), subscribe(t, executor, true), protocmp.Transform()))
			assert.Equal(t, []string{"create new1"}, h.changes)

			h.list[1].Status = "inactive"
			assert.Empty(t, cmp.Diff(signedWith("secret-new1"), subscribe(t, executor, true), protocmp.Transform()))
			assert.Equal(t, []string{"create new1", "active new1"}, h.changes)

			h.list = []hook{other}
			assert.Empty(t, cmp.Diff(signedWith("secret-new2"), subscribe(t, executor, true), protocmp.Transform()))
			assert.Equal(t, []string{"create new1", "active new1", "create new2"}, h.changes)

			for range 2 {
				assert.Empty(t, cmp.Diff(&v1.TopicSubscriptionResponse{}, subscribe(t, executor, false), protocmp.Transform()))
			}
			assert.Equal(t, []string{"create new1", "active new1", "create new2", "delete new2"}, h.changes)
			assert.Equal(t, []hook{other}, h.list)
		})
}

// Of several webhooks of the address the active one that sends every event stays.
func TestOtherWebhooksOfTheAddressAreRemoved(t *testing.T) {
	form := ticketHook("form", address, "active")
	form.RequestFormat = "form_encoded"
	get := ticketHook("get", address, "active")
	get.HTTPMethod = http.MethodGet
	for name, test := range map[string]struct {
		list    []hook
		secret  string
		changes []string
	}{
		"one is right": {
			[]hook{partial(), ticketHook("off", address, "inactive"), ticketHook("on", address, "active")}, "secret-on", []string{"delete off", "delete partial"},
		},
		"of no known status": {[]hook{ticketHook("lost", address, "unknown")}, "secret-new1", []string{"create new1", "delete lost"}},
		"without an event":   {[]hook{partial()}, "secret-new1", []string{"create new1", "delete partial"}},
		"not as JSON":        {[]hook{form}, "secret-new1", []string{"create new1", "delete form"}},
		"not by POST":        {[]hook{get}, "secret-new1", []string{"create new1", "delete get"}},
	} {
		t.Run(name, func(t *testing.T) {
			against(t, func() *hooks { return &hooks{list: slices.Clone(test.list)} },
				func(t *testing.T, executor integrations.Executor, h *hooks) {
					assert.Empty(t, cmp.Diff(signedWith(test.secret), subscribe(t, executor, true), protocmp.Transform()))
					assert.Equal(t, test.changes, h.changes)
				})
		})
	}
}

func TestARefusedSubscriptionIsAnIssue(t *testing.T) {
	for name, test := range map[string]struct {
		refused map[string]int
		issue   v1.IssueKind
		changes []string
	}{
		"a narrow client":   {map[string]int{scopes: 400}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, nil},
		"not allowed":       {map[string]int{"POST /api/v2/webhooks": 403}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, nil},
		"a refused address": {map[string]int{"POST /api/v2/webhooks": 400}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, nil},
		"throttled":         {map[string]int{"GET /api/v2/webhooks": 429}, v1.IssueKind_ISSUE_KIND_THROTTLED, nil},
		"no secret shown": {
			map[string]int{"GET /api/v2/webhooks/new1/signing_secret": 503}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, []string{"create new1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			against(t, func() *hooks { return &hooks{refused: test.refused} },
				func(t *testing.T, executor integrations.Executor, h *hooks) {
					assert.Empty(t, cmp.Diff(refusedWith(test.issue), subscribe(t, executor, true), protocmp.Transform()))
					assert.Equal(t, test.changes, h.changes)
				})
		})
	}
}

// A replaced webhook that cannot be removed leaves the new one in use, so its secret comes with the issue.
func TestTheSecretComesBesideAnIssue(t *testing.T) {
	const removal = "DELETE /api/v2/webhooks/partial"
	for name, test := range map[string]struct {
		refused map[string]int
		hangs   string
		issue   v1.IssueKind
	}{
		"refused":    {refused: map[string]int{removal: 403}, issue: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"unanswered": {hangs: removal, issue: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			against(t, func() *hooks { return &hooks{list: []hook{partial()}, refused: test.refused, hangs: test.hangs} },
				func(t *testing.T, executor integrations.Executor, h *hooks) {
					ctx, cancel := context.WithTimeout(t.Context(), time.Second)
					defer cancel()
					want := signedWith("secret-new1")
					want.Issue = &v1.Issue{Kind: test.issue}
					assert.Empty(t, cmp.Diff(want, subscribeWithin(ctx, t, executor, true), protocmp.Transform()))
					assert.Equal(t, []string{"create new1"}, h.changes)
				})
		})
	}
}

// A secret Zendesk does not show yet is asked for again, of the webhook already made.
func TestASecretNotThereYetIsAskedForAgain(t *testing.T) {
	const shown = "GET /api/v2/webhooks/new1/signing_secret"
	against(t, func() *hooks { return &hooks{refused: map[string]int{shown: 404}} },
		func(t *testing.T, executor integrations.Executor, h *hooks) {
			want := refusedWith(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)
			assert.Empty(t, cmp.Diff(want, subscribe(t, executor, true), protocmp.Transform()))
			delete(h.refused, shown)
			assert.Empty(t, cmp.Diff(signedWith("secret-new1"), subscribe(t, executor, true), protocmp.Transform()))
			assert.Equal(t, []string{"create new1"}, h.changes)
		})
}

func TestAnotherRefusalOfAWebhookIsNotItsLimit(t *testing.T) {
	refusal := object{"errors": list{object{"code": "Forbidden", "title": "Forbidden"}}}
	against(t, func() *hooks {
		return &hooks{refused: map[string]int{"POST /api/v2/webhooks": 403}, refusal: refusal}
	}, func(t *testing.T, executor integrations.Executor, h *hooks) {
		want := refusedWith(v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED)
		assert.Empty(t, cmp.Diff(want, subscribe(t, executor, true), protocmp.Transform()))
		assert.Empty(t, h.changes)
	})
}

func TestASecretShownEmptyIsAskedForAgain(t *testing.T) {
	against(t, func() *hooks {
		return &hooks{answers: map[string]any{"GET /api/v2/webhooks/new1/signing_secret": object{"signing_secret": object{"secret": ""}}}}
	}, func(t *testing.T, executor integrations.Executor, h *hooks) {
		want := refusedWith(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)
		assert.Empty(t, cmp.Diff(want, subscribe(t, executor, true), protocmp.Transform()))
		assert.Equal(t, []string{"create new1"}, h.changes)
	})
}

// A list cut short could hide a webhook of the address.
func TestAListWithoutItsNextPageFailsTheSubscription(t *testing.T) {
	against(t, func() *hooks {
		return &hooks{answers: map[string]any{"GET /api/v2/webhooks": object{"webhooks": list{}, "meta": object{"has_more": true}}}}
	}, func(t *testing.T, executor integrations.Executor, h *hooks) {
		_, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
			Account: &v1.Account{ProviderId: zendesk.ID, SettingsVersion: zendesk.SettingsVersion, Id: "example", Access: integrations.ByCredentials(credentials)}, TopicId: "tickets",
			Url: address, Active: true,
		})
		require.ErrorContains(t, err, "failed")
		assert.Empty(t, h.changes)
	})
}

func TestAnAnswerThatIsNoListIsAnIssue(t *testing.T) {
	against(t, func() *hooks { return &hooks{answers: map[string]any{"GET /api/v2/webhooks": object{}}} },
		func(t *testing.T, executor integrations.Executor, h *hooks) {
			want := refusedWith(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)
			assert.Empty(t, cmp.Diff(want, subscribe(t, executor, true), protocmp.Transform()))
			assert.Empty(t, h.changes)
		})
}

// limit is how Zendesk refuses one webhook more than the account may have.
var limit = object{"errors": list{object{"code": "WebhookLimitExceeded", "title": "Webhook Limit Exceeded"}}}

func TestTheLimitOfWebhooksIsNoRefusedPermission(t *testing.T) {
	against(t, func() *hooks {
		return &hooks{refused: map[string]int{"POST /api/v2/webhooks": 403}, refusal: limit}
	}, func(t *testing.T, executor integrations.Executor, h *hooks) {
		want := refusedWith(v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED)
		assert.Empty(t, cmp.Diff(want, subscribe(t, executor, true), protocmp.Transform()))
		assert.Empty(t, h.changes)
	})
}

// At the limit our own webhook that lacks an event makes room for the new one.
func TestAtTheLimitAnOutdatedWebhookMakesRoom(t *testing.T) {
	against(t, func() *hooks { return &hooks{list: []hook{partial()}, room: 1, refusal: limit} },
		func(t *testing.T, executor integrations.Executor, h *hooks) {
			assert.Empty(t, cmp.Diff(signedWith("secret-new1"), subscribe(t, executor, true), protocmp.Transform()))
			assert.Equal(t, []string{"delete partial", "create new1"}, h.changes)
		})
}

// connected is the check of an account that is read, with what it says of the ticket events.
func connected(availability v1.CheckState, issue *v1.Issue) *v1.CheckConnectionResponse {
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: "example",
		SubscriptionTopics: []*v1.ResourceAccess{{Id: "tickets", Availability: availability, Issue: issue}},
	}
}

// A request for the webhook scopes that fails says nothing about the access already proven.
func TestAFailedWebhookTokenLeavesTheAccountConnected(t *testing.T) {
	for name, test := range map[string]struct {
		refused map[string]int
		hangs   string
		issue   v1.IssueKind
	}{
		"unanswered": {hangs: scopes, issue: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"throttled":  {refused: map[string]int{scopes: 429}, issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		t.Run(name, func(t *testing.T) {
			against(t, func() *hooks { return &hooks{refused: test.refused, hangs: test.hangs} },
				func(t *testing.T, executor integrations.Executor, h *hooks) {
					ctx, cancel := context.WithTimeout(t.Context(), time.Second)
					defer cancel()
					want := connected(v1.CheckState_CHECK_STATE_UNKNOWN, &v1.Issue{Kind: test.issue})
					assert.Empty(t, cmp.Diff(want, checkWithin(ctx, t, executor, credentials), protocmp.Transform()))
					assert.Empty(t, h.changes)
				})
		})
	}
}

// A client limited to reading users still connects, without the ticket events.
func TestTheCheckTellsWhetherWebhooksCanBeManaged(t *testing.T) {
	for name, test := range map[string]struct {
		refused map[string]int
		want    *v1.CheckConnectionResponse
	}{
		"they can": {nil, connected(v1.CheckState_CHECK_STATE_AVAILABLE, nil)},
		"a narrow client": {
			map[string]int{scopes: 400}, connected(v1.CheckState_CHECK_STATE_UNAVAILABLE, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}),
		},
	} {
		t.Run(name, func(t *testing.T) {
			against(t, func() *hooks { return &hooks{refused: test.refused} },
				func(t *testing.T, executor integrations.Executor, h *hooks) {
					assert.Empty(t, cmp.Diff(test.want, check(t, executor, credentials), protocmp.Transform()))
					assert.Equal(t, []string{"users:read", scopes}, h.scopes)
					assert.Empty(t, h.changes)
				})
		})
	}
}

// Before a subscription has returned a secret, nothing is taken for Zendesk's.
func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"signingSecret": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *desk { return &desk{} }, func(t *testing.T, executor integrations.Executor, _ *desk) {
				// Anyone can sign with an empty key.
				req := delivery("", time.Now(), ticket("created", object{}))
				req.Settings = settings
				reply, err := executor.VerifyCallback(t.Context(), req)
				require.NoError(t, err)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}
