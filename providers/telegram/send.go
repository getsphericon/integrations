package telegram

import (
	"context"
	"strconv"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/mymmrac/telego"
)

func (a *Adapter) SendTelegram(ctx context.Context, req *v1.SendTelegramRequest) (*v1.SendTelegramResponse, error) {
	bot, ok := a.accountBot(req.GetAccount().GetCredentials().GetValues()["token"])
	if !ok {
		return &v1.SendTelegramResponse{Result: invalidToken()}, nil
	}
	return send(ctx, bot, req), nil
}

func send(ctx context.Context, bot *telego.Bot, msg *v1.SendTelegramRequest) *v1.SendTelegramResponse {
	chat, err := strconv.ParseInt(msg.GetChatId(), 10, 64)
	if err != nil {
		return &v1.SendTelegramResponse{
			Result: exchange.Refused(v1.Diagnostic_DIAGNOSTIC_INVALID_CHAT, v1.FailureKind_FAILURE_KIND_DESTINATION),
		}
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
		return &v1.SendTelegramResponse{Result: failure(err)}
	}
	if sent == nil || sent.MessageID <= 0 {
		return &v1.SendTelegramResponse{Result: unconfirmed()}
	}
	return &v1.SendTelegramResponse{Result: exchange.Accepted(), MessageId: strconv.Itoa(sent.MessageID)}
}

func (a *Adapter) AcknowledgeTelegram(ctx context.Context, req *v1.AcknowledgeTelegramRequest) (*v1.AcknowledgeTelegramResponse, error) {
	bot, ok := a.accountBot(req.GetAccount().GetCredentials().GetValues()["token"])
	if !ok {
		return &v1.AcknowledgeTelegramResponse{Result: invalidToken()}, nil
	}
	if err := bot.AnswerCallbackQuery(ctx, &telego.AnswerCallbackQueryParams{CallbackQueryID: req.GetCallbackId()}); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return &v1.AcknowledgeTelegramResponse{Result: failure(err)}, nil
	}
	return &v1.AcknowledgeTelegramResponse{Result: exchange.Accepted()}, nil
}
