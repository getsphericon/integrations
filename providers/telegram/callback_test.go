package telegram_test

import (
	"net/http"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/telegram"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
)

// callback is a request from Telegram to the webhook of this account, with this secret in its header.
func callback(credentials map[string]string, header, body string) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: account(credentials), Method: http.MethodPost, Body: []byte(body),
		Headers: []*v1.CallbackHeader{{Name: telegram.SecretHeader, Values: [][]byte{[]byte(header)}}},
	}
}

// verify gives a callback to the adapter, which asks Telegram nothing about it.
func verify(t *testing.T, executor integrations.Executor, s *service, request *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), request)
	require.NoError(t, err)
	assert.Empty(t, s.calls)
	return response
}

// pressed is a press on the button to unsubscribe.
const pressed = `{"update_id":103,"callback_query":{"id":"pressed-6","from":{"id":21},"message":{"message_id":6,"chat":{"id":42,"type":"private"}},"data":"unsubscribe"}}`

func TestTelegramAuthenticatesUpdates(t *testing.T) {
	const secret, previous = "hook-secret", "previous-hook-secret"
	for name, header := range map[string]string{"the secret": secret, "the previous secret": previous} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{"answerCallbackQuery": done(true)}, func(t *testing.T, executor integrations.Executor, s *service) {
				response := verify(t, executor, s, callback(map[string]string{"secret": secret, "previousSecret": previous}, header, pressed))
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, response.GetOutcome())
				updates := response.GetTelegramUpdates().GetUpdates()
				require.Len(t, updates, 1)
				assert.Empty(t, cmp.Diff(&v1.TelegramUpdate{
					EventId: "103", Destination: "21", ChatId: "42", MessageId: "6", CallbackId: "pressed-6", Payload: "unsubscribe",
				}, updates[0], protocmp.Transform()))

				acknowledged := acknowledge(t, executor, updates[0].GetCallbackId())
				assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, acknowledged.GetResult().GetOutcome())
				require.Equal(t, []string{call(token, "answerCallbackQuery")}, s.calls)
				jsontest.Same(t, []byte(s.bodies[0]), `{"callback_query_id":"pressed-6"}`)
			})
		})
	}
	t.Run("another secret", func(t *testing.T) {
		each(t, nil, func(t *testing.T, executor integrations.Executor, s *service) {
			response := verify(t, executor, s, callback(map[string]string{"secret": secret, "previousSecret": previous}, "other-secret", pressed))
			assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, response.GetOutcome())
			assert.Nil(t, response.GetResult())
		})
	})
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{
		"no settings": nil, "an empty secret": {"secret": ""},
		// A secret that was never changed has no previous one, which is as empty.
		"no previous secret": {"secret": "hook-secret"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, s *service) {
				response := verify(t, executor, s, callback(settings, "", pressed))
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, response.GetOutcome())
				assert.Nil(t, response.GetResult())
			})
		})
	}
}

