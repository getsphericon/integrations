package smtp_test

import (
	"maps"
	"testing"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/smtp"
)

// The samples of SocketLabs' event reference, with an example.com person and the echoed headers.
var (
	socketlabsFailed = socketlabsEcho(object{
		"Type": "Failed", "DateTime": "2023-06-12T13:34:56.6194215Z", "Address": "Member@example.com", "FromAddress": "news@example.com",
		"FailureCode": 2001, "FailureType": "Permanent", "Reason": "550-5.1.1 The email account that you tried to reach does not exist.",
		"BounceStatus": "", "DiagnosticCode": "",
	})
	socketlabsSent = socketlabsEcho(object{
		"Type": "Delivered", "DateTime": "2023-06-09T13:55:53.7627979Z", "Address": "member@example.com",
		"Response": "250 2.0.0 Message accepted for delivery\r\n",
	})
	socketlabsWaiting = socketlabsEcho(object{
		"Type": "Deferred", "DateTime": "2023-06-12T13:34:56.6194215Z", "Address": "member@example.com", "DeferralCode": 4999,
		"Reason": "450 4.3.2 Service currently unavailable",
	})
)

// The reference's complaint carries no Data.
const socketlabsComplaint = `{"Type":"Complaint","DateTime":"2023-06-10T23:56:23.7189637Z","MailingId":"sphericon-origin-test","MessageId":"129957964","Address":"member@example.com","SecretKey":"secret","FblType":"abuse","UserAgent":"ReturnPathFBL/2.0","From":"news@example.com","To":"member@example.com","Length":"35117","ServerId":12345}`

// socketlabsEcho is an event of a message that was sent with the headers of the relay.
func socketlabsEcho(event object) string {
	maps.Copy(event, object{
		"SecretKey": "secret", "ServerId": 12345, "MailingId": "sphericon-origin-test", "MessageId": "1209957964",
		"Data": object{"Meta": list{}, "Tags": list{"Transactional", "sphericon-message-id:<om-7@example.com>"}},
	})
	return jsontest.Of(event)
}

func TestSocketLabsCallbacks(t *testing.T) {
	socketlabs := func(body string) *v1.VerifyCallbackRequest {
		return callback(smtp.SocketLabsID, map[string]string{"secretKey": "secret"}, body)
	}
	// failed is the sample with another code, which is a number or a string, type, status and reply.
	failed := func(code any, kind, status, reason string) string {
		return jsontest.Edit(t, socketlabsFailed, jsontest.Replace("/FailureCode", code), jsontest.Replace("/FailureType", kind),
			jsontest.Replace("/BounceStatus", status), jsontest.Replace("/Reason", reason))
	}
	failure := func(status v1.DeliveryStatus, hard bool, code, reason string) []reported {
		return []reported{{status: status, hard: hard, test: true, code: code, reason: reason, domain: "example.com"}}
	}
	eachExecutor(t, smtp.NewSocketLabs(smtp.Connection{}, false), func(t *testing.T, verify verifier) {
		for name, tc := range map[string]struct {
			body string
			want []reported
		}{
			"a failure": {
				socketlabsFailed, failure(bounced, true, "5.1.1", "550-5.1.1 The email account that you tried to reach does not exist."),
			},
			"a delivery":  {socketlabsSent, []reported{{status: delivered, test: true, reason: "250 2.0.0 Message accepted for delivery"}}},
			"a delay":     {socketlabsWaiting, []reported{{status: delayed, test: true, reason: "450 4.3.2 Service currently unavailable"}}},
			"a complaint": {socketlabsComplaint, []reported{{status: complained, test: true, unnamed: true}}},
			// The reference's asynchronous invalid address, "Temporary" with a code in a string.
			"an invalid address, asynchronously": {
				failed("2001", "Temporary", "5.1.10", "550 5.1.10 RecipientNotFound"), failure(bounced, true, "5.1.10", "550 5.1.10 RecipientNotFound"),
			},
			"an invalid address, for now": {failed(2999, "Temporary", "", "451 4.7.1 try later"), failure(bounced, false, "4.7.1", "451 4.7.1 try later")},
			"a full mailbox":              {failed(3001, "Temporary", "", "452-4.2.2 over quota"), failure(bounced, false, "4.2.2", "452-4.2.2 over quota")},
			"a refused message":           {failed("1004", "Temporary", "5.7.1", "550 5.7.1 rejected"), failure(bounced, false, "5.7.1", "550 5.7.1 rejected")},
			"a listed sender":             {failed(1002, "Permanent", "", "550 5.7.1 blocklisted"), failure(bounced, false, "5.7.1", "550 5.7.1 blocklisted")},
			"no class, no such address":   {failed(9999, "Permanent", "", "550-5.1.1 no such user"), failure(bounced, true, "5.1.1", "550-5.1.1 no such user")},
			"no class":                    {failed(9999, "Permanent", "", "550 refused"), failure(bounced, false, "", "550 refused")},
			"no class, suppressed":        {failed(9999, "Suppressed", "", ""), failure(dropped, false, "", "")},

			"out of office": {failed("5001", "Temporary", "", "I am currently out of the office"), nil},
			"informational": {failed(5999, "Temporary", "", "informational"), nil},
			"Queued":        {jsontest.Edit(t, socketlabsSent, jsontest.Replace("/Type", "Queued")), nil},
			"Tracking":      {jsontest.Edit(t, socketlabsSent, jsontest.Replace("/Type", "Tracking")), nil},
			"a validation":  {`{"SecretKey":"secret","ServerId":12345}`, nil},
		} {
			t.Run(name, func(t *testing.T) { assertNotices(t, verify(t, socketlabs(tc.body)), tc.want...) })
		}
		assertEventID(t, verify, socketlabs, socketlabsFailed, jsontest.Replace("/ServerId", 1),
			jsontest.Replace("/Type", "Delivered"), jsontest.Replace("/DateTime", "2023-06-12T13:34:57.6194215Z"),
			jsontest.Replace("/MessageId", "1209957965"), jsontest.Replace("/Address", "other@example.com"))
		assertOutcomes(t, verify, map[string]outcome{
			"another secret":                  {socketlabs(jsontest.Edit(t, socketlabsFailed, jsontest.Replace("/SecretKey", "other"))), unauthentic},
			"no secret":                       {socketlabs(jsontest.Edit(t, socketlabsFailed, jsontest.Remove("/SecretKey"))), unauthentic},
			"unreadable, with another secret": {socketlabs(`{"Type":7,"SecretKey":"other"}`), unauthentic},
			"not JSON":                        {socketlabs(`{`), malformed},
			"a type that is a number":         {socketlabs(`{"SecretKey":"secret","Type":7}`), unreadable},
			"no time":                         {socketlabs(jsontest.Edit(t, socketlabsSent, jsontest.Remove("/DateTime"))), unreadable},
			"no address":                      {socketlabs(jsontest.Edit(t, socketlabsSent, jsontest.Remove("/Address"))), unreadable},
		})
	})
}
