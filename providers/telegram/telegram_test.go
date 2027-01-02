package telegram_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/telegram"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/durationpb"
)

const (
	token       = "123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	secondToken = "456:BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	hookURL     = "https://example.com/hooks/abc"
	foreignURL  = "https://example.com/other"
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// call is a call of a method of the Bot API with the token of a bot.
func call(token, method string) string { return "POST /bot" + token + "/" + method }

type reply struct {
	status int
	body   string
}

// done is the answer to a method that did what it was asked.
func done(result any) reply {
	return reply{http.StatusOK, jsontest.Of(object{"ok": true, "result": result})}
}

// failed is the answer to a method that did not, with the code that is its status too.
func failed(code int, description string) reply {
	return reply{code, jsontest.Of(object{"ok": false, "error_code": code, "description": description})}
}

func bot(id int, username string) reply {
	return done(object{"id": id, "is_bot": true, "username": username})
}

func webhook(address string) reply { return done(object{"url": address}) }

// service answers the calls of its routes in the Bot API's place and keeps what it was asked: a call and its body have
// the same index.
type service struct {
	routes map[string]reply
	calls  []string
	bodies []string
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	call, body := req.Method+" "+req.URL.RequestURI(), ""
	if req.Body != nil {
		content, _ := io.ReadAll(req.Body)
		body = string(content)
	}
	if req.URL.Scheme != "https" || req.URL.Host != "api.telegram.org" {
		call = "unexpected " + req.Method + " " + req.URL.Host
	}
	s.calls = append(s.calls, call)
	s.bodies = append(s.bodies, body)
	r, found := s.routes[call]
	if !found {
		r = failed(http.StatusNotFound, "Not Found")
	}
	return &http.Response{
		StatusCode: r.status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(r.body)), Request: req,
	}, nil
}

func registry(t *testing.T, s *service) *executor.Registry {
	t.Helper()
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(telegram.New(&http.Client{Transport: s}, "")))
	return registry
}

// each runs a test against the adapter embedded and over gRPC, with a service of its own that answers these methods
// of the bot with token.
func each(t *testing.T, methods map[string]reply, run func(t *testing.T, executor integrations.Executor, s *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := &service{routes: map[string]reply{}}
			for method, r := range methods {
				s.routes[call(token, method)] = r
			}
			embedded := registry(t, s)
			if mode == "grpc" {
				run(t, integrationstest.Remote(t, embedded), s)
				return
			}
			run(t, embedded, s)
		})
	}
}

func account(credentials map[string]string) *v1.Account {
	return &v1.Account{ProviderId: telegram.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}
}

func botAccount(token string) *v1.Account { return account(map[string]string{"token": token}) }

func check(t *testing.T, executor integrations.Executor, request *v1.CheckConnectionRequest) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), request)
	require.NoError(t, err)
	return report
}

func send(t *testing.T, executor integrations.Executor, account *v1.Account, chat string) *v1.SendTelegramResponse {
	t.Helper()
	response, err := executor.SendTelegram(t.Context(), &v1.SendTelegramRequest{Account: account, ChatId: chat, Text: "hello"})
	require.NoError(t, err)
	return response
}

func acknowledge(t *testing.T, executor integrations.Executor, callback string) *v1.AcknowledgeTelegramResponse {
	t.Helper()
	response, err := executor.AcknowledgeTelegram(t.Context(), &v1.AcknowledgeTelegramRequest{Account: botAccount(token), CallbackId: callback})
	require.NoError(t, err)
	return response
}

func configure(t *testing.T, executor integrations.Executor, action v1.HookAction) *v1.ConfigureHookResponse {
	t.Helper()
	response, err := executor.ConfigureHook(t.Context(), &v1.ConfigureHookRequest{
		Account: botAccount(token), Capability: v1.Capability_CAPABILITY_TELEGRAM_BOT, Action: action,
		Url: hookURL, Secret: "hook-secret", DiscardPending: true,
	})
	require.NoError(t, err)
	return response
}

