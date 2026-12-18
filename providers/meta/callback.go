package meta

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const signatureHeader = "X-Hub-Signature-256"

// unixSeconds reads a Unix timestamp that Meta sends as a string or as a number.
type unixSeconds int64

func (u *unixSeconds) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		text = string(data)
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return err
	}
	*u = unixSeconds(n)
	return nil
}

func (u unixSeconds) proto() *timestamppb.Timestamp {
	if u <= 0 {
		return nil
	}
	return timestamppb.New(time.Unix(int64(u), 0))
}

type webhook struct {
	Object string `json:"object"`
	Entry  []struct {
		Changes []struct {
			Field string          `json:"field"`
			Value json.RawMessage `json:"value"`
		} `json:"changes"`
	} `json:"entry"`
}

type messagesValue struct {
	Statuses []struct {
		ID          string      `json:"id"`
		Status      string      `json:"status"`
		RecipientID string      `json:"recipient_id"`
		Timestamp   unixSeconds `json:"timestamp"`
		Errors      []struct {
			Code int `json:"code"`
		} `json:"errors"`
	} `json:"statuses"`
	Messages []struct {
		From       string      `json:"from"`
		FromUserID string      `json:"from_user_id"`
		ID         string      `json:"id"`
		Timestamp  unixSeconds `json:"timestamp"`
		Type       string      `json:"type"`
		Text       struct {
			Body string `json:"body"`
		} `json:"text"`
		Button struct {
			Payload string `json:"payload"`
			Text    string `json:"text"`
		} `json:"button"`
		Context struct {
			ID string `json:"id"`
		} `json:"context"`
	} `json:"messages"`
}

type preferencesValue struct {
	UserPreferences []struct {
		WaID      string      `json:"wa_id"`
		UserID    string      `json:"user_id"`
		Category  string      `json:"category"`
		Value     string      `json:"value"`
		Timestamp unixSeconds `json:"timestamp"`
	} `json:"user_preferences"`
}

func outcome(o v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: o}
}

// VerifyCallback answers Meta's subscription challenge and normalizes signed webhooks.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch req.GetMethod() {
	case http.MethodGet:
		return challenge(req), nil
	case http.MethodPost:
		return events(req), nil
	default:
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
}

func challenge(req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	link, err := url.Parse(req.GetUrl())
	if err != nil {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	query := link.Query()
	if query.Get("hub.mode") != "subscribe" || !query.Has("hub.challenge") {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	want := req.GetCredentials()["verifyToken"]
	if want == "" || subtle.ConstantTimeCompare([]byte(query.Get("hub.verify_token")), []byte(want)) != 1 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	response := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	response.Result = &v1.VerifyCallbackResponse_Challenge{Challenge: &v1.CallbackChallenge{Body: []byte(query.Get("hub.challenge")), ContentType: "text/plain"}}
	return response
}

func validSignature(req *v1.VerifyCallbackRequest) bool {
	secret := req.GetCredentials()["appSecret"]
	var signatures [][]byte
	for _, header := range req.GetHeaders() {
		if strings.EqualFold(header.GetName(), signatureHeader) {
			signatures = append(signatures, header.GetValues()...)
		}
	}
	if secret == "" || len(signatures) != 1 {
		return false
	}
	digest, ok := strings.CutPrefix(string(signatures[0]), "sha256=")
	got, err := hex.DecodeString(digest)
	if !ok || err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(req.GetBody())
	return hmac.Equal(got, mac.Sum(nil))
}

func events(req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	if !validSignature(req) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	var payload webhook
	if json.Unmarshal(req.GetBody(), &payload) != nil {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	response := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	if payload.Object != "whatsapp_business_account" {
		return response
	}
	events := &v1.WhatsAppEvents{}
	for _, entry := range payload.Entry {
		for _, change := range entry.Changes {
			var ok bool
			switch change.Field {
			case "messages":
				ok = readMessages(events, change.Value)
			case "user_preferences":
				ok = readPreferences(events, change.Value)
			default:
				ok = true
			}
			if !ok {
				return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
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

func readMessages(events *v1.WhatsAppEvents, raw json.RawMessage) bool {
	var value messagesValue
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	for _, status := range value.Statuses {
		var verdict v1.DeliveryStatus
		switch status.Status {
		case "delivered":
			verdict = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
		case "read":
			verdict = v1.DeliveryStatus_DELIVERY_STATUS_READ
		case "failed":
			verdict = v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
		default:
			continue
		}
		if status.ID == "" {
			return false
		}
		notice := &v1.DeliveryNotice{
			EventId: status.ID + ":" + status.Status, MessageId: status.ID, Status: verdict,
			Destination: plus(status.RecipientID),
		}
		if verdict == v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED {
			notice.FailureKind = v1.FailureKind_FAILURE_KIND_AMBIGUOUS
			if len(status.Errors) > 0 {
				notice.FailureKind = failureKind(status.Errors[0].Code)
				notice.Code = strconv.Itoa(status.Errors[0].Code)
			}
		}
		events.Notices = append(events.Notices, notice)
	}
	for _, message := range value.Messages {
		update := &v1.WhatsAppUpdate{
			EventId: message.ID, Phone: plus(message.From), UserId: message.FromUserID, OccurredAt: message.Timestamp.proto(),
		}
		switch message.Type {
		case "text":
			update.Kind = &v1.WhatsAppUpdate_Text{Text: message.Text.Body}
		case "button":
			update.Kind = &v1.WhatsAppUpdate_Button{Button: &v1.WhatsAppButtonReply{
				Payload: message.Button.Payload, Text: message.Button.Text, MessageId: message.Context.ID,
			}}
		default:
			continue
		}
		if message.ID == "" {
			return false
		}
		events.Updates = append(events.Updates, update)
	}
	return true
}

func readPreferences(events *v1.WhatsAppEvents, raw json.RawMessage) bool {
	var value preferencesValue
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	for _, preference := range value.UserPreferences {
		var kind v1.WhatsAppMarketingPreference
		switch {
		case preference.Category != "marketing_messages":
			continue
		case preference.Value == "stop":
			kind = v1.WhatsAppMarketingPreference_WHATS_APP_MARKETING_PREFERENCE_STOP
		case preference.Value == "resume":
			kind = v1.WhatsAppMarketingPreference_WHATS_APP_MARKETING_PREFERENCE_RESUME
		default:
			continue
		}
		subject := preference.UserID
		if subject == "" {
			subject = preference.WaID
		}
		if subject == "" {
			return false
		}
		events.Updates = append(events.Updates, &v1.WhatsAppUpdate{
			EventId: "marketing:" + subject + ":" + preference.Value + ":" + strconv.FormatInt(int64(preference.Timestamp), 10),
			Phone:   plus(preference.WaID), UserId: preference.UserID, OccurredAt: preference.Timestamp.proto(),
			Kind: &v1.WhatsAppUpdate_Marketing{Marketing: kind},
		})
	}
	return true
}
