package whatsappcloud

import (
	"strconv"
	"strings"

	"github.com/getsphericon/sphericon/libs/whatsapp"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

func outcome(o v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: o}
}

// ReadWebhook normalizes a webhook whose sender the caller has verified. An envelope of another object
// is verified and carries nothing. Each item names its business phone number, so that a caller can hand
// the items of one webhook to several senders. An item that cannot be used is skipped, so that it does
// not take the others with it. A part that could not be read at all marks the response incomplete: the
// reason is not passed on, since it can quote the webhook.
func ReadWebhook(body []byte) *v1.VerifyCallbackResponse {
	webhook, err := whatsapp.ParseWebhook(body)
	if err != nil {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	response := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	events := &v1.WhatsAppEvents{}
	for _, change := range webhook.Changes {
		response.Incomplete = response.Incomplete || change.Err != nil
		number := change.Number.PhoneNumberID
		for _, status := range change.Statuses {
			if notice := notice(number, status); notice != nil {
				events.Notices = append(events.Notices, notice)
			}
		}
		for _, message := range change.Messages {
			if update := messageUpdate(number, message); update != nil {
				events.Updates = append(events.Updates, update)
			}
		}
		for _, preference := range change.Preferences {
			if update := preferenceUpdate(number, preference); update != nil {
				events.Updates = append(events.Updates, update)
			}
		}
	}
	if len(events.Notices)+len(events.Updates) != 0 {
		response.Result = &v1.VerifyCallbackResponse_Whatsapp{Whatsapp: events}
	}
	return response
}

func plus(number string) string {
	if number == "" || strings.HasPrefix(number, "+") {
		return number
	}
	return "+" + number
}

func occurredAt(at whatsapp.Timestamp) *timestamppb.Timestamp {
	if at.Unix() <= 0 {
		return nil
	}
	return timestamppb.New(at.Time)
}

func notice(number string, status whatsapp.Status) *v1.DeliveryNotice {
	var verdict v1.DeliveryStatus
	switch status.Status {
	case whatsapp.MessageDelivered:
		verdict = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
	case whatsapp.MessageRead:
		verdict = v1.DeliveryStatus_DELIVERY_STATUS_READ
	case whatsapp.MessageFailed:
		verdict = v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
	default:
		return nil
	}
	if status.ID == "" {
		return nil
	}
	details := &v1.WhatsAppDeliveryDetails{
		BusinessPhoneNumberId: number, UserId: status.RecipientUserID, ParentUserId: status.RecipientParentUserID,
	}
	notice := &v1.DeliveryNotice{
		EventId: status.ID + ":" + status.Status, MessageId: status.ID, Status: verdict,
		Destination: plus(status.RecipientID), Whatsapp: details,
	}
	if verdict == v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED {
		notice.FailureKind = v1.FailureKind_FAILURE_KIND_AMBIGUOUS
		if len(status.Errors) > 0 {
			notice.Code = strconv.Itoa(status.Errors[0].Code)
			if failure, known := Classify(status.Errors[0].Code); known {
				notice.FailureKind, details.Diagnostic = failure.Kind, failure.Diagnostic
			}
		}
	}
	return notice
}

func messageUpdate(number string, message whatsapp.Message) *v1.WhatsAppUpdate {
	if message.ID == "" {
		return nil
	}
	update := &v1.WhatsAppUpdate{
		EventId: message.ID, Phone: plus(message.From), UserId: message.FromUserID, ParentUserId: message.FromParentUserID,
		BusinessPhoneNumberId: number, OccurredAt: occurredAt(message.Timestamp),
	}
	switch {
	case message.Type == whatsapp.MessageText && message.Text != nil:
		update.Kind = &v1.WhatsAppUpdate_Text{Text: message.Text.Body}
	case message.Type == whatsapp.MessageButton && message.Button != nil:
		reply := &v1.WhatsAppButtonReply{Payload: message.Button.Payload, Text: message.Button.Text}
		if message.Context != nil {
			reply.MessageId = message.Context.ID
		}
		update.Kind = &v1.WhatsAppUpdate_Button{Button: reply}
	case message.Type == whatsapp.MessageSystem && message.System != nil:
		// A system message names the new ids in its own member, not as the sender's.
		system := message.System
		update.UserId, update.ParentUserId = system.UserID, system.ParentUserID
		change := &v1.WhatsAppIdentityChange{
			PreviousUserId: system.PreviousUserID, PreviousParentUserId: system.PreviousParentUserID,
		}
		switch system.Type {
		case whatsapp.UserChangedNumber:
			change.NewPhone = plus(system.WaID)
			update.Kind = &v1.WhatsAppUpdate_NumberChanged{NumberChanged: change}
		case whatsapp.UserChangedUserID:
			update.Kind = &v1.WhatsAppUpdate_UserIdChanged{UserIdChanged: change}
		default:
			return nil
		}
	default:
		return nil
	}
	return update
}

func preferenceUpdate(number string, preference whatsapp.UserPreference) *v1.WhatsAppUpdate {
	var kind v1.WhatsAppMarketingPreference
	switch {
	case preference.Category != whatsapp.CategoryMarketingMessages:
		return nil
	case preference.Value == whatsapp.PreferenceStop:
		kind = v1.WhatsAppMarketingPreference_WHATS_APP_MARKETING_PREFERENCE_STOP
	case preference.Value == whatsapp.PreferenceResume:
		kind = v1.WhatsAppMarketingPreference_WHATS_APP_MARKETING_PREFERENCE_RESUME
	default:
		return nil
	}
	subject := preference.UserID
	if subject == "" {
		subject = preference.WaID
	}
	if subject == "" {
		return nil
	}
	at := occurredAt(preference.Timestamp)
	return &v1.WhatsAppUpdate{
		EventId: "marketing:" + subject + ":" + preference.Value + ":" + strconv.FormatInt(at.GetSeconds(), 10),
		Phone:   plus(preference.WaID), UserId: preference.UserID, ParentUserId: preference.ParentUserID,
		BusinessPhoneNumberId: number, OccurredAt: at, Kind: &v1.WhatsAppUpdate_Marketing{Marketing: kind},
	}
}