func TestTelegramIdentifiesBot(t *testing.T) {
	for name, test := range map[string]struct{ token, id, username string }{
		"one bot":     {token, "123", "fixture_bot"},
		"another bot": {secondToken, "456", "second_bot"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, s *service) {
				s.routes[call(token, "getMe")] = bot(123, "fixture_bot")
				s.routes[call(secondToken, "getMe")] = bot(456, "second_bot")
				report := check(t, executor, &v1.CheckConnectionRequest{Account: botAccount(test.token)})
				assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
				assert.Equal(t, test.id, report.GetAccountId())
				require.Len(t, report.GetFeatures(), 1)
				assert.Equal(t, test.username, report.GetFeatures()[0].GetUseSettings()["username"])
				assert.Equal(t, []string{call(test.token, "getMe")}, s.calls)
			})
		})
	}
}

func TestTelegramChecksOnlyTheExpectedWebhook(t *testing.T) {
	for name, test := range map[string]struct {
		webhook reply
		want    v1.HookState
	}{
		"match":   {webhook(hookURL), v1.HookState_HOOK_STATE_VERIFIED},
		"other":   {webhook(foreignURL), v1.HookState_HOOK_STATE_SETUP_REQUIRED},
		"missing": {webhook(""), v1.HookState_HOOK_STATE_SETUP_REQUIRED},
		"unknown": {reply{http.StatusOK, `{"ok":false,"error_code":503}`}, v1.HookState_HOOK_STATE_UNSPECIFIED},
	} {
		t.Run(name, func(t *testing.T) {
			methods := map[string]reply{"getMe": bot(123, "fixture_bot"), "getWebhookInfo": test.webhook}
			each(t, methods, func(t *testing.T, executor integrations.Executor, s *service) {
				report := check(t, executor, &v1.CheckConnectionRequest{Account: botAccount(token), ExpectedHookUrl: hookURL})
				assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
				require.Len(t, report.GetFeatures(), 1)
				assert.Equal(t, test.want, report.GetFeatures()[0].GetHookState())
				assert.Equal(t, []string{call(token, "getMe"), call(token, "getWebhookInfo")}, s.calls)
			})
		})
	}
}

func TestTelegramConfiguresItsWebhookThroughTheHookOperation(t *testing.T) {
	methods := map[string]reply{"getWebhookInfo": webhook(""), "setWebhook": done(true), "deleteWebhook": done(true)}
	each(t, methods, func(t *testing.T, executor integrations.Executor, s *service) {
		registered := configure(t, executor, v1.HookAction_HOOK_ACTION_REGISTER)
		assert.Empty(t, cmp.Diff(&v1.ConfigureHookResponse{Registered: true}, registered, protocmp.Transform()))
		require.Equal(t, []string{call(token, "getWebhookInfo"), call(token, "setWebhook")}, s.calls)
		jsontest.Same(t, []byte(s.bodies[1]), jsontest.Of(object{
			"url": hookURL, "secret_token": "hook-secret", "drop_pending_updates": true,
			"allowed_updates": list{"message", "callback_query", "my_chat_member"},
		}))

		s.calls, s.routes[call(token, "getWebhookInfo")] = nil, webhook(hookURL)
		released := configure(t, executor, v1.HookAction_HOOK_ACTION_RELEASE)
		assert.Empty(t, cmp.Diff(&v1.ConfigureHookResponse{}, released, protocmp.Transform()))
		assert.Equal(t, []string{call(token, "getWebhookInfo"), call(token, "deleteWebhook")}, s.calls)
	})
}

