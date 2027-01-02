package twilio

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/twilio/twilio-go/client"
)

func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	malformed := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
	form, err := url.ParseQuery(string(req.GetBody()))
	if err != nil || req.GetMethod() != http.MethodPost || !utf8.Valid(req.GetBody()) {
		return malformed, nil
	}
	for _, values := range form {
		if len(values) != 1 || !utf8.ValidString(values[0]) {
			return malformed, nil
		}
	}
	unauthentic := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}
	if !validSignature(req) || form.Get("AccountSid") != req.GetAccount().GetCredentials().GetValues()["accountSid"] {
		return unauthentic, nil
	}
	response := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
	sid := form.Get("MessageSid")
	if sid == "" || len(sid) > 96 || strings.ContainsFunc(sid, func(r rune) bool { return r <= ' ' || r >= 127 }) {
		return malformed, nil
	}
	if form.Has("MessageStatus") && !form.Has("Body") {
		status := form.Get("MessageStatus")
		var verdict v1.DeliveryStatus
		switch status {
		case "delivered":
			verdict = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
		case "failed", "undelivered":
			verdict = v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
		default:
			return response, nil
		}
		if !phone.MatchString(form.Get("To")) {
			return malformed, nil
		}
		notice := &v1.DeliveryNotice{EventId: sid + "/" + status, MessageId: sid, Status: verdict, Destination: form.Get("To")}
		if verdict == v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED {
			code, _ := strconv.Atoi(form.Get("ErrorCode"))
			notice.FailureKind = Failure(0, code)
			if code >= 10000 && code <= 99999 {
				notice.Code = strconv.Itoa(code)
			}
		}
		response.Result = &v1.VerifyCallbackResponse_Sms{Sms: &v1.SMSEvents{Notices: []*v1.DeliveryNotice{notice}}}
		return response, nil
	}
	if !form.Has("Body") {
		return response, nil
	}
	from := form.Get("From")
	if from == "" || len(from) > 64 {
		return malformed, nil
	}
	settings := req.GetSettings()
	switch Sender(settings["senderKind"]) {
	case SenderNumber:
		if form.Get("To") != settings["from"] {
			return unauthentic, nil
		}
	case SenderService:
		if form.Get("MessagingServiceSid") != settings["from"] {
			return unauthentic, nil
		}
	default:
		return malformed, nil
	}
	response.Result = &v1.VerifyCallbackResponse_Sms{Sms: &v1.SMSEvents{Updates: []*v1.SMSUpdate{{
		EventId: sid, MessageId: sid, Destination: from, Country: form.Get("FromCountry"), Text: form.Get("Body"),
		// Twilio's Advanced Opt-Out names the keyword it answered itself: STOP, START or HELP.
		// https://www.twilio.com/docs/messaging/tutorials/advanced-opt-out
		OptedOut: form.Get("OptOutType") == "STOP",
	}}}}
	response.Acknowledgement = &v1.CallbackChallenge{Body: []byte("<Response/>"), ContentType: "text/xml"}
	return response, nil
}

func validSignature(req *v1.VerifyCallbackRequest) bool {
	var signatures [][]byte
	for _, header := range req.GetHeaders() {
		if strings.EqualFold(header.GetName(), client.SignatureHeader) {
			signatures = append(signatures, header.GetValues()...)
		}
	}
	if len(signatures) != 1 || req.GetUrl() == "" {
		return false
	}
	for _, name := range []string{"authToken", "previousAuthToken"} {
		if token := req.GetAccount().GetCredentials().GetValues()[name]; token != "" {
			validator := client.NewRequestValidator(token)
			if validator.ValidateBody(req.GetUrl(), req.GetBody(), string(signatures[0])) {
				return true
			}
		}
	}
	return false
}
