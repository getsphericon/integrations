package telegram_test

import (
	"net/http"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/telegram"
	"google.golang.org/protobuf/proto"
)

func verify(t *testing.T, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	registry := executor.NewRegistry()
	if err := registry.Register(telegram.New(http.DefaultClient, "http://unused.invalid")); err != nil {
		t.Fatal(err)
	}
	reply, err := integrationstest.Remote(t, registry).VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: telegram.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"secret": "s"})}, Method: http.MethodPost, Body: []byte(body),
		Headers: []*v1.CallbackHeader{{Name: telegram.SecretHeader, Values: [][]byte{[]byte("s")}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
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
			verified, &v1.TelegramUpdate{EventId: "1", Destination: "21", ChatId: "42", MessageId: "5", Text: "hi", UnixSeconds: ptr(1700000000)}},
		{"group message", `{"update_id":1,"message":{"message_id":5,"date":1700000000,"chat":{"id":-42,"type":"group"},"from":{"id":21},"text":"hi"}}`, verified, nil},
		{"message without text", `{"update_id":1,"message":{"message_id":5,"date":1700000000,"chat":{"id":42,"type":"private"},"from":{"id":21}}}`, verified, nil},
		{"button on an accessible message", `{"update_id":2,"callback_query":{"id":"q","from":{"id":21},"data":"d","message":{"message_id":6,"date":1700000000,"chat":{"id":42,"type":"private"}}}}`,
			verified, &v1.TelegramUpdate{EventId: "2", Destination: "21", ChatId: "42", MessageId: "6", Payload: "d", CallbackId: "q"}},
		{"button on an inaccessible message", `{"update_id":2,"callback_query":{"id":"q","from":{"id":21},"data":"d","message":{"message_id":6,"date":0,"chat":{"id":42,"type":"private"}}}}`,
			verified, &v1.TelegramUpdate{EventId: "2", Destination: "21", ChatId: "42", MessageId: "6", Payload: "d", CallbackId: "q"}},
		{"button without a message", `{"update_id":2,"callback_query":{"id":"q","from":{"id":21},"data":"d"}}`, verified, nil},
		{"unblocked", `{"update_id":3,"my_chat_member":{"date":1700000000,"chat":{"id":21,"type":"private"},"from":{"id":21},"old_chat_member":{"status":"kicked","user":{"id":9}},"new_chat_member":{"status":"member","user":{"id":9}}}}`,
			verified, &v1.TelegramUpdate{EventId: "3", Destination: "21", Reachable: ptr2(true), UnixSeconds: ptr(1700000000)}},
		{"blocked", `{"update_id":3,"my_chat_member":{"date":1700000000,"chat":{"id":21,"type":"private"},"from":{"id":21},"old_chat_member":{"status":"member","user":{"id":9}},"new_chat_member":{"status":"kicked","user":{"id":9},"until_date":0}}}`,
			verified, &v1.TelegramUpdate{EventId: "3", Destination: "21", Reachable: ptr2(false), UnixSeconds: ptr(1700000000)}},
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
			reply := verify(t, tc.body)
			if reply.GetOutcome() != tc.outcome {
				t.Fatalf("outcome %v, want %v", reply.GetOutcome(), tc.outcome)
			}
			got := reply.GetTelegramUpdates().GetUpdates()
			if tc.want == nil {
				if len(got) != 0 {
					t.Fatalf("got facts %v, want none", got)
				}
				return
			}
			if len(got) != 1 || !protoEqual(got[0], tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func ptr(v int64) *int64 { return &v }
func ptr2(v bool) *bool  { return &v }

func protoEqual(a, b *v1.TelegramUpdate) bool { return proto.Equal(a, b) }