func TestTelegramLeavesAForeignHookAlone(t *testing.T) {
	for name, action := range map[string]v1.HookAction{
		"register": v1.HookAction_HOOK_ACTION_REGISTER, "release": v1.HookAction_HOOK_ACTION_RELEASE,
	} {
		t.Run(name, func(t *testing.T) {
			methods := map[string]reply{"getWebhookInfo": webhook(foreignURL), "setWebhook": done(true), "deleteWebhook": done(true)}
			each(t, methods, func(t *testing.T, executor integrations.Executor, s *service) {
				response := configure(t, executor, action)
				assert.Empty(t, cmp.Diff(&v1.ConfigureHookResponse{HeldElsewhere: true}, response, protocmp.Transform()))
				assert.Equal(t, []string{call(token, "getWebhookInfo")}, s.calls)
			})
		})
	}
}

func TestTelegramHookOperationSaysWhyItFailed(t *testing.T) {
	for name, test := range map[string]struct {
		reply reply
		want  v1.IssueKind
	}{
		"refused token": {failed(401, "Unauthorized"), v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"another call at the same time": {
			failed(409, "Conflict: terminated by other setWebhook"), v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{"getWebhookInfo": test.reply}, func(t *testing.T, executor integrations.Executor, s *service) {
				response := configure(t, executor, v1.HookAction_HOOK_ACTION_REGISTER)
				assert.Equal(t, test.want, response.GetIssue().GetKind())
				assert.False(t, response.GetRegistered())
				assert.Equal(t, []string{call(token, "getWebhookInfo")}, s.calls)
			})
		})
	}
}

// sent is the answer to a message that Telegram takes.
var sent = done(object{"message_id": 6, "date": 1767052800, "chat": object{"id": 42, "type": "private"}})

func TestTelegramSendChecksProviderAndVersion(t *testing.T) {
	for name, test := range map[string]struct {
		provider string
		version  uint32
	}{"another provider": {"other", 1}, "another version": {telegram.ID, 2}} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{"sendMessage": sent}, func(t *testing.T, executor integrations.Executor, s *service) {
				target := botAccount(token)
				target.ProviderId, target.SettingsVersion = test.provider, test.version
				response := send(t, executor, target, "42")
				assert.Equal(t, v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER, response.GetResult().GetDiagnostic())
				assert.Empty(t, s.calls)
			})
		})
	}
}

// helloMessage is the message that send makes, as the Bot API takes it.
var helloMessage = jsontest.Of(object{"chat_id": 42, "text": "hello", "parse_mode": "HTML"})

// The connection is a real one, since it is Go's own transport that repeats a request when one is dropped.
func TestTelegramSendDoesNotReplayWhenTheResponseIsLost(t *testing.T) {
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			bodies := make(chan string, 10)
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				bodies <- string(body)
				conn, _, err := http.NewResponseController(w).Hijack()
				if assert.NoError(t, err) {
					_ = conn.Close()
				}
			}))
			t.Cleanup(fixture.Close)
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(telegram.New(fixture.Client(), fixture.URL)))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			response := send(t, executor, botAccount(token), "42")
			assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, response.GetResult().GetOutcome())
			require.Len(t, bodies, 1)
			jsontest.Same(t, []byte(<-bodies), helloMessage)
		})
	}
}

func TestTelegramAnswerThatLeavesASendOpenIsUnconfirmed(t *testing.T) {
	want := &v1.SendResult{
		Outcome:    v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED,
		Diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
	}
	for name, answer := range map[string]reply{
		"says nothing":     {http.StatusOK, `{}`},
		"timeout":          failed(408, "Example"),
		"conflict":         failed(409, "Example"),
		"canceled request": failed(499, "Example"),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{"sendMessage": answer}, func(t *testing.T, executor integrations.Executor, s *service) {
				response := send(t, executor, botAccount(token), "42")
				assert.Empty(t, cmp.Diff(want, response.GetResult(), protocmp.Transform()))
				assert.Equal(t, []string{call(token, "sendMessage")}, s.calls)
			})
		})
	}
}

