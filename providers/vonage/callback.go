package vonage

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/golang-jwt/jwt/v5"

	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
)

type callbackClaims struct {
	jwt.RegisteredClaims
	APIKey      string `json:"api_key"`
	PayloadHash string `json:"payload_hash"`
}

func (a *Adapter) VerifyCallback(ctx context.Context, req *integrationv1.VerifyCallbackRequest) (*integrationv1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.GetMethod() != http.MethodPost {
		return &integrationv1.VerifyCallbackResponse{Outcome: integrationv1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}, nil
	}
	if !verifySignature(req) {
		return &integrationv1.VerifyCallbackResponse{Outcome: integrationv1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}, nil
	}
	var event struct {
		MessageID string `json:"message_uuid"`
		Channel   string `json:"channel"`
		Status    string `json:"status"`
	}
	if err := json.Unmarshal(req.GetBody(), &event); err != nil {
		return &integrationv1.VerifyCallbackResponse{Outcome: integrationv1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}, nil
	}
	response := &integrationv1.VerifyCallbackResponse{Outcome: integrationv1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
	if event.Channel != "sms" {
		return response, nil
	}
	var status integrationv1.DeliveryStatus
	switch event.Status {
	case "delivered":
		status = integrationv1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
	case "rejected", "undeliverable":
		status = integrationv1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
	default:
		return response, nil
	}
	if !messageID.MatchString(event.MessageID) {
		return &integrationv1.VerifyCallbackResponse{Outcome: integrationv1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}, nil
	}
	response.Result = &integrationv1.VerifyCallbackResponse_Sms{Sms: &integrationv1.SMSEvents{Notices: []*integrationv1.DeliveryNotice{{
		EventId:   event.MessageID + ":" + event.Status,
		MessageId: event.MessageID,
		Status:    status,
	}}}}
	return response, nil
}

func verifySignature(req *integrationv1.VerifyCallbackRequest) bool {
	key := req.GetAccount().GetCredentials().GetValues()["apiKey"]
	secret := req.GetAccount().GetCredentials().GetValues()["signatureSecret"]
	if key == "" || secret == "" {
		return false
	}
	authorization := webhookhmac.Header(req, "Authorization")
	if len(authorization) > 8<<10 {
		return false
	}
	scheme, raw, found := strings.Cut(authorization, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	var claims callbackClaims
	token, err := jwt.ParseWithClaims(raw, &claims, func(*jwt.Token) (any, error) {
		return []byte(secret), nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}))
	if err != nil || !token.Valid || claims.APIKey != key {
		return false
	}
	digest, err := hex.DecodeString(claims.PayloadHash)
	hash := sha256.Sum256(req.GetBody())
	return err == nil && subtle.ConstantTimeCompare(digest, hash[:]) == 1
}
