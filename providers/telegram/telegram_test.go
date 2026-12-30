package telegram_test

import (
	"encoding/json"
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
			if err != nil || acknowledged.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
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

func TestTelegramHookOperationReportsARefusedToken(t *testing.T) {
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized"}`))
	}))
	defer fixture.Close()
	adapter := telegram.New(fixture.Client(), fixture.URL)
	reply, err := adapter.Hooks.ConfigureHook(t.Context(), &v1.ConfigureHookRequest{
		Account: &v1.Account{ProviderId: telegram.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"token": "123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"})},
		Action:  v1.HookAction_HOOK_ACTION_REGISTER, Url: "https://example.com/hooks/abc",
	})
	if err != nil || reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || reply.GetRegistered() {
		t.Fatalf("want invalid credentials, got %v, %v", reply, err)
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
			if err != nil || out.GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER {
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
		if err != nil || out.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED || attempts.Load() != 1 {
			t.Fatalf("send returned %v, %v after %d attempts", out, err, attempts.Load())
		}
	}
}

func TestTelegramAnswerThatSaysNothingLeavesASendUnconfirmed(t *testing.T) {
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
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
		if err != nil || out.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED {
			t.Fatalf("send returned %v, %v", out, err)
		}
	}
}
