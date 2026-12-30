package smtp_test

import (
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/smtp"
)

// The samples of SocketLabs' event reference, with an example.com person and the echoed headers.
const (
	socketlabsEcho    = `"SecretKey":"secret","ServerId":12345,"MailingId":"sphericon-origin-test","MessageId":"1209957964","Data":{"Meta":[],"Tags":["Transactional","sphericon-message-id:<om-7@example.com>"]}`
	socketlabsFailed  = `{"Type":"Failed","DateTime":"2023-06-12T13:34:56.6194215Z","Address":"Member@example.com","FromAddress":"news@example.com","FailureCode":2001,"FailureType":"Permanent","Reason":"550-5.1.1 The email account that you tried to reach does not exist.","BounceStatus":"","DiagnosticCode":"",` + socketlabsEcho + `}`
	socketlabsSent    = `{"Type":"Delivered","DateTime":"2023-06-09T13:55:53.7627979Z","Address":"member@example.com","Response":"250 2.0.0 Message accepted for delivery\r\n",` + socketlabsEcho + `}`
	socketlabsWaiting = `{"Type":"Deferred","DateTime":"2023-06-12T13:34:56.6194215Z","Address":"member@example.com","DeferralCode":4999,"Reason":"450 4.3.2 Service currently unavailable",` + socketlabsEcho + `}`
	// The reference's complaint carries no Data.
	socketlabsComplaint = `{"Type":"Complaint","DateTime":"2023-06-10T23:56:23.7189637Z","MailingId":"sphericon-origin-test","MessageId":"129957964","Address":"member@example.com","SecretKey":"secret","FblType":"abuse","UserAgent":"ReturnPathFBL/2.0","From":"news@example.com","To":"member@example.com","Length":"35117","ServerId":12345}`
)

func TestSocketLabsCallbacks(t *testing.T) {
	socketlabs := func(body string) *v1.VerifyCallbackRequest {
		return callback(smtp.SocketLabsID, map[string]string{"secretKey": "secret"}, body)
	}
	eachExecutor(t, smtp.NewSocketLabs(smtp.Connection{}, false), func(t *testing.T, verify func(*v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse) {
		one := func(body string) *v1.DeliveryNotice {
			notices := verify(socketlabs(body)).GetNotices().GetNotices()
			if len(notices) != 1 {
				t.Fatalf("%s reports %v", body, notices)
			}
			return notices[0]
		}
		// failed is the sample with another code, type and reply.
		failed := func(code, kind, status, reason string) string {
			return strings.NewReplacer(`2001`, code, `"Permanent"`, `"`+kind+`"`, `"BounceStatus":""`, `"BounceStatus":"`+status+`"`,
				"550-5.1.1 The email account that you tried to reach does not exist.", reason).Replace(socketlabsFailed)
		}
		for body, want := range map[string]reported{
			socketlabsFailed:  {status: bounced, hard: true},
			socketlabsSent:    {status: delivered},
			socketlabsWaiting: {status: delayed},
			// The reference's asynchronous invalid address, "Temporary" with a code in a string.
			failed(`"2001"`, "Temporary", "5.1.10", "550 5.1.10 RecipientNotFound"): {status: bounced, hard: true},
			failed("2999", "Temporary", "", "451 4.7.1 try later"):                  {status: bounced},
			failed("3001", "Temporary", "", "452-4.2.2 over quota"):                 {status: bounced},
			failed(`"1004"`, "Temporary", "5.7.1", "550 5.7.1 rejected"):            {status: bounced},
			failed("1002", "Permanent", "", "550 5.7.1 blocklisted"):                {status: bounced},
			failed("9999", "Permanent", "", "550-5.1.1 no such user"):               {status: bounced, hard: true},
			failed("9999", "Permanent", "", "550 refused"):                          {status: bounced},
			failed("9999", "Suppressed", "", ""):                                    {status: dropped},
		} {
			want.id = one(body).GetEventId()
			assertNotices(t, verify(socketlabs(body)), want)
		}
		bounce := one(socketlabsFailed)
		if !bounce.GetEmail().GetTestSend() || bounce.GetDestination() != "member@example.com" ||
			bounce.GetEmail().GetEnhancedStatusCode() != "5.1.1" || bounce.GetEmail().GetSendingDomain() != "example.com" {
			t.Errorf("a bounce reads as %v", bounce)
		}
		complaint := one(socketlabsComplaint)
		if complaint.GetStatus() != complained || complaint.GetMessageId() != "" || !complaint.GetEmail().GetTestSend() {
			t.Errorf("a complaint reads as %v", complaint)
		}
		if one(socketlabsSent).GetEventId() == bounce.GetEventId() {
			t.Error("an event id does not follow its event")
		}

		for _, body := range []string{
			failed(`"5001"`, "Temporary", "", "I am currently out of the office"),
			failed("5999", "Temporary", "", "informational"),
			strings.Replace(socketlabsSent, "Delivered", "Queued", 1),
			strings.Replace(socketlabsSent, "Delivered", "Tracking", 1),
			`{"SecretKey":"secret","ServerId":12345}`,
		} {
			assertNotices(t, verify(socketlabs(body)))
		}

		unset := socketlabs(socketlabsFailed)
		unset.Account.Access = integrations.ByCredentials(nil)
		rotated := socketlabs(socketlabsFailed)
		rotated.Account.Access = integrations.ByCredentials(map[string]string{"secretKey": "new", "previousSecretKey": "secret"})
		assertNotices(t, verify(rotated), reported{id: bounce.GetEventId(), status: bounced, hard: true})
		const unreadable = v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE
		assertOutcomes(t, verify, map[*v1.VerifyCallbackRequest]v1.CallbackOutcome{
			unset: unauthentic,
			socketlabs(strings.Replace(socketlabsFailed, `"secret"`, `"other"`, 1)):       unauthentic,
			socketlabs(strings.Replace(socketlabsFailed, `"SecretKey":"secret",`, ``, 1)): unauthentic,
			socketlabs(`{"Type":7,"SecretKey":"other"}`):                                  unauthentic,
			socketlabs(`{`): malformed,
			socketlabs(`{"SecretKey":"secret","Type":7}`):                                unreadable,
			socketlabs(`{"SecretKey":"secret","Type":"Delivered","Address":"a@b.test"}`): unreadable,
		})
	})
}