func TestTelegramSaysWhomARefusalConcerns(t *testing.T) {
	refused := func(diagnostic v1.Diagnostic, kind v1.FailureKind, code int32) *v1.SendResult {
		return &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind, ErrorCode: code}
	}
	throttled := refused(v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED, 429)
	throttled.RetryAfter = &durationpb.Duration{Seconds: 35}
	const destination, unknown = v1.FailureKind_FAILURE_KIND_DESTINATION, v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED
	for name, test := range map[string]struct {
		reply reply
		want  *v1.SendResult
	}{
		"blocked":              {failed(403, "Forbidden: bot was blocked by the user"), refused(v1.Diagnostic_DIAGNOSTIC_BOT_BLOCKED, destination, 403)},
		"deactivated":          {failed(403, "Forbidden: user is deactivated"), refused(v1.Diagnostic_DIAGNOSTIC_USER_DEACTIVATED, destination, 403)},
		"removed from a group": {failed(403, "Forbidden: bot was kicked from the group chat"), refused(unknown, destination, 403)},
		"no such chat":         {failed(400, "Bad Request: chat not found"), refused(v1.Diagnostic_DIAGNOSTIC_CHAT_NOT_FOUND, destination, 400)},
		"broken markup": {
			failed(400, "Bad Request: can't parse entities: Unsupported start tag"),
			refused(v1.Diagnostic_DIAGNOSTIC_CANNOT_PARSE_ENTITIES, v1.FailureKind_FAILURE_KIND_CONTENT, 400),
		},
		"another bad request": {failed(400, "Bad Request: BUTTON_URL_INVALID"), refused(unknown, v1.FailureKind_FAILURE_KIND_VALIDATION, 400)},
		"a revoked token":     {failed(401, "Unauthorized"), refused(v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION, 401)},
		"too many messages": {
			reply{429, `{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 35","parameters":{"retry_after":35}}`}, throttled,
		},
	} {
		t.Run(name, func(t *testing.T) {
			methods := map[string]reply{"sendMessage": test.reply, "answerCallbackQuery": test.reply}
			each(t, methods, func(t *testing.T, executor integrations.Executor, s *service) {
				response := send(t, executor, botAccount(token), "42")
				assert.Empty(t, cmp.Diff(test.want, response.GetResult(), protocmp.Transform()))
				acknowledged := acknowledge(t, executor, "pressed-6")
				assert.Empty(t, cmp.Diff(test.want, acknowledged.GetResult(), protocmp.Transform()))
				assert.Equal(t, []string{call(token, "sendMessage"), call(token, "answerCallbackQuery")}, s.calls)
			})
		})
	}
}

// What Telegram was never asked has no code of Telegram's.
func TestTelegramIsNotAskedWithABadTokenOrChat(t *testing.T) {
	for name, test := range map[string]struct {
		token, chat string
		diagnostic  v1.Diagnostic
		kind        v1.FailureKind
	}{
		"token": {"not a token", "42", v1.Diagnostic_DIAGNOSTIC_INVALID_TOKEN, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
		"chat":  {token, "somebody", v1.Diagnostic_DIAGNOSTIC_INVALID_CHAT, v1.FailureKind_FAILURE_KIND_DESTINATION},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{"sendMessage": sent}, func(t *testing.T, executor integrations.Executor, s *service) {
				response := send(t, executor, botAccount(test.token), test.chat)
				want := &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: test.diagnostic, FailureKind: test.kind}
				assert.Empty(t, cmp.Diff(want, response.GetResult(), protocmp.Transform()))
				assert.Empty(t, s.calls)
			})
		})
	}
}

func TestTelegramNamesASentMessageAsItsUpdatesDo(t *testing.T) {
	each(t, map[string]reply{"sendMessage": sent}, func(t *testing.T, executor integrations.Executor, s *service) {
		response := send(t, executor, botAccount(token), "42")
		assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, response.GetResult().GetOutcome())
		assert.Equal(t, "6", response.GetMessageId())
		require.Equal(t, []string{call(token, "sendMessage")}, s.calls)
		jsontest.Same(t, []byte(s.bodies[0]), helloMessage)
	})
}
