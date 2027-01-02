package plivo

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
)

const (
	signatureHeader = "X-Plivo-Signature-V2"
	nonceHeader     = "X-Plivo-Signature-V2-Nonce"
)

func (*Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.GetMethod() != http.MethodPost {
		return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}, nil
	}
	if !validSignature(req) {
		return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}, nil
	}

	malformed := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
	form, err := url.ParseQuery(string(req.GetBody()))
	if err != nil {
		return malformed, nil
	}
	for _, values := range form {
		if len(values) != 1 || !utf8.ValidString(values[0]) {
			return malformed, nil
		}
	}

	response := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
	if form.Get("Type") != "sms" {
		return response, nil
	}
	status := form.Get("Status")
	notice := &v1.DeliveryNotice{}
	switch status {
	case "delivered":
		notice.Status = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
	case "failed", "undelivered":
		notice.Status = v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
		code, _ := strconv.Atoi(form.Get("ErrorCode"))
		notice.FailureKind = deliveryFailure(code)
	default:
		return response, nil
	}

	id := form.Get("MessageUUID")
	destination := form.Get("To")
	if !messageID.MatchString(id) || !number.MatchString(destination) {
		return malformed, nil
	}
	notice.MessageId = id
	notice.EventId = id + "/" + status
	notice.Destination = "+" + strings.TrimPrefix(destination, "+")
	response.Result = &v1.VerifyCallbackResponse_Sms{Sms: &v1.SMSEvents{Notices: []*v1.DeliveryNotice{notice}}}
	return response, nil
}

func validSignature(req *v1.VerifyCallbackRequest) bool {
	nonce := webhookhmac.Header(req, nonceHeader)
	token := req.GetAccount().GetCredentials().GetValues()["authToken"]
	uri, _, _ := strings.Cut(req.GetUrl(), "?")
	if nonce == "" || token == "" || uri == "" {
		return false
	}
	signature, err := base64.StdEncoding.DecodeString(webhookhmac.Header(req, signatureHeader))
	if err != nil {
		return false
	}
	// Plivo's SMS V2 signature authenticates the base URI and nonce. The caller
	// uses HTTPS and correlates the notice to a message on the same sending route.
	mac := hmac.New(sha256.New, []byte(token))
	_, _ = mac.Write([]byte(uri))
	_, _ = mac.Write([]byte(nonce))
	return hmac.Equal(mac.Sum(nil), signature)
}

func deliveryFailure(code int) v1.FailureKind {
	switch code {
	case 10, 30, 110:
		return v1.FailureKind_FAILURE_KIND_CONTENT
	case 40, 160, 450, 910:
		return v1.FailureKind_FAILURE_KIND_PERMISSION
	case 50:
		return v1.FailureKind_FAILURE_KIND_DESTINATION
	case 70:
		return v1.FailureKind_FAILURE_KIND_DEAD_NUMBER
	case 200:
		return v1.FailureKind_FAILURE_KIND_OPTED_OUT
	case 900, 950:
		return v1.FailureKind_FAILURE_KIND_QUOTA
	default:
		return v1.FailureKind_FAILURE_KIND_UNSPECIFIED
	}
}
