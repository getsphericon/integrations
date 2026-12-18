package telegram

import (
	"context"
	"strconv"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/mymmrac/telego"
)

func send(ctx context.Context, bot *telego.Bot, msg *v1.TelegramMessage) *v1.TelegramResponse {
	chat, err := strconv.ParseInt(msg.GetChatId(), 10, 64)
	if err != nil {
		return refused(400, v1.Diagnostic_DIAGNOSTIC_INVALID_CHAT)
	}
	// The markup is the interface itself, nil without buttons: a nil *InlineKeyboardMarkup in it
	// would be sent as "reply_markup": null, which the Bot API refuses.
	var keyboard telego.ReplyMarkup
	if len(msg.GetButtons()) > 0 || msg.GetUnsubscribeButton() != "" {
		rows := make([][]telego.InlineKeyboardButton, 0, len(msg.GetButtons())+1)
		for _, btn := range msg.GetButtons() {
			rows = append(rows, []telego.InlineKeyboardButton{{Text: btn.GetLabel(), URL: btn.GetUrl()}})
		}
		if msg.GetUnsubscribeButton() != "" {
			rows = append(rows, []telego.InlineKeyboardButton{{Text: msg.GetUnsubscribeButton(), CallbackData: "unsubscribe"}})
		}
		keyboard = &telego.InlineKeyboardMarkup{InlineKeyboard: rows}
	}
	var sent *telego.Message
	if msg.GetImageUrl() != "" {
		sent, err = bot.SendPhoto(ctx, &telego.SendPhotoParams{
			ChatID:      telego.ChatID{ID: chat},
			Photo:       telego.InputFile{URL: msg.GetImageUrl()},
			Caption:     msg.GetText(),
			ParseMode:   telego.ModeHTML,
			ReplyMarkup: keyboard,
		})
	} else {
		params := &telego.SendMessageParams{
			ChatID:      telego.ChatID{ID: chat},
			Text:        msg.GetText(),
			ParseMode:   telego.ModeHTML,
			ReplyMarkup: keyboard,
		}
		if msg.GetNoLinkPreview() {
			params.LinkPreviewOptions = &telego.LinkPreviewOptions{IsDisabled: true}
		}
		sent, err = bot.SendMessage(ctx, params)
	}
	if err != nil {
		return failure(err)
	}
	if sent == nil || sent.MessageID <= 0 {
		return unconfirmed()
	}
	return &v1.TelegramResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, MessageId: int64(sent.MessageID)}
}
