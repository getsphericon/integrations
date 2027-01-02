package dialog360

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/whatsappcloud"
	"github.com/getsphericon/integrations/webhookhmac"
)

const signatureHeader = "x-360dialog-signature"

// VerifyCallback normalizes signed webhooks. 360dialog has no verification challenge, and its
// envelopes that are not Meta's carry nothing to read.
// https://docs.360dialog.com/docs/messaging/webhook/webhook-reference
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
	return whatsappcloud.ReadWebhook(req.GetBody()), nil
}

// validSignature checks the lowercase hex HMAC-SHA256 of the raw body, keyed with the platform secret.
// https://docs.360dialog.com/partner/onboarding/webhook-events-and-setup/signature-validation
func validSignature(req *v1.VerifyCallbackRequest) bool {
	secret := req.GetAccount().GetCredentials().GetValues()["webhookSecret"]
	if secret == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(req.GetBody())
	return hmac.Equal([]byte(webhookhmac.Header(req, signatureHeader)), []byte(hex.EncodeToString(mac.Sum(nil))))
}
