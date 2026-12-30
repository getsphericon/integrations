package smtp_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/smtp"
)

// The samples of Mailjet's event types reference, with an example.com person and the echoed headers.
const (
	mailjetBounce  = `{"event":"bounce","time":1430812195,"MessageID":13792286917004336,"Message_GUID":"1ab23cd4-e567-8901-2345-6789f0gh1i2j","email":"Member@example.com","mj_campaign_id":0,"mj_contact_id":0,"customcampaign":"","CustomID":"sphericon-origin-test","Payload":"<om-7@example.com>","blocked":false,"hard_bounce":true,"error_related_to":"recipient","error":"user unknown","comment":"Host or domain name not found"}`
	mailjetSent    = `{"event":"sent","time":1433333949,"MessageID":19421777835146490,"email":"member@example.com","mj_message_id":"19421777835146490","smtp_reply":"sent (250 2.0.0 OK)","CustomID":"","Payload":"<om-7@example.com>"}`
	mailjetBlocked = `{"event":"blocked","time":1430812195,"MessageID":13792286917004336,"email":"member@example.com","CustomID":"helloworld","Payload":"<om-7@example.com>","error_related_to":"recipient","error":"user unknown"}`
	mailjetSpam    = `{"event":"spam","time":1430812195,"MessageID":13792286917004336,"email":"member@example.com","CustomID":"helloworld","Payload":"<om-7@example.com>","source":"JMRPP"}`
	mailjetUnsub   = `{"event":"unsub","time":1433334941,"MessageID":20547674933128000,"email":"member@example.com","mj_list_id":1}`
)

func basicCallback(provider, body string) *v1.VerifyCallbackRequest {
	basic := &http.Request{Header: http.Header{}}
	basic.SetBasicAuth("callback", "secret")
	return callback(provider, map[string]string{"user": "callback", "password": "secret"}, body,
		"Authorization", basic.Header.Get("Authorization"))
}

func TestMailjetCallbacks(t *testing.T) {
	mailjet := func(body string) *v1.VerifyCallbackRequest { return basicCallback(smtp.MailjetID, body) }
	eachExecutor(t, smtp.NewMailjet(smtp.Connection{}, false), func(t *testing.T, verify func(*v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse) {
		one := func(body string) *v1.DeliveryNotice {
			notices := verify(mailjet(body)).GetNotices().GetNotices()
			if len(notices) != 1 {
				t.Fatalf("%s reports %v", body, notices)
			}
			return notices[0]
		}
		soft := strings.Replace(mailjetBounce, `"hard_bounce":true`, `"hard_bounce":false`, 1)
		sender := strings.Replace(mailjetBounce, `"error_related_to":"recipient","error":"user unknown"`, `"error_related_to":"spam","error":"sender blocked"`, 1)
		for body, want := range map[string]reported{
			mailjetBounce:  {status: bounced, hard: true},
			sender:         {status: bounced},
			soft:           {status: bounced},
			mailjetSent:    {status: delivered},
			mailjetBlocked: {status: dropped},
			mailjetSpam:    {status: complained},
		} {
			want.id = one(body).GetEventId()
			assertNotices(t, verify(mailjet(body)), want)
		}
		bounce := one(mailjetBounce)
		if !bounce.GetEmail().GetTestSend() || bounce.GetDestination() != "member@example.com" || bounce.GetEmail().GetReason() != "Host or domain name not found" {
			t.Errorf("a bounce reads as %v", bounce)
		}
		if one(mailjetSent).GetEmail().GetTestSend() {
			t.Error("a send with no origin reads as a test")
		}
		later := strings.Replace(mailjetBounce, "1430812195", "1430812196", 1)
		if one(later).GetEventId() == bounce.GetEventId() {
			t.Error("an event id does not follow its event")
		}

		for _, bad := range []string{
			strings.Replace(mailjetBounce, `"hard_bounce":true`, `"hard_bounce":"yes"`, 1),
			`{"event":"sent","email":"member@example.com"}`,
			`{"event":42}`,
		} {
			if notice := one("[" + bad + "," + mailjetSpam + "," + mailjetUnsub + "]"); notice.GetStatus() != complained {
				t.Errorf("beside %s the batch reports %v", bad, notice)
			}
		}
		assertNotices(t, verify(mailjet(mailjetUnsub)))
		assertNotices(t, verify(mailjet(`{"event":"open","time":1,"email":"member@example.com"}`)))

		forged := mailjet(mailjetBounce)
		forged.Account.Access = integrations.ByCredentials(map[string]string{"user": "callback", "password": "other"})
		unset := mailjet(mailjetBounce)
		unset.Account.Access = integrations.ByCredentials(nil)
		assertOutcomes(t, verify, map[*v1.VerifyCallbackRequest]v1.CallbackOutcome{
			forged:                        unauthentic,
			unset:                         unauthentic,
			mailjet(`{`):                  malformed,
			mailjet(`[{"event":"sent"}]`): v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE,
		})
	})
}
