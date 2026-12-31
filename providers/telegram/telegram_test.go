package telegram_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/telegram"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestTelegramIdentifiesBot(t *testing.T) {
	const firstToken = "123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	const secondToken = "456:BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/bot" + firstToken + "/getMe":
			_, _ = io.WriteString(w, `{"ok":true,"result":{"id":123,"is_bot":true,"username":"fixture_bot"}}`)
		case "/bot" + secondToken + "/getMe":
			_, _ = io.WriteString(w, `{"ok":true,"result":{"id":456,"is_bot":true,"username":"second_bot"}}`)
		default:
			t.Error("unexpected Bot API path")
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fixture.Close)
	registry := executor.NewRegistry()
	if err := registry.Register(telegram.New(fixture.Client(), fixture.URL)); err != nil {
		t.Fatal(err)
	}
	for _, executor := range []integrations.Executor{registry, integrationstest.Remote(t, registry)} {
		for _, account := range []struct{ token, id, username string }{
			{firstToken, "123", "fixture_bot"}, {secondToken, "456", "second_bot"},
		} {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: telegram.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"token": account.token})},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || report.GetAccountId() != account.id ||
				len(report.GetFeatures()) != 1 || report.GetFeatures()[0].GetUseSettings()["username"] != account.username {
				t.Fatalf("check returned %v, %v", report, err)
			}
		}
	}
}

func TestTelegramLeavesAnotherWebhookAndAuthenticatesUpdates(t *testing.T) {
	const secret = "hook-secret"
	const body = `{"update_id":103,"callback_query":{"id":"pressed-6","from":{"id":21},"message":{"message_id":6,"chat":{"id":42,"type":"private"}},"data":"unsubscribe"}}`
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/answerCallbackQuery") {
					var reply struct {
						CallbackID string `json:"callback_query_id"`
					}
					if err := json.NewDecoder(r.Body).Decode(&reply); err != nil || reply.CallbackID != "pressed-6" {
						t.Error("acknowledgement did not carry the incoming query ID")
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"ok":true,"result":true}`)
					return
				}
				if !strings.HasSuffix(r.URL.Path, "/getWebhookInfo") {
					t.Error("executor attempted to mutate another owner's webhook")
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true,"result":{"url":"https://example.com/other"}}`))
			}))
			defer fixture.Close()
			registry := executor.NewRegistry()
			if err := registry.Register(telegram.New(fixture.Client(), fixture.URL)); err != nil {
				t.Fatal(err)
			}
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			released, err := executor.ConfigureHook(t.Context(), &v1.ConfigureHookRequest{
				Account:    &v1.Account{ProviderId: telegram.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"token": "123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"})},
				Capability: v1.Capability_CAPABILITY_TELEGRAM_BOT, Action: v1.HookAction_HOOK_ACTION_RELEASE,
				Url: "https://example.com/our-hook",
			})
			if err != nil || released.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED || released.GetRegistered() {
				t.Fatalf("release returned %v, %v", released, err)
			}
			req := &v1.VerifyCallbackRequest{
				Account: &v1.Account{ProviderId: telegram.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"secret": secret})}, Method: http.MethodPost, Body: []byte(body),
				Headers: []*v1.CallbackHeader{{Name: telegram.SecretHeader, Values: [][]byte{[]byte("other-secret")}}},
			}
			denied, err := executor.VerifyCallback(t.Context(), req)
			if err != nil || denied.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC || len(denied.GetTelegramUpdates().GetUpdates()) != 0 {
				t.Fatalf("wrong hook credentials produced outcome %v and %d facts, %v", denied.GetOutcome(), len(denied.GetTelegramUpdates().GetUpdates()), err)
			}
			req.Headers[0].Values[0] = []byte(secret)
			verified, err := executor.VerifyCallback(t.Context(), req)
			if err != nil || verified.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(verified.GetTelegramUpdates().GetUpdates()) != 1 {
				t.Fatalf("valid hook produced outcome %v and %d facts, %v", verified.GetOutcome(), len(verified.GetTelegramUpdates().GetUpdates()), err)
			}
			fact := verified.GetTelegramUpdates().GetUpdates()[0]
			if fact.GetEventId() != "103" || fact.GetDestination() != "21" || fact.GetChatId() != "42" ||
				fact.GetMessageId() != "6" || fact.GetCallbackId() != "pressed-6" || fact.GetPayload() != "unsubscribe" {
				t.Fatal("verified update did not preserve the button press and message identity")
			}
			acknowledged, err := executor.AcknowledgeTelegram(t.Context(), &v1.AcknowledgeTelegramRequest{
				Account:    &v1.Account{ProviderId: telegram.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"token": "123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"})},
				CallbackId: fact.GetCallbackId(),
			})
			if err != nil || acknowledged.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
				t.Fatalf("acknowledgement returned %v, %v", acknowledged, err)
			}
		})
	}
}

