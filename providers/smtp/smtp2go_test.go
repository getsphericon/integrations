package smtp_test

import (
	"net/url"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/smtp"
)

// SMTP2GO publishes no example, so this is written from its table of webhook parameters
// (https://developers.smtp2go.com/docs/webhooks-overview).
const smtp2goBounce = `{"event":"bounce","time":"2026-12-25T10:00:00Z","sendtime":"2026-12-25T09:59:00Z","sender":"news@example.com","from_address":"news@example.com","rcpt":"Member@example.com","auth":"example-smtp-user","host":"mx.example.com","message":"550 5.1.1 user unknown","email_id":"1TTTHD-0001Su-V0","id":"8d2c","message-id":"<om-7@example.com>","bounce":"hard","subject":"News","X-Sphericon-Origin":"test"}`

func TestSMTP2GOCallbacks(t *testing.T) {
	smtp2go := func(body string) *v1.VerifyCallbackRequest { return basicCallback(smtp.SMTP2GOID, body) }
	eachExecutor(t, smtp.NewSMTP2GO(smtp.Connection{}, false), func(t *testing.T, verify func(*v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse) {
		event := func(name string) string {
			return strings.Replace(smtp2goBounce, `"event":"bounce"`, `"event":"`+name+`"`, 1)
		}
		one := func(body string) *v1.DeliveryNotice {
			notices := verify(smtp2go(body)).GetNotices().GetNotices()
			if len(notices) != 1 {
				t.Fatalf("%s reports %v", body, notices)
			}
			return notices[0]
		}
		for body, want := range map[string]reported{
			smtp2goBounce: {status: bounced, hard: true},
			strings.Replace(smtp2goBounce, `"bounce":"hard"`, `"bounce":"soft"`, 1): {status: bounced},
			event("delivered"): {status: delivered},
			event("reject"):    {status: dropped},
			event("spam"):      {status: complained},
		} {
			want.id = one(body).GetEventId()
			assertNotices(t, verify(smtp2go(body)), want)
		}
		bounce := one(smtp2goBounce)
		if !bounce.GetEmail().GetTestSend() || bounce.GetDestination() != "member@example.com" || bounce.GetEmail().GetSendingDomain() != "example.com" {
			t.Errorf("a bounce reads as %v", bounce)
		}
		// Another delivery of the same event, under another webhook id and as a form.
		form := url.Values{}
		for name, value := range map[string]string{
			"event": "bounce", "time": "2026-12-25T10:00:00Z", "rcpt": "Member@example.com", "email_id": "1TTTHD-0001Su-V0",
			"id": "other", "message-id": "om-7@example.com", "bounce": "hard", "x-sphericon-origin": "test",
		} {
			form.Set(name, value)
		}
		again := one(form.Encode())
		if again.GetEventId() != bounce.GetEventId() || again.GetMessageId() != "<om-7@example.com>" || !again.GetEmail().GetTestSend() {
			t.Errorf("a form reads as %v", again)
		}
		if one(event("spam")).GetEventId() == bounce.GetEventId() {
			t.Error("an event id does not follow its event")
		}
		numbered := strings.Replace(smtp2goBounce, `"time":"2026-12-25T10:00:00Z"`, `"time":1798192800,"recipients":["member@example.com"]`, 1)
		if one(numbered).GetEventId() == "" {
			t.Error("no event id")
		}
		for _, name := range []string{"processed", "open", "click", "unsubscribe", "resubscribe"} {
			assertNotices(t, verify(smtp2go(event(name))))
		}

		forged := smtp2go(smtp2goBounce)
		forged.Account.Access = integrations.ByCredentials(map[string]string{"user": "callback", "password": "other"})
		unset := smtp2go(smtp2goBounce)
		unset.Account.Access = integrations.ByCredentials(nil)
		const unreadable = v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE
		assertOutcomes(t, verify, map[*v1.VerifyCallbackRequest]v1.CallbackOutcome{
			forged:               unauthentic,
			unset:                unauthentic,
			smtp2go(`{`):         malformed,
			smtp2go(`event=%zz`): malformed,
			smtp2go(`{}`):        unreadable,
			smtp2go(`{"event":"delivered","time":"1"}`):             unreadable,
			smtp2go(`{"event":"delivered","rcpt":"a@example.com"}`): unreadable,
		})
	})
}
