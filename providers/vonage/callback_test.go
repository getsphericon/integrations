package vonage_test

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/getsphericon/integrations"
	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/vonage"
)

func TestVonageCallback(t *testing.T) {
	registry := integrations.NewRegistry()
	if err := registry.Register(vonage.New(nil, "")); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "grpc": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			body := []byte(`{"channel":"sms","message_uuid":"a0bc1c2f-9f4d-4462-bf47-e92be73fe183","status":"delivered"}`)
			hash := sha256.Sum256(body)
			token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
				"api_key": "example-key", "payload_hash": hex.EncodeToString(hash[:]),
			}).SignedString([]byte("fixture-signature-key"))
			if err != nil {
				t.Fatal(err)
			}
			req := &integrationv1.VerifyCallbackRequest{
				ProviderId: "vonage", SettingsVersion: 1, Credentials: map[string]string{
					"apiKey": "example-key", "signatureSecret": "fixture-signature-key",
				},
				Method: "POST", Url: "https://example.com/hooks/example?a=%2f",
				Headers: []*integrationv1.CallbackHeader{{Name: "Authorization", Values: [][]byte{[]byte("Bearer " + token)}}},
				Body:    body,
			}
			callbacks := executor.(integrations.CallbackExecutor)
			response, err := callbacks.VerifyCallback(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			notices := response.GetNotices().GetNotices()
			if response.GetOutcome() != integrationv1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED ||
				len(notices) != 1 || notices[0].GetMessageId() != "a0bc1c2f-9f4d-4462-bf47-e92be73fe183" ||
				notices[0].GetStatus() != integrationv1.DeliveryStatus_DELIVERY_STATUS_DELIVERED {
				t.Fatalf("unexpected callback result: %v", response)
			}
			req.Body = append(req.Body, '\n')
			response, err = callbacks.VerifyCallback(t.Context(), req)
			if err != nil || response.GetOutcome() != integrationv1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC || len(response.GetNotices().GetNotices()) != 0 {
				t.Fatalf("expected tampered callback refusal, got %v, %v", response, err)
			}
		})
	}
}