func TestTelegramChecksOnlyTheExpectedWebhook(t *testing.T) {
	const token = "123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	const expected = "https://example.com/our-hook"
	for _, tc := range []struct {
		name, result string
		want         v1.HookState
	}{
		{"match", `{"ok":true,"result":{"url":"https://example.com/our-hook"}}`, v1.HookState_HOOK_STATE_VERIFIED},
		{"other", `{"ok":true,"result":{"url":"https://example.com/other"}}`, v1.HookState_HOOK_STATE_SETUP_REQUIRED},
		{"missing", `{"ok":true,"result":{"url":""}}`, v1.HookState_HOOK_STATE_SETUP_REQUIRED},
		{"unknown", `{"ok":false,"error_code":503}`, v1.HookState_HOOK_STATE_UNSPECIFIED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/bot" + token + "/getMe":
					_, _ = w.Write([]byte(`{"ok":true,"result":{"id":123,"is_bot":true,"username":"fixture_bot"}}`))
				case "/bot" + token + "/getWebhookInfo":
					_, _ = w.Write([]byte(tc.result))
				default:
					t.Error("unexpected Bot API operation")
					http.NotFound(w, r)
				}
			}))
			defer fixture.Close()
			registry := executor.NewRegistry()
			if err := registry.Register(telegram.New(fixture.Client(), fixture.URL)); err != nil {
				t.Fatal(err)
			}
			for _, executor := range []integrations.Executor{registry, integrationstest.Remote(t, registry)} {
				report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					Account:         &v1.Account{ProviderId: telegram.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"token": token})},
					ExpectedHookUrl: expected,
				})
				if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || len(report.GetFeatures()) != 1 || report.GetFeatures()[0].GetHookState() != tc.want {
					t.Fatalf("check returned %v, %v", report, err)
				}
			}
		})
	}
}

func TestTelegramConfiguresItsWebhookThroughTheHookOperation(t *testing.T) {
	const token = "123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	const hookURL = "https://example.com/hooks/abc"
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			var set, deleted bool
			var secret, dropped string
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/bot" + token + "/setWebhook":
					_ = r.ParseForm()
					body, _ := io.ReadAll(r.Body)
					set, secret, dropped = true, string(body), r.URL.Query().Get("drop_pending_updates")
					_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
				case "/bot" + token + "/getWebhookInfo":
					var current string
					if set {
						current = hookURL
					}
					_, _ = w.Write([]byte(`{"ok":true,"result":{"url":"` + current + `"}}`))
				case "/bot" + token + "/deleteWebhook":
					deleted = true
					_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
				default:
					t.Errorf("unexpected Bot API path %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer fixture.Close()
			registry := executor.NewRegistry()
			if err := registry.Register(telegram.New(fixture.Client(), fixture.URL)); err != nil {
				t.Fatal(err)
			}
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			request := &v1.ConfigureHookRequest{
				Account:    &v1.Account{ProviderId: telegram.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"token": token})},
				Capability: v1.Capability_CAPABILITY_TELEGRAM_BOT, Action: v1.HookAction_HOOK_ACTION_REGISTER,
				Url: hookURL, Secret: "hook-secret", DiscardPending: true,
			}
			reply, err := executor.ConfigureHook(t.Context(), request)
			if err != nil || !reply.GetRegistered() || reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED || !set {
				t.Fatalf("registration answered %v, %v (set %v)", reply, err, set)
			}
			if !strings.Contains(secret, "hook-secret") || !strings.Contains(secret, hookURL) || !strings.Contains(secret, "true") {
				t.Errorf("the webhook call did not carry the URL, the secret and the discard (%s, %q)", secret, dropped)
			}
			request.Action = v1.HookAction_HOOK_ACTION_RELEASE
			reply, err = executor.ConfigureHook(t.Context(), request)
			if err != nil || reply.GetRegistered() || reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED || !deleted {
				t.Fatalf("release answered %v, %v (deleted %v)", reply, err, deleted)
			}
		})
	}
}

func TestTelegramCannotTakeAForeignHook(t *testing.T) {
	const token = "123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot"+token+"/getWebhookInfo" {
			t.Errorf("unexpected write to %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"url":"https://other.example/hook"}}`))
	}))
	defer fixture.Close()
	registry := executor.NewRegistry()
	if err := registry.Register(telegram.New(fixture.Client(), fixture.URL)); err != nil {
		t.Fatal(err)
	}
	for _, executor := range []integrations.Executor{registry, integrationstest.Remote(t, registry)} {
		reply, err := executor.ConfigureHook(t.Context(), &v1.ConfigureHookRequest{
			Account: &v1.Account{ProviderId: telegram.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"token": token})},
			Action:  v1.HookAction_HOOK_ACTION_REGISTER, Url: "https://example.com/hooks/abc",
		})
		if err != nil || reply.GetRegistered() || reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
			t.Fatalf("want the foreign route left alone, got %v, %v", reply, err)
		}
	}
}

