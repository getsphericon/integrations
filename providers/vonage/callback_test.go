package vonage_test

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/vonage"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

const messageID = "a0bc1c2f-9f4d-4462-bf47-e92be73fe183"

var delivered = jsontest.Of(map[string]any{"channel": "sms", "message_uuid": messageID, "status": "delivered"})

// signed is the Authorization header of a callback with body, for the key and signed with the secret.
func signed(t *testing.T, key, secret, body string) string {
	t.Helper()
	hash := sha256.Sum256([]byte(body))
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"api_key": key, "payload_hash": hex.EncodeToString(hash[:]),
	}).SignedString([]byte(secret))
	require.NoError(t, err)
	return "Bearer " + token
}

// deliver posts body to the adapter embedded and over gRPC, and compares each answer with want.
func deliver(t *testing.T, credentials map[string]string, authorization, body string, want *integrationv1.VerifyCallbackResponse) {
	t.Helper()
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(vonage.New(nil, "")))
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			response, err := executor.VerifyCallback(t.Context(), &integrationv1.VerifyCallbackRequest{
				Account: &integrationv1.Account{ProviderId: vonage.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)},
				Method:  http.MethodPost, Url: "https://example.com/hooks/example?a=%2f",
				Headers: []*integrationv1.CallbackHeader{{Name: "Authorization", Values: [][]byte{[]byte(authorization)}}},
				Body:    []byte(body),
			})
			require.NoError(t, err)
			assert.Empty(t, cmp.Diff(want, response, protocmp.Transform()))
		})
	}
}

var unauthentic = &integrationv1.VerifyCallbackResponse{Outcome: integrationv1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}

func TestVonageCallback(t *testing.T) {
	credentials := map[string]string{"apiKey": "example-key", "signatureSecret": "fixture-signature-key"}
	authorization := signed(t, "example-key", "fixture-signature-key", delivered)
	t.Run("as it was signed", func(t *testing.T) {
		deliver(t, credentials, authorization, delivered, &integrationv1.VerifyCallbackResponse{
			Outcome: integrationv1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
			Result: &integrationv1.VerifyCallbackResponse_Sms{Sms: &integrationv1.SMSEvents{Notices: []*integrationv1.DeliveryNotice{{
				EventId: messageID + ":delivered", MessageId: messageID, Status: integrationv1.DeliveryStatus_DELIVERY_STATUS_DELIVERED,
			}}}},
		})
	})
	t.Run("changed after it was signed", func(t *testing.T) {
		deliver(t, credentials, authorization, delivered+"\n", unauthentic)
	})
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, credentials := range map[string]map[string]string{
		"no settings": nil,
		// The secret is optional: an account that only sends has none.
		"no secret":       {"apiKey": "example-key", "apiSecret": "example-secret"},
		"an empty secret": {"apiKey": "example-key", "apiSecret": "example-secret", "signatureSecret": ""},
	} {
		t.Run(name, func(t *testing.T) {
			// Anyone can sign with an empty key.
			deliver(t, credentials, signed(t, credentials["apiKey"], "", delivered), delivered, unauthentic)
		})
	}
}
