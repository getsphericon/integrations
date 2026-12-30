package meta

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"net/url"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/whatsappcloud"
)

const signatureHeader = "X-Hub-Signature-256"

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
	want := req.GetAccount().GetCredentials().GetValues()["verifyToken"]
	if want == "" || subtle.ConstantTimeCompare([]byte(query.Get("hub.verify_token")), []byte(want)) != 1 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	response := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	response.Result = &v1.VerifyCallbackResponse_Challenge{Challenge: &v1.CallbackChallenge{Body: []byte(query.Get("hub.challenge")), ContentType: "text/plain"}}
	return response
}

func validSignature(req *v1.VerifyCallbackRequest) bool {
	secret := req.GetAccount().GetCredentials().GetValues()["appSecret"]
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
	return whatsappcloud.ReadWebhook(req.GetBody())
}