func TestTelegramNormalizesUpdates(t *testing.T) {
	const (
		verified  = v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
		malformed = v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	)
	for _, tc := range []struct {
		name, body string
		outcome    v1.CallbackOutcome
		want       *v1.TelegramUpdate // nil: no fact
	}{
		{"private message", `{"update_id":1,"message":{"message_id":5,"date":1700000000,"chat":{"id":42,"type":"private"},"from":{"id":21},"text":"hi"}}`,
			verified, &v1.TelegramUpdate{EventId: "1", Destination: "21", ChatId: "42", MessageId: "5", Text: "hi", UnixSeconds: proto.Int64(1700000000)}},
		{"group message", `{"update_id":1,"message":{"message_id":5,"date":1700000000,"chat":{"id":-42,"type":"group"},"from":{"id":21},"text":"hi"}}`, verified, nil},
		{"message without text", `{"update_id":1,"message":{"message_id":5,"date":1700000000,"chat":{"id":42,"type":"private"},"from":{"id":21}}}`, verified, nil},
		{"button on an accessible message", `{"update_id":2,"callback_query":{"id":"q","from":{"id":21},"data":"d","message":{"message_id":6,"date":1700000000,"chat":{"id":42,"type":"private"}}}}`,
			verified, &v1.TelegramUpdate{EventId: "2", Destination: "21", ChatId: "42", MessageId: "6", Payload: "d", CallbackId: "q"}},
		{"button on an inaccessible message", `{"update_id":2,"callback_query":{"id":"q","from":{"id":21},"data":"d","message":{"message_id":6,"date":0,"chat":{"id":42,"type":"private"}}}}`,
			verified, &v1.TelegramUpdate{EventId: "2", Destination: "21", ChatId: "42", MessageId: "6", Payload: "d", CallbackId: "q"}},
		{"button without a message", `{"update_id":2,"callback_query":{"id":"q","from":{"id":21},"data":"d"}}`, verified, nil},
		{"unblocked", `{"update_id":3,"my_chat_member":{"date":1700000000,"chat":{"id":21,"type":"private"},"from":{"id":21},"old_chat_member":{"status":"kicked","user":{"id":9}},"new_chat_member":{"status":"member","user":{"id":9}}}}`,
			verified, &v1.TelegramUpdate{EventId: "3", Destination: "21", Reachable: proto.Bool(true), UnixSeconds: proto.Int64(1700000000)}},
		{"blocked", `{"update_id":3,"my_chat_member":{"date":1700000000,"chat":{"id":21,"type":"private"},"from":{"id":21},"old_chat_member":{"status":"member","user":{"id":9}},"new_chat_member":{"status":"kicked","user":{"id":9},"until_date":0}}}`,
			verified, &v1.TelegramUpdate{EventId: "3", Destination: "21", Reachable: proto.Bool(false), UnixSeconds: proto.Int64(1700000000)}},
		{"administrator status", `{"update_id":3,"my_chat_member":{"date":1700000000,"chat":{"id":21,"type":"private"},"from":{"id":21},"old_chat_member":{"status":"member","user":{"id":9}},"new_chat_member":{"status":"administrator","user":{"id":9}}}}`, verified, nil},
		{"unknown update kind", `{"update_id":4,"poll":{}}`, verified, nil},
		{"not JSON", `nope`, malformed, nil},
		{"trailing data", `{"update_id":1} {}`, malformed, nil},
		{"array", `[]`, malformed, nil},
		{"update_id is a string", `{"update_id":"1"}`, malformed, nil},
		// Behaviours that follow telego's typed decoding.
		{"unknown member status", `{"update_id":3,"my_chat_member":{"date":1700000000,"chat":{"id":21,"type":"private"},"from":{"id":21},"old_chat_member":{"status":"member","user":{"id":9}},"new_chat_member":{"status":"surprise","user":{"id":9}}}}`, malformed, nil},
		// An update's identity is never made up: one without a valid update_id is malformed.
		{"missing update_id", `{"message":{"message_id":5,"date":1700000000,"chat":{"id":42,"type":"private"},"from":{"id":21},"text":"hi"}}`, malformed, nil},
		{"null update_id", `{"update_id":null,"poll":{}}`, malformed, nil},
		{"negative update_id", `{"update_id":-1,"poll":{}}`, malformed, nil},
		{"zero update_id", `{"update_id":0,"poll":{}}`, verified, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, s *service) {
				response := verify(t, executor, s, callback(map[string]string{"secret": "s"}, "s", tc.body))
				assert.Equal(t, tc.outcome, response.GetOutcome())
				if tc.want == nil {
					assert.Nil(t, response.GetResult())
					return
				}
				want := &v1.TelegramUpdates{Updates: []*v1.TelegramUpdate{tc.want}}
				assert.Empty(t, cmp.Diff(want, response.GetTelegramUpdates(), protocmp.Transform()))
			})
		})
	}
}
