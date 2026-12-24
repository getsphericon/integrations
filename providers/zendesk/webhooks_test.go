package zendesk_test

import (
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
)

const address = "https://example.com/hook"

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
// to change. Each webhook is signed with "secret-" and its id.
type hooks struct {
	t       *testing.T
	list    []hook
	made    int
	changes []string
	scopes  []string
	refused map[string]int
}

func (h *hooks) RoundTrip(req *http.Request) (*http.Response, error) {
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
	if status := h.refused[call]; status != 0 {
		return answer(status, map[string]string{"error": "refused"})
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
	case req.Header.Get("Authorization") != "Bearer example-token":
		return nil, fmt.Errorf("unexpected token")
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
	h.t.Errorf("unexpected call %s", call)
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
			h.t = t
			run(t, executorOf(t, mode, &http.Client{Transport: h}), h)
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool) *v1.TopicSubscriptionResponse {
	t.Helper()
	response, err := executor.(integrations.TopicSubscriber).SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		ProviderId: zendesk.ID, SettingsVersion: zendesk.SettingsVersion, AccountId: "example", TopicId: "tickets",
		Url: address, Active: active, Credentials: credentials,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func signedWith(t *testing.T, response *v1.TopicSubscriptionResponse, want string) {
	t.Helper()
	if response.GetIssue() != 0 || response.GetVerificationSettings()["signingSecret"] != want {
		t.Fatalf("response = %v", response)
	}
}

func changed(t *testing.T, h *hooks, want ...string) {
	t.Helper()
	if !slices.Equal(h.changes, want) {
		t.Errorf("changes = %v, want %v", h.changes, want)
	}
}

func TestASubscriptionKeepsOneWebhook(t *testing.T) {
	other := ticketHook("other", "https://example.com/elsewhere", "active")
	against(t, func() *hooks { return &hooks{list: []hook{other}} },
		func(t *testing.T, executor integrations.Executor, h *hooks) {
			signedWith(t, subscribe(t, executor, true), "secret-new1")
			made := h.list[1]
			if made.Endpoint != address || made.Status != "active" || made.HTTPMethod != http.MethodPost || made.RequestFormat != "json" ||
				!slices.Equal(made.Subscriptions, []string{"zen:event-type:ticket.created", "zen:event-type:ticket.status_changed"}) {
				t.Errorf("webhook = %+v", made)
			}
			if !slices.Equal(h.scopes, []string{"webhooks:read webhooks:write"}) {
				t.Errorf("scopes = %v", h.scopes)
			}
			signedWith(t, subscribe(t, executor, true), "secret-new1")
			changed(t, h, "create new1")

			h.list[1].Status = "inactive"
			signedWith(t, subscribe(t, executor, true), "secret-new1")
			changed(t, h, "create new1", "active new1")

			h.list = []hook{other}
			signedWith(t, subscribe(t, executor, true), "secret-new2")
			changed(t, h, "create new1", "active new1", "create new2")

			for range 2 {
				if response := subscribe(t, executor, false); response.GetIssue() != 0 || len(response.GetVerificationSettings()) != 0 {
					t.Errorf("response = %v", response)
				}
			}
			changed(t, h, "create new1", "active new1", "create new2", "delete new2")
			if len(h.list) != 1 || h.list[0].ID != "other" {
				t.Errorf("webhooks = %+v", h.list)
			}
		})
}

// Of several webhooks of the address the active one that sends every event stays.
func TestOtherWebhooksOfTheAddressAreRemoved(t *testing.T) {
	partial := ticketHook("partial", address, "active")
	partial.Subscriptions = partial.Subscriptions[:1]
	against(t, func() *hooks {
		return &hooks{list: []hook{partial, ticketHook("off", address, "inactive"), ticketHook("on", address, "active")}}
	}, func(t *testing.T, executor integrations.Executor, h *hooks) {
		signedWith(t, subscribe(t, executor, true), "secret-on")
		changed(t, h, "delete partial", "delete off")
	})
	against(t, func() *hooks { return &hooks{list: []hook{partial}} },
		func(t *testing.T, executor integrations.Executor, h *hooks) {
			signedWith(t, subscribe(t, executor, true), "secret-new1")
			changed(t, h, "create new1", "delete partial")
		})
}

func TestARefusedSubscriptionIsAnIssue(t *testing.T) {
	for name, test := range map[string]struct {
		refused map[string]int
		issue   v1.CheckIssue
	}{
		"a narrow client":   {map[string]int{"webhooks:read webhooks:write": 400}, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED},
		"not allowed":       {map[string]int{"POST /api/v2/webhooks": 403}, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED},
		"a refused address": {map[string]int{"POST /api/v2/webhooks": 400}, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED},
		"throttled":         {map[string]int{"GET /api/v2/webhooks": 429}, v1.CheckIssue_CHECK_ISSUE_THROTTLED},
		"no secret shown":   {map[string]int{"GET /api/v2/webhooks/new1/signing_secret": 503}, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			against(t, func() *hooks { return &hooks{refused: test.refused} },
				func(t *testing.T, executor integrations.Executor, _ *hooks) {
					response := subscribe(t, executor, true)
					if response.GetIssue() != test.issue || len(response.GetVerificationSettings()) != 0 {
						t.Errorf("response = %v", response)
					}
				})
		})
	}
}

// A client limited to reading users still connects, without the ticket events.
func TestTheCheckTellsWhetherWebhooksCanBeManaged(t *testing.T) {
	for want, refused := range map[v1.CheckState]map[string]int{
		v1.CheckState_CHECK_STATE_AVAILABLE:   nil,
		v1.CheckState_CHECK_STATE_UNAVAILABLE: {"webhooks:read webhooks:write": 400},
	} {
		against(t, func() *hooks { return &hooks{refused: refused} },
			func(t *testing.T, executor integrations.Executor, _ *hooks) {
				report := check(t, executor, credentials)
				topics := report.GetSubscriptionTopics()
				if report.GetIssue() != 0 || len(topics) != 1 || topics[0].GetId() != "tickets" || topics[0].GetAvailability() != want {
					t.Errorf("report = %v", report)
				}
			})
	}
}

// Before a subscription has returned a secret, nothing is taken for Zendesk's.
func TestWithoutASecretNoDeliveryIsAuthentic(t *testing.T) {
	each(t, func() *desk { return &desk{} }, func(t *testing.T, executor integrations.Executor, _ *desk) {
		reply, err := executor.(integrations.CallbackExecutor).VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
			ProviderId: zendesk.ID, SettingsVersion: zendesk.SettingsVersion, Method: http.MethodPost, Url: address,
			Body: []byte(ticket("created", `{}`)),
			Headers: []*v1.CallbackHeader{
				{Name: "X-Zendesk-Webhook-Signature", Values: [][]byte{[]byte("forged")}},
				{Name: "X-Zendesk-Webhook-Signature-Timestamp", Values: [][]byte{[]byte(time.Now().UTC().Format(time.RFC3339))}},
			},
		})
		if err != nil || reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC {
			t.Fatalf("reply = %v, %v", reply, err)
		}
	})
}
