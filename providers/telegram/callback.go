package telegram

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

const SecretHeader = "X-Telegram-Bot-Api-Secret-Token"

var errMalformed = errors.New("malformed Telegram update")

func (*Adapter) VerifyCallback(_ context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	reply := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}
	var values [][]byte
	for _, header := range req.GetHeaders() {
		if strings.EqualFold(header.GetName(), SecretHeader) {
			values = append(values, header.GetValues()...)
		}
	}
	if len(values) != 1 || len(values[0]) == 0 {
		return reply, nil
	}
	secrets := req.GetCredentials()
	current := subtle.ConstantTimeCompare(values[0], []byte(secrets["current_secret"]))
	previous := subtle.ConstantTimeCompare(values[0], []byte(secrets["previous_secret"]))
	if current|previous != 1 {
		return reply, nil
	}
	reply.Outcome = v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	if req.GetMethod() != "POST" || len(req.GetBody()) > 1<<20 {
		return reply, nil
	}
	update, err := parse(req.GetBody())
	if err != nil {
		return reply, nil
	}
	id, err := updateID(update)
	if err != nil {
		return reply, nil
	}
	var facts []*v1.TelegramUpdate
	for _, normalize := range []func(string, object) (*v1.TelegramUpdate, bool){message, button, membership} {
		if fact, ok := normalize(id, update); ok {
			facts = append(facts, fact)
		}
	}
	reply.Outcome = v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
	if len(facts) != 0 {
		reply.Result = &v1.VerifyCallbackResponse_TelegramUpdates{TelegramUpdates: &v1.TelegramUpdates{Updates: facts}}
	}
	return reply, nil
}

type object = map[string]any

// parse reads the body as one JSON object; integers survive exactly.
func parse(body []byte) (object, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("%w: body is not JSON: %w", errMalformed, err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("%w: body has data after the JSON value", errMalformed)
	}
	update, ok := v.(object)
	if !ok {
		return nil, fmt.Errorf("%w: telegram update is not an object", errMalformed)
	}
	return update, nil
}

// updateID is the update's identity, checked before any fact is made of it so that a missing id
// never becomes a made-up one: a nonnegative integer.
func updateID(update object) (string, error) {
	number, ok := update["update_id"].(json.Number)
	if !ok {
		return "", fmt.Errorf("%w: telegram update_id is not an integer", errMalformed)
	}
	id, err := number.Int64()
	if err != nil || id < 0 {
		return "", fmt.Errorf("%w: telegram update_id is not a nonnegative integer", errMalformed)
	}
	return strconv.FormatInt(id, 10), nil
}

// message is a text a person wrote to the bot in a private chat. The Destination is the sender's
// user id; the chat id is kept apart, since a private chat's id is not promised to equal it.
func message(id string, update object) (*v1.TelegramUpdate, bool) {
	m, ok := update["message"].(object)
	if !ok || !private(m["chat"]) {
		return nil, false
	}
	text, ok := m["text"].(string)
	from := sender(m["from"])
	if !ok || from == "" {
		return nil, false
	}
	return &v1.TelegramUpdate{
		EventId: id, Destination: from, ChatId: idOf(chatOf(m)["id"]),
		MessageId: idOf(m["message_id"]), Text: text, UnixSeconds: seconds(m["date"]),
	}, true
}

// button is a press on a button under one of the bot's messages: the payload is the button's data,
// the message id the one pressed on and the callback id the query to answer. It has no time of its
// own (the message's date is when the pressed message was sent), so it is ordered by when it was
// received (ADR 0154).
func button(id string, update object) (*v1.TelegramUpdate, bool) {
	q, ok := update["callback_query"].(object)
	if !ok {
		return nil, false
	}
	m, ok := q["message"].(object)
	data, isText := q["data"].(string)
	from, callback := sender(q["from"]), idOf(q["id"])
	if !ok || !private(m["chat"]) || !isText || from == "" || callback == "" {
		return nil, false
	}
	return &v1.TelegramUpdate{
		EventId: id, Destination: from, ChatId: idOf(chatOf(m)["id"]),
		MessageId: idOf(m["message_id"]), Payload: data, CallbackId: callback,
	}, true
}

// membership is the bot's status in a private chat changing: `member` means the person started or
// unblocked the bot, `kicked` or `left` that they blocked it.
func membership(id string, update object) (*v1.TelegramUpdate, bool) {
	c, ok := update["my_chat_member"].(object)
	if !ok || !private(c["chat"]) {
		return nil, false
	}
	from := sender(c["from"])
	next, _ := c["new_chat_member"].(object)
	status, _ := next["status"].(string)
	if from == "" || (status != "member" && status != "kicked" && status != "left") {
		return nil, false
	}
	change := &v1.TelegramUpdate{EventId: id, Destination: from, Reachable: proto.Bool(status == "member"), UnixSeconds: seconds(c["date"])}
	return change, true
}

func chatOf(m object) object {
	chat, _ := m["chat"].(object)
	return chat
}

func private(chat any) bool {
	c, _ := chat.(object)
	kind, _ := c["type"].(string)
	return kind == "private"
}

// sender is the user id of a `from`, "" when it names none.
func sender(from any) string {
	f, _ := from.(object)
	return idOf(f["id"])
}

// idOf is a provider id as the string it is kept as: Telegram sends numbers, and a string is taken
// as it is. Anything else names no id.
func idOf(v any) string {
	switch v := v.(type) {
	case json.Number:
		return v.String()
	case string:
		return v
	}
	return ""
}

// seconds is a Unix time in seconds as a time, zero when the update has none.
func seconds(v any) *int64 {
	n, ok := v.(json.Number)
	if !ok {
		return nil
	}
	f, err := n.Float64()
	if err != nil || f < 0 || f > 1<<40 {
		return nil
	}
	return proto.Int64(int64(f))
}
