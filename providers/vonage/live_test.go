//go:build live

package vonage_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/vonage"
)

func TestLiveVonageSMS(t *testing.T) {
	key, secret := os.Getenv("VONAGE_API_KEY"), os.Getenv("VONAGE_API_SECRET")
	from, to := os.Getenv("VONAGE_SMS_FROM"), os.Getenv("VONAGE_SMS_TO")
	if key == "" || secret == "" || from == "" || to == "" {
		t.Skip("set VONAGE_API_KEY, VONAGE_API_SECRET, VONAGE_SMS_FROM and VONAGE_SMS_TO for the live test")
	}

	registry := executor.NewRegistry()
	if err := registry.Register(vonage.New(nil, "")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	result, err := registry.SendSMS(ctx, &integrationv1.SendSMSRequest{
		Account:  &integrationv1.Account{ProviderId: vonage.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"apiKey": key, "apiSecret": secret})},
		Settings: map[string]string{"from": from},
		To:       to,
		Body:     "Sphericon SMS integration test",
	})
	if err != nil || result.GetResult().GetOutcome() != integrationv1.SendOutcome_SEND_OUTCOME_ACCEPTED || result.GetMessageId() == "" {
		t.Fatalf("SMS acceptance failed with outcome %s and diagnostic %s: %v", result.GetResult().GetOutcome(), result.GetResult().GetDiagnostic(), err)
	}
}