func TestTelegramHookOperationSaysWhyItFailed(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		want   v1.IssueKind
	}{
		"refused token": {401, `{"ok":false,"error_code":401,"description":"Unauthorized"}`, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"another call at the same time": {
			409, `{"ok":false,"error_code":409,"description":"Conflict: terminated by other setWebhook"}`,
			v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer fixture.Close()
			registry := executor.NewRegistry()
			if err := registry.Register(telegram.New(fixture.Client(), fixture.URL)); err != nil {
				t.Fatal(err)
			}
			for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
				reply, err := executor.ConfigureHook(t.Context(), &v1.ConfigureHookRequest{
					Account: &v1.Account{ProviderId: telegram.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"token": "123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"})},
					Action:  v1.HookAction_HOOK_ACTION_REGISTER, Url: "https://example.com/hooks/abc",
				})
				if err != nil || reply.GetIssue().GetKind() != tc.want || reply.GetRegistered() {
					t.Errorf("%s: want %v, got %v, %v", mode, tc.want, reply, err)
				}
			}
		})
	}
}

func TestTelegramSendChecksProviderAndVersion(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(telegram.New(http.DefaultClient, "http://127.0.0.1:1")); err != nil {
		t.Fatal(err)
	}
	for _, executor := range []integrations.Executor{registry, integrationstest.Remote(t, registry)} {
		for _, target := range []struct {
			provider string
			version  uint32
		}{{"other", 1}, {telegram.ID, 2}} {
			out, err := executor.SendTelegram(t.Context(), &v1.SendTelegramRequest{
				Account: &v1.Account{
					ProviderId: target.provider, SettingsVersion: target.version,
					Access: integrations.ByCredentials(map[string]string{"token": "123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}),
				},
				ChatId: "42",
			})
			if err != nil || out.GetResult().GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER {
				t.Fatalf("a request naming an unsupported Provider or settings version returned %v, %v", out, err)
			}
		}
	}
}

func TestTelegramSendDoesNotReplayWhenTheResponseIsLost(t *testing.T) {
	var attempts atomic.Int32
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		var message struct {
			ChatID int64  `json:"chat_id"`
			Text   string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&message); err != nil || message.ChatID != 42 || message.Text != "hello" {
			t.Error("send did not preserve the chat and message text")
		}
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	t.Cleanup(fixture.Close)
	registry := executor.NewRegistry()
	if err := registry.Register(telegram.New(fixture.Client(), fixture.URL)); err != nil {
		t.Fatal(err)
	}
	for _, executor := range []integrations.Executor{registry, integrationstest.Remote(t, registry)} {
		attempts.Store(0)
		out, err := executor.SendTelegram(t.Context(), &v1.SendTelegramRequest{
			Account: &v1.Account{ProviderId: telegram.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"token": "123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"})}, ChatId: "42", Text: "hello",
		})
		if err != nil || out.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED || attempts.Load() != 1 {
			t.Fatalf("send returned %v, %v after %d attempts", out, err, attempts.Load())
		}
	}
}

func TestTelegramAnswerThatLeavesASendOpenIsUnconfirmed(t *testing.T) {
	want := &v1.SendResult{
		Outcome:    v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED,
		Diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
	}
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"says nothing":     {200, `{}`},
		"timeout":          {408, `{"ok":false,"error_code":408,"description":"Example"}`},
		"conflict":         {409, `{"ok":false,"error_code":409,"description":"Example"}`},
		"canceled request": {499, `{"ok":false,"error_code":499,"description":"Example"}`},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(fixture.Close)
			registry := executor.NewRegistry()
			if err := registry.Register(telegram.New(fixture.Client(), fixture.URL)); err != nil {
				t.Fatal(err)
			}
			for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
				out, err := executor.SendTelegram(t.Context(), &v1.SendTelegramRequest{
					Account: &v1.Account{ProviderId: telegram.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"token": "123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"})}, ChatId: "42", Text: "hello",
				})
				if err != nil || !proto.Equal(out.GetResult(), want) {
					t.Errorf("%s: the send returned %v, %v", mode, out, err)
				}
			}
		})
	}
}

