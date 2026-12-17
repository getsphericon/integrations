package integrations_test

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"net/http"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/smtp"
)

func TestSMTPProviderFeedback(t *testing.T) {
	registry := integrations.NewRegistry()
	for _, provider := range []integrations.Provider{smtp.New(smtp.Connection{}, true), smtp.NewPostmark(smtp.Connection{}, true), smtp.NewMailgun(smtp.Connection{}, true)} {
		if err := registry.Register(provider); err != nil {
			t.Fatal(err)
		}
	}
	secret := rand.Text()
	headers := make(http.Header)
	req := &http.Request{Header: headers}
	req.SetBasicAuth("callback", secret)
	sign := hmac.New(sha256.New, []byte(secret))
	_, _ = sign.Write([]byte("1730000000token"))
	mailgunBody := fmt.Sprintf(`{"signature":{"timestamp":"1730000000","token":"token","signature":"%x"},"event-data":{"event":"failed","severity":"permanent","id":"mailgun-event","recipient":"Member@example.com","message":{"headers":{"message-id":"sent@example.com"}}}}`, sign.Sum(nil))
	for mode, executor := range map[string]integrations.CallbackExecutor{
		"embedded": registry, "remote": newRemoteFixture(t, registry).(integrations.CallbackExecutor),
	} {
		t.Run(mode, func(t *testing.T) {
			for _, scenario := range []struct {
				request   *v1.VerifyCallbackRequest
				eventID   string
				messageID string
			}{
				{&v1.VerifyCallbackRequest{ProviderId: "postmark", Method: "POST", Headers: []*v1.CallbackHeader{{Name: "Authorization", Values: [][]byte{[]byte(headers.Get("Authorization"))}}}, Credentials: map[string]string{"user": "callback", "password": secret}, Body: []byte(`{"RecordType":"Bounce","Type":"HardBounce","ID":42,"MessageID":"postmark-message","Email":"Member@example.com"}`)}, "42", "postmark-message"},
				{&v1.VerifyCallbackRequest{ProviderId: "mailgun", Method: "POST", Credentials: map[string]string{"signingKey": secret}, Body: []byte(mailgunBody)}, "mailgun-event", "<sent@example.com>"},
			} {
				t.Run(scenario.request.ProviderId, func(t *testing.T) {
					for range 2 {
						reply, err := executor.VerifyCallback(t.Context(), scenario.request)
						if err != nil || reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(reply.GetNotices()) != 1 {
							t.Fatalf("verify: %v %v", reply, err)
						}
						notice := reply.GetNotices()[0]
						if notice.GetEventId() != scenario.eventID || notice.GetMessageId() != scenario.messageID || notice.GetDestination() != "member@example.com" || notice.GetStatus() != v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED || !notice.GetEmail().GetHardBounce() {
							t.Fatalf("unexpected notice: %v", notice)
						}
					}
					scenario.request.Credentials = nil
					reply, err := executor.VerifyCallback(t.Context(), scenario.request)
					if err != nil || reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC || len(reply.GetNotices()) != 0 {
						t.Fatalf("unverified result: %v %v", reply, err)
					}
				})
			}
			reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{ProviderId: "smtp", Method: "POST"})
			if err != nil || reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED {
				t.Fatalf("plain SMTP reports feedback: %v %v", reply, err)
			}
		})
	}
}
