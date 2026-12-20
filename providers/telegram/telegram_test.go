package telegram_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/telegram"
)

func TestTelegramIdentifiesBot(t *testing.T) {
	const token = "123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot"+token+"/getMe" {
			t.Errorf("unexpected Bot API path")
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"id":123,"is_bot":true,"username":"fixture_bot"}}`))
	}))
	defer fixture.Close()
	registry := integrations.NewRegistry()
	if err := registry.Register(telegram.New(fixture.Client(), fixture.URL)); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			out, err := executor.(integrations.TelegramExecutor).Telegram(context.Background(), &v1.TelegramRequest{
				ProviderId: telegram.ID, Credentials: map[string]string{"token": token}, Operation: &v1.TelegramRequest_Identify{Identify: &v1.TelegramIdentify{}},
			})
			if err != nil || out.GetBotId() != 123 || out.GetUsername() != "fixture_bot" {
				t.Fatalf("identify returned %v, %v", out, err)
			}
			report, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				ProviderId: telegram.ID, SettingsVersion: 1, Credentials: map[string]string{"token": token},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
	}
}

func TestTelegramLeavesAnotherWebhookAndAuthenticatesUpdates(t *testing.T) {
	const secret = "hook-secret"
	const body = `{"update_id":103,"message":{"message_id":6,"chat":{"id":42,"type":"private"},"from":{"id":21},"text":"reply"}}`
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/getWebhookInfo") {
					t.Error("executor attempted to mutate another owner's webhook")
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true,"result":{"url":"https://example.com/other"}}`))
			}))
			defer fixture.Close()
			registry := integrations.NewRegistry()
			if err := registry.Register(telegram.New(fixture.Client(), fixture.URL)); err != nil {
				t.Fatal(err)
			}
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			ops := executor.(integrations.TelegramExecutor)
			released, err := ops.Telegram(t.Context(), &v1.TelegramRequest{
				ProviderId: telegram.ID, Credentials: map[string]string{"token": "123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"},
				Operation: &v1.TelegramRequest_Release{Release: &v1.TelegramRelease{
					ExpectedUrl: "https://example.com/our-hook",
				}},
			})
			if err != nil || released.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
				t.Fatalf("release returned %v, %v", released.GetOutcome(), err)
			}
			callbacks := executor.(integrations.CallbackExecutor)
			req := &v1.VerifyCallbackRequest{
				ProviderId: telegram.ID, Method: http.MethodPost, Body: []byte(body),
				Credentials: map[string]string{"secret": secret},
				Headers:     []*v1.CallbackHeader{{Name: telegram.SecretHeader, Values: [][]byte{[]byte("other-secret")}}},
			}
			denied, err := callbacks.VerifyCallback(t.Context(), req)
			if err != nil || denied.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC || len(denied.GetTelegramUpdates().GetUpdates()) != 0 {
				t.Fatalf("wrong hook credentials produced outcome %v and %d facts, %v", denied.GetOutcome(), len(denied.GetTelegramUpdates().GetUpdates()), err)
			}
			req.Headers[0].Values[0] = []byte(secret)
			verified, err := callbacks.VerifyCallback(t.Context(), req)
			if err != nil || verified.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(verified.GetTelegramUpdates().GetUpdates()) != 1 {
				t.Fatalf("valid hook produced outcome %v and %d facts, %v", verified.GetOutcome(), len(verified.GetTelegramUpdates().GetUpdates()), err)
			}
			fact := verified.GetTelegramUpdates().GetUpdates()[0]
			if fact.GetEventId() != "103" || fact.GetDestination() != "21" || fact.GetChatId() != "42" || fact.GetText() != "reply" {
				t.Error("verified update did not preserve the reply and destination")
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
			registry := integrations.NewRegistry()
			if err := registry.Register(telegram.New(fixture.Client(), fixture.URL)); err != nil {
				t.Fatal(err)
			}
			for _, executor := range []integrations.Executor{registry, integrationstest.Remote(t, registry)} {
				report, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					ProviderId: telegram.ID, SettingsVersion: 1, Credentials: map[string]string{"token": token},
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
					_, _ = w.Write([]byte(`{"ok":true,"result":{"url":"` + hookURL + `"}}`))
				case "/bot" + token + "/deleteWebhook":
					deleted = true
					_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
				default:
					t.Errorf("unexpected Bot API path %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer fixture.Close()
			registry := integrations.NewRegistry()
			if err := registry.Register(telegram.New(fixture.Client(), fixture.URL)); err != nil {
				t.Fatal(err)
			}
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			hook := executor.(integrations.HookConfigurer)
			request := &v1.ConfigureHookRequest{
				ProviderId: telegram.ID, SettingsVersion: 1, Credentials: map[string]string{"token": token},
				Capability: v1.Capability_CAPABILITY_TELEGRAM_BOT, Action: v1.HookAction_HOOK_ACTION_REGISTER,
				Url: hookURL, Secret: "hook-secret", DiscardPending: true,
			}
			reply, err := hook.ConfigureHook(t.Context(), request)
			if err != nil || !reply.GetRegistered() || reply.GetIssue() != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED || !set {
				t.Fatalf("registration answered %v, %v (set %v)", reply, err, set)
			}
			if !strings.Contains(secret, "hook-secret") || !strings.Contains(secret, hookURL) || !strings.Contains(secret, "true") {
				t.Errorf("the webhook call did not carry the URL, the secret and the discard (%s, %q)", secret, dropped)
			}
			request.Action = v1.HookAction_HOOK_ACTION_RELEASE
			reply, err = hook.ConfigureHook(t.Context(), request)
			if err != nil || reply.GetRegistered() || reply.GetIssue() != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED || !deleted {
				t.Fatalf("release answered %v, %v (deleted %v)", reply, err, deleted)
			}
		})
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
	reply, err := adapter.ConfigureHook(t.Context(), &v1.ConfigureHookRequest{
		ProviderId: telegram.ID, SettingsVersion: 1, Credentials: map[string]string{"token": "123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"},
		Action: v1.HookAction_HOOK_ACTION_REGISTER, Url: "https://example.com/hooks/abc",
	})
	if err != nil || reply.GetIssue() != v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS || reply.GetRegistered() {
		t.Fatalf("want invalid credentials, got %v, %v", reply, err)
	}
}

func TestTelegramOperationIsRoutedByProviderID(t *testing.T) {
	registry := integrations.NewRegistry()
	if err := registry.Register(telegram.New(http.DefaultClient, "http://127.0.0.1:1")); err != nil {
		t.Fatal(err)
	}
	out, err := registry.Telegram(t.Context(), &v1.TelegramRequest{
		ProviderId: "other", Credentials: map[string]string{"token": "123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"},
		Operation: &v1.TelegramRequest_Identify{Identify: &v1.TelegramIdentify{}},
	})
	if err != nil || out.GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER {
		t.Fatalf("a request naming another Provider returned %v, %v", out, err)
	}
}
