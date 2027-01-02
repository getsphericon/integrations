package smtp_test

import (
	"testing"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/jsontest"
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

func TestMailjetCallbacks(t *testing.T) {
	mailjet := func(body string) *v1.VerifyCallbackRequest { return basicCallback(smtp.MailjetID, webhookLogin, body) }
	const reason = "Host or domain name not found"
	soft := jsontest.Edit(t, mailjetBounce, jsontest.Replace("/hard_bounce", false))
	sender := jsontest.Edit(t, mailjetBounce, jsontest.Replace("/error_related_to", "spam"), jsontest.Replace("/error", "sender blocked"))
	eachExecutor(t, smtp.NewMailjet(smtp.Connection{}, false), func(t *testing.T, verify verifier) {
		for name, tc := range map[string]struct {
			body string
			want []reported
		}{
			"a hard bounce":                {mailjetBounce, []reported{{status: bounced, hard: true, test: true, reason: reason}}},
			"a hard bounce for the sender": {sender, []reported{{status: bounced, test: true, reason: reason}}},
			"a soft bounce":                {soft, []reported{{status: bounced, test: true, reason: reason}}},
			"a delivery":                   {mailjetSent, []reported{{status: delivered}}},
			"a block":                      {mailjetBlocked, []reported{{status: dropped, reason: "user unknown"}}},
			"a complaint":                  {mailjetSpam, []reported{{status: complained}}},
			"an unsubscription":            {mailjetUnsub, nil},
			"an open":                      {`{"event":"open","time":1,"email":"member@example.com"}`, nil},
		} {
			t.Run(name, func(t *testing.T) { assertNotices(t, verify(t, mailjet(tc.body)), tc.want...) })
		}
		// An event that cannot be read does not hold back the ones beside it.
		for name, bad := range map[string]string{
			"a flag that is a string": jsontest.Edit(t, mailjetBounce, jsontest.Replace("/hard_bounce", "yes")),
			"no time":                 jsontest.Edit(t, mailjetSent, jsontest.Remove("/time")),
			"no MessageID":            jsontest.Edit(t, mailjetSent, jsontest.Remove("/MessageID")),
			"no address":              jsontest.Edit(t, mailjetSent, jsontest.Remove("/email")),
			"a name that is a number": `{"event":42}`,
		} {
			t.Run("beside "+name, func(t *testing.T) {
				assertNotices(t, verify(t, mailjet(batch(bad, mailjetSpam, mailjetUnsub))), reported{status: complained})
			})
		}
		assertEventID(t, verify, mailjet, mailjetBounce, jsontest.Replace("/mj_contact_id", 1),
			jsontest.Replace("/event", "spam"), jsontest.Replace("/time", 1430812196),
			jsontest.Replace("/MessageID", 13792286917004337), jsontest.Replace("/email", "other@example.com"))
		assertOutcomes(t, verify, map[string]outcome{
			"another password":         {withPassword(mailjet(mailjetBounce), "other"), unauthentic},
			"not JSON":                 {mailjet(`{`), malformed},
			"nothing that can be read": {mailjet(`[{"event":"sent"}]`), unreadable},
		})
	})
}