func TestTelegramSaysWhomARefusalConcerns(t *testing.T) {
	const token = "123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	answer := func(code int, description string) string {
		return fmt.Sprintf(`{"ok":false,"error_code":%d,"description":%q}`, code, description)
	}
	refused := func(diagnostic v1.Diagnostic, kind v1.FailureKind, code int32) *v1.SendResult {
		return &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind, ErrorCode: code}
	}
	throttled := refused(v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED, 429)
	throttled.RetryAfter = &durationpb.Duration{Seconds: 35}
	const destination, unknown = v1.FailureKind_FAILURE_KIND_DESTINATION, v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED
	for name, tc := range map[string]struct {
		body string
		want *v1.SendResult
	}{
		"blocked":              {answer(403, "Forbidden: bot was blocked by the user"), refused(v1.Diagnostic_DIAGNOSTIC_BOT_BLOCKED, destination, 403)},
		"deactivated":          {answer(403, "Forbidden: user is deactivated"), refused(v1.Diagnostic_DIAGNOSTIC_USER_DEACTIVATED, destination, 403)},
		"removed from a group": {answer(403, "Forbidden: bot was kicked from the group chat"), refused(unknown, destination, 403)},
		"no such chat":         {answer(400, "Bad Request: chat not found"), refused(v1.Diagnostic_DIAGNOSTIC_CHAT_NOT_FOUND, destination, 400)},
		"broken markup": {
			answer(400, "Bad Request: can't parse entities: Unsupported start tag"),
			refused(v1.Diagnostic_DIAGNOSTIC_CANNOT_PARSE_ENTITIES, v1.FailureKind_FAILURE_KIND_CONTENT, 400),
		},
		"another bad request": {answer(400, "Bad Request: BUTTON_URL_INVALID"), refused(unknown, v1.FailureKind_FAILURE_KIND_VALIDATION, 400)},
		"a revoked token":     {answer(401, "Unauthorized"), refused(v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION, 401)},
		"too many messages": {
			`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 35","parameters":{"retry_after":35}}`, throttled,
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(int(tc.want.GetErrorCode()))
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(fixture.Close)
			registry := executor.NewRegistry()
			if err := registry.Register(telegram.New(fixture.Client(), fixture.URL)); err != nil {
				t.Fatal(err)
			}
			account := &v1.Account{ProviderId: telegram.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"token": token})}
			for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
				sent, err := executor.SendTelegram(t.Context(), &v1.SendTelegramRequest{Account: account, ChatId: "42", Text: "hello"})
				if err != nil || !proto.Equal(sent.GetResult(), tc.want) {
					t.Errorf("%s: the send returned %v, %v", mode, sent, err)
				}
				acknowledged, err := executor.AcknowledgeTelegram(t.Context(), &v1.AcknowledgeTelegramRequest{Account: account, CallbackId: "pressed-6"})
				if err != nil || !proto.Equal(acknowledged.GetResult(), tc.want) {
					t.Errorf("%s: the acknowledgement returned %v, %v", mode, acknowledged, err)
				}
			}
		})
	}
}

// What Telegram was never asked has no code of Telegram's.
func TestTelegramIsNotAskedWithABadTokenOrChat(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(telegram.New(http.DefaultClient, "http://127.0.0.1:1")); err != nil {
		t.Fatal(err)
	}
	for _, executor := range []integrations.Executor{registry, integrationstest.Remote(t, registry)} {
		for _, tc := range []struct {
			token, chat string
			diagnostic  v1.Diagnostic
			kind        v1.FailureKind
		}{
			{"not a token", "42", v1.Diagnostic_DIAGNOSTIC_INVALID_TOKEN, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
			{"123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", "somebody", v1.Diagnostic_DIAGNOSTIC_INVALID_CHAT, v1.FailureKind_FAILURE_KIND_DESTINATION},
		} {
			out, err := executor.SendTelegram(t.Context(), &v1.SendTelegramRequest{
				Account: &v1.Account{ProviderId: telegram.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"token": tc.token})},
				ChatId:  tc.chat, Text: "hello",
			})
			want := &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: tc.diagnostic, FailureKind: tc.kind}
			if err != nil || !proto.Equal(out.GetResult(), want) {
				t.Errorf("got %v, %v", out, err)
			}
		}
	}
}

func TestTelegramNamesASentMessageAsItsUpdatesDo(t *testing.T) {
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":6,"date":1767052800,"chat":{"id":42,"type":"private"}}}`)
	}))
	t.Cleanup(fixture.Close)
	registry := executor.NewRegistry()
	if err := registry.Register(telegram.New(fixture.Client(), fixture.URL)); err != nil {
		t.Fatal(err)
	}
	for _, executor := range []integrations.Executor{registry, integrationstest.Remote(t, registry)} {
		out, err := executor.SendTelegram(t.Context(), &v1.SendTelegramRequest{
			Account: &v1.Account{ProviderId: telegram.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"token": "123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"})}, ChatId: "42", Text: "hello",
		})
		if err != nil || out.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED || out.GetMessageId() != "6" {
			t.Fatalf("send returned %v, %v", out, err)
		}
	}
}
