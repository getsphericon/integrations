package telegram

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"strconv"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/mymmrac/telego"
	"google.golang.org/protobuf/proto"
)

const SecretHeader = "X-Telegram-Bot-Api-Secret-Token"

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
	secrets := req.GetAccount().GetCredentials().GetValues()
	current := subtle.ConstantTimeCompare(values[0], []byte(secrets["secret"]))
	previous := subtle.ConstantTimeCompare(values[0], []byte(secrets["previousSecret"]))
	if current|previous != 1 {
		return reply, nil
	}
	reply.Outcome = v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	if req.GetMethod() != "POST" || len(req.GetBody()) > 1<<20 {
		return reply, nil
	}
	var update telego.Update
	if err := json.Unmarshal(req.GetBody(), &update); err != nil {
		return reply, nil
	}
	// telego reads a missing or null update_id as 0; the update_id is the update's identity, which is
	// never made up, so the update must carry one (a nonnegative integer).
	var identity struct {
		UpdateID *int `json:"update_id"`
	}
	if err := json.Unmarshal(req.GetBody(), &identity); err != nil || identity.UpdateID == nil || *identity.UpdateID < 0 {
		return reply, nil
	}
	var facts []*v1.TelegramUpdate
	for _, normalize := range []func(*telego.Update) (*v1.TelegramUpdate, bool){message, button, membership} {
		if fact, ok := normalize(&update); ok {
			facts = append(facts, fact)
		}
	}
	reply.Outcome = v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
	if len(facts) != 0 {
		reply.Result = &v1.VerifyCallbackResponse_TelegramUpdates{TelegramUpdates: &v1.TelegramUpdates{Updates: facts}}
	}
	return reply, nil
}

// message is a text a person wrote to the bot in a private chat. The Destination is the sender's
// user id; the chat id is kept apart, since a private chat's id is not promised to equal it.
func message(u *telego.Update) (*v1.TelegramUpdate, bool) {
	m := u.Message
	if m == nil || m.Chat.Type != telego.ChatTypePrivate || m.From == nil || m.From.ID == 0 || m.Text == "" {
		return nil, false
	}
	return &v1.TelegramUpdate{
		EventId: strconv.Itoa(u.UpdateID), Destination: id(m.From.ID), ChatId: id(m.Chat.ID),
		MessageId: strconv.Itoa(m.MessageID), Text: m.Text, UnixSeconds: seconds(m.Date),
	}, true
}

// button is a press on a button under one of the bot's messages: the payload is the button's data,
// the message id the one pressed on and the callback id the query to answer. It has no time of its
// own (the message's date is when the pressed message was sent), so it is ordered by when it was
// received (ADR 0154). The pressed message may be inaccessible to the bot; its chat and id remain.
func button(u *telego.Update) (*v1.TelegramUpdate, bool) {
	q := u.CallbackQuery
	if q == nil || q.Message == nil || q.Message.GetChat().Type != telego.ChatTypePrivate ||
		q.From.ID == 0 || q.ID == "" || q.Data == "" {
		return nil, false
	}
	return &v1.TelegramUpdate{
		EventId: strconv.Itoa(u.UpdateID), Destination: id(q.From.ID), ChatId: id(q.Message.GetChat().ID),
		MessageId: strconv.Itoa(q.Message.GetMessageID()), Payload: q.Data, CallbackId: q.ID,
	}, true
}

// membership is the bot's status in a private chat changing: `member` means the person started or
// unblocked the bot, `kicked` or `left` that they blocked it.
func membership(u *telego.Update) (*v1.TelegramUpdate, bool) {
	c := u.MyChatMember
	if c == nil || c.Chat.Type != telego.ChatTypePrivate || c.From.ID == 0 || c.NewChatMember == nil {
		return nil, false
	}
	status := c.NewChatMember.MemberStatus()
	if status != telego.MemberStatusMember && status != telego.MemberStatusBanned && status != telego.MemberStatusLeft {
		return nil, false
	}
	return &v1.TelegramUpdate{
		EventId: strconv.Itoa(u.UpdateID), Destination: id(c.From.ID),
		Reachable: proto.Bool(status == telego.MemberStatusMember), UnixSeconds: seconds(c.Date),
	}, true
}

func id(n int64) string { return strconv.FormatInt(n, 10) }

// seconds is a Unix time in seconds, nil when the update has none.
func seconds(n int64) *int64 {
	if n <= 0 {
		return nil
	}
	return proto.Int64(n)
}
