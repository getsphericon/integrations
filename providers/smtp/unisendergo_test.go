package smtp_test

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/smtp"
)

// unisenderGoBody is a callback of the events, signed with the key as Unisender Go signs one.
func unisenderGoBody(key string, events ...string) string {
	body := `{"auth":"` + key + `","events_by_user":[{"user_id":456,"events":[` + strings.Join(events, ",") + `]}]}`
	sum := md5.Sum([]byte(body))
	return strings.Replace(body, key, hex.EncodeToString(sum[:]), 1)
}

func unisenderGoStatus(status, delivery, response string) string {
	return `{"event_name":"transactional_email_status","event_data":{"job_id":"1a3Q2V-0000OZ-S0",` +
		`"metadata":{"sphericon_message_id":"<om-7@example.com>"},"email":"Member@example.com","status":"` + status +
		`","event_time":"2015-11-30 15:09:42","delivery_info":{"delivery_status":"` + delivery +
		`","destination_response":"` + response + `"}}}`
}

func TestUnisenderGoCallbacks(t *testing.T) {
	unisender := func(body string) *v1.VerifyCallbackRequest {
		return callback(smtp.UnisenderGoID, map[string]string{"apiKey": "example-api-key"}, body)
	}
	signed := func(events ...string) *v1.VerifyCallbackRequest {
		return unisender(unisenderGoBody("example-api-key", events...))
	}
	eachExecutor(t, smtp.NewUnisenderGo(smtp.Connection{}, false), func(t *testing.T, verify func(*v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse) {
		one := func(event string) *v1.DeliveryNotice {
			notices := verify(signed(event)).GetNotices().GetNotices()
			if len(notices) != 1 {
				t.Fatalf("%s reports %v", event, notices)
			}
			return notices[0]
		}
		unknown := unisenderGoStatus("hard_bounced", "err_user_unknown", "550 5.1.1 no such user")
		for event, want := range map[string]reported{
			unisenderGoStatus("delivered", "ok_delivered", "250 2.0.0 OK"):        {status: delivered},
			unisenderGoStatus("soft_bounced", "err_will_retry", "451 4.3.2 busy"): {status: delayed},
			unisenderGoStatus("spam", "ok_fbl", ""):                               {status: complained},
			unknown:                                                               {status: bounced, hard: true},
			unisenderGoStatus("hard_bounced", "err_domain_inactive", ""):          {status: bounced},
			unisenderGoStatus("hard_bounced", "err_mailbox_discarded", ""):        {status: bounced, hard: true},
			unisenderGoStatus("hard_bounced", "err_lost", ""):                     {status: dropped},
			unisenderGoStatus("hard_bounced", "err_internal", ""):                 {status: dropped},
			unisenderGoStatus("hard_bounced", "err_spam_removed", ""):             {status: dropped},
			unisenderGoStatus("hard_bounced", "err_spam_rejected", "550 5.7.1"):   {status: bounced},
			unisenderGoStatus("hard_bounced", "", ""):                             {status: bounced},
			unisenderGoStatus("hard_bounced", "err_unsubscribed", ""):             {status: dropped},
			unisenderGoStatus("hard_bounced", "skip_dup_mailbox_full", ""):        {status: dropped},
		} {
			want.id = one(event).GetEventId()
			assertNotices(t, verify(signed(event)), want)
		}
		bounce := one(unknown)
		if bounce.GetMessageId() != "<om-7@example.com>" || bounce.GetDestination() != "member@example.com" ||
			bounce.GetEmail().GetEnhancedStatusCode() != "5.1.1" || bounce.GetEmail().GetTestSend() {
			t.Errorf("a bounce reads as %v", bounce)
		}
		test := one(strings.Replace(unknown, `"sphericon_message_id":"<om-7@example.com>"`, `"sphericon_origin":"test"`, 1))
		if !test.GetEmail().GetTestSend() || test.GetMessageId() != "" {
			t.Errorf("a test send reads as %v", test)
		}
		if one(unisenderGoStatus("delivered", "", "")).GetEventId() == bounce.GetEventId() {
			t.Error("an event id does not follow its event")
		}
		// One call holds several events; the ones with nothing to report do not hold back the rest.
		assertNotices(t, verify(signed(unisenderGoStatus("opened", "", ""), `{"event_name":"transactional_spam_block","event_data":{}}`, `{"event_name":7}`, unknown)),
			reported{id: bounce.GetEventId(), status: bounced, hard: true})
		for _, event := range []string{
			unisenderGoStatus("accepted", "", ""), unisenderGoStatus("sent", "", ""), unisenderGoStatus("clicked", "", ""),
			unisenderGoStatus("unsubscribed", "", ""), unisenderGoStatus("subscribed", "", ""),
		} {
			assertNotices(t, verify(signed(event)))
		}

		rotated := signed(unknown)
		rotated.Account.Access = integrations.ByCredentials(map[string]string{"apiKey": "new-api-key", "previousApiKey": "example-api-key"})
		assertNotices(t, verify(rotated), reported{id: bounce.GetEventId(), status: bounced, hard: true})
		unset := signed(unknown)
		unset.Account.Access = integrations.ByCredentials(nil)
		tampered := signed(unknown)
		tampered.Body = []byte(strings.Replace(string(tampered.Body), "Member@", "other@", 1))
		const unreadable = v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE
		assertOutcomes(t, verify, map[*v1.VerifyCallbackRequest]v1.CallbackOutcome{
			unset:    unauthentic,
			tampered: unauthentic,
			unisender(unisenderGoBody("other-api-key", unknown)):           unauthentic,
			unisender(`{"events_by_user":[]}`):                             unauthentic,
			unisender(`{"auth":7}`):                                        unauthentic,
			unisender(`{`):                                                 malformed,
			signed(`{"event_name":"transactional_email_status"}`):          unreadable,
			signed(strings.Replace(unknown, "Member@example.com", "", 1)):  unreadable,
			signed(strings.Replace(unknown, "2015-11-30 15:09:42", "", 1)): unreadable,
		})
	})
}

func TestUnisenderGoEchoHeader(t *testing.T) {
	adapter := smtp.NewUnisenderGo(smtp.Connection{}, false).Manifest.GetInboundAdapters()[0]
	ids, origin := adapter.GetMessageIdHeaders(), adapter.GetOriginHeaders()
	if len(ids) != 1 || len(origin) != 1 || ids[0].GetName() != "X-UNISENDER-GO" || origin[0].GetName() != ids[0].GetName() {
		t.Fatalf("echoes %v and %v", ids, origin)
	}
	for placeholder, header := range map[string]*v1.EchoHeader{"{message_id}": ids[0], "{origin}": origin[0]} {
		var options struct {
			Skip     int               `json:"skip_unsubscribe"`
			Links    *int              `json:"track_links"`
			Read     *int              `json:"track_read"`
			Strict   bool              `json:"strict"`
			Metadata map[string]string `json:"global_metadata"`
		}
		if err := json.Unmarshal([]byte(header.GetValue()), &options); err != nil {
			t.Fatal(err)
		}
		if options.Skip != 1 || options.Links == nil || *options.Links != 0 || options.Read == nil || *options.Read != 0 ||
			!options.Strict || len(options.Metadata) != 1 || !strings.Contains(header.GetValue(), placeholder) {
			t.Errorf("the header is %s", header.GetValue())
		}
	}
}

// Unisender Go asks an address with an unsigned GET before it saves a webhook of it.
func TestUnisenderGoAnswersTheRegistrationCheck(t *testing.T) {
	eachExecutor(t, smtp.NewUnisenderGo(smtp.Connection{}, false), func(t *testing.T, verify func(*v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse) {
		reply := verify(&v1.VerifyCallbackRequest{Account: &v1.Account{ProviderId: smtp.UnisenderGoID, SettingsVersion: 1}, Method: "GET"})
		if reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || reply.GetChallenge().GetStatusCode() != 200 ||
			reply.GetNotices() != nil {
			t.Errorf("the check is answered %v", reply)
		}
	})
}
