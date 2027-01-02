package smtp_test

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/smtp"
	gocmp "github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

// unisenderGoBody is a callback signed with the key as Unisender Go signs one: over the body that holds the key in the
// place of the signature. Each user is the list of their events.
func unisenderGoBody(key string, users ...[]string) string {
	byUser := lo.Map(users, func(events []string, i int) object {
		return object{"user_id": 456 + i, "events": json.RawMessage(batch(events...))}
	})
	signedWith := func(auth string) string { return jsontest.Of(object{"auth": auth, "events_by_user": byUser}) }
	sum := md5.Sum([]byte(signedWith(key)))
	return signedWith(hex.EncodeToString(sum[:]))
}

// unisenderGoCallback is a callback signed with the key of the credentials.
func unisenderGoCallback(credentials map[string]string, events ...string) *v1.VerifyCallbackRequest {
	return callback(smtp.UnisenderGoID, credentials, unisenderGoBody(credentials["apiKey"], events))
}

func unisenderGoStatus(status, delivery, response string) string {
	return jsontest.Of(object{"event_name": "transactional_email_status", "event_data": object{
		"job_id": "1a3Q2V-0000OZ-S0", "metadata": object{"sphericon_message_id": sentID}, "email": "Member@example.com",
		"status": status, "event_time": "2015-11-30 15:09:42",
		"delivery_info": object{"delivery_status": delivery, "destination_response": response},
	}})
}

func TestUnisenderGoCallbacks(t *testing.T) {
	key := map[string]string{"apiKey": "example-api-key"}
	unisender := func(body string) *v1.VerifyCallbackRequest { return callback(smtp.UnisenderGoID, key, body) }
	signed := func(event string) *v1.VerifyCallbackRequest { return unisenderGoCallback(key, event) }

	const unknownReply = "550 5.1.1 no such user"
	unknown := unisenderGoStatus("hard_bounced", "err_user_unknown", unknownReply)
	bounce := reported{status: bounced, hard: true, code: "5.1.1", reason: unknownReply}
	edited := func(changes ...jsontest.Change) string { return jsontest.Edit(t, unknown, changes...) }

	tampered := signed(unknown)
	tampered.Body = []byte(strings.Replace(string(tampered.Body), "Member@", "other@", 1))
	eachExecutor(t, smtp.NewUnisenderGo(smtp.Connection{}, false), func(t *testing.T, verify verifier) {
		for _, tc := range []struct {
			status, delivery, response string
			want                       []reported
		}{
			{"delivered", "ok_delivered", "250 2.0.0 OK", []reported{{status: delivered, code: "2.0.0", reason: "250 2.0.0 OK"}}},
			{"soft_bounced", "err_will_retry", "451 4.3.2 busy", []reported{{status: delayed, code: "4.3.2", reason: "451 4.3.2 busy"}}},
			{"spam", "ok_fbl", "", []reported{{status: complained, reason: "ok_fbl"}}},
			{"hard_bounced", "err_user_unknown", unknownReply, []reported{bounce}},
			{"hard_bounced", "err_domain_inactive", "", []reported{{status: bounced, reason: "err_domain_inactive"}}},
			{"hard_bounced", "err_mailbox_discarded", "", []reported{{status: bounced, hard: true, reason: "err_mailbox_discarded"}}},
			{"hard_bounced", "err_lost", "", []reported{{status: dropped, reason: "err_lost"}}},
			{"hard_bounced", "err_internal", "", []reported{{status: dropped, reason: "err_internal"}}},
			{"hard_bounced", "err_spam_removed", "", []reported{{status: dropped, reason: "err_spam_removed"}}},
			{"hard_bounced", "err_spam_rejected", "550 5.7.1", []reported{{status: bounced, code: "5.7.1", reason: "550 5.7.1"}}},
			{"hard_bounced", "", "", []reported{{status: bounced}}},
			{"hard_bounced", "err_unsubscribed", "", []reported{{status: dropped, reason: "err_unsubscribed"}}},
			{"hard_bounced", "skip_dup_mailbox_full", "", []reported{{status: dropped, reason: "skip_dup_mailbox_full"}}},
			{"accepted", "", "", nil},
			{"sent", "", "", nil},
			{"clicked", "", "", nil},
			{"unsubscribed", "", "", nil},
			{"subscribed", "", "", nil},
		} {
			t.Run(tc.status+" "+tc.delivery, func(t *testing.T) {
				assertNotices(t, verify(t, signed(unisenderGoStatus(tc.status, tc.delivery, tc.response))), tc.want...)
			})
		}
		t.Run("a test send", func(t *testing.T) {
			sent := edited(jsontest.Replace("/event_data/metadata", object{"sphericon_origin": "test"}))
			want := bounce
			want.test, want.unnamed = true, true
			assertNotices(t, verify(t, signed(sent)), want)
		})
		// One call holds several events; the ones with nothing to report do not hold back the rest.
		t.Run("several events", func(t *testing.T) {
			assertNotices(t, verify(t, unisenderGoCallback(key, unisenderGoStatus("opened", "", ""),
				`{"event_name":"transactional_spam_block","event_data":{}}`, `{"event_name":7}`, unknown)), bounce)
		})
		t.Run("several users", func(t *testing.T) {
			complaint := unisenderGoStatus("spam", "ok_fbl", "")
			assertNotices(t, verify(t, unisender(unisenderGoBody("example-api-key", []string{unknown}, []string{complaint}))),
				bounce, reported{status: complained, reason: "ok_fbl"})
		})
		assertEventID(t, verify, signed, unknown, jsontest.Replace("/event_data/delivery_info/destination_response", "550 5.1.1 unknown"),
			jsontest.Replace("/event_data/job_id", "1a3Q2V-0000OZ-S1"), jsontest.Replace("/event_data/email", "other@example.com"),
			jsontest.Replace("/event_data/status", "delivered"), jsontest.Replace("/event_data/event_time", "2015-11-30 15:09:43"))
		assertOutcomes(t, verify, map[string]outcome{
			"tampered with":           {tampered, unauthentic},
			"another key":             {unisender(unisenderGoBody("other-api-key", []string{unknown})), unauthentic},
			"not signed":              {unisender(`{"events_by_user":[]}`), unauthentic},
			"a signature of a number": {unisender(`{"auth":7}`), unauthentic},
			"not JSON":                {unisender(`{`), malformed},
			"no data":                 {signed(`{"event_name":"transactional_email_status"}`), unreadable},
			"no address":              {signed(edited(jsontest.Replace("/event_data/email", ""))), unreadable},
			"no time":                 {signed(edited(jsontest.Replace("/event_data/event_time", ""))), unreadable},
		})
	})
}

func TestUnisenderGoEchoHeader(t *testing.T) {
	adapters := smtp.NewUnisenderGo(smtp.Connection{}, false).Manifest.GetInboundAdapters()
	require.Len(t, adapters, 1)
	for name, tc := range map[string]struct {
		headers  []*v1.EchoHeader
		metadata object
	}{
		"the Message-ID": {adapters[0].GetMessageIdHeaders(), object{"sphericon_message_id": "{message_id}"}},
		"the origin":     {adapters[0].GetOriginHeaders(), object{"sphericon_origin": "{origin}"}},
	} {
		t.Run(name, func(t *testing.T) {
			require.Len(t, tc.headers, 1)
			assert.Equal(t, "X-UNISENDER-GO", tc.headers[0].GetName())
			jsontest.Same(t, []byte(tc.headers[0].GetValue()), jsontest.Of(object{
				"skip_unsubscribe": 1, "track_links": 0, "track_read": 0, "strict": true, "global_metadata": tc.metadata,
			}))
		})
	}
}

// Unisender Go asks an address with an unsigned GET before it saves a webhook of it.
func TestUnisenderGoAnswersTheRegistrationCheck(t *testing.T) {
	request := callback(smtp.UnisenderGoID, nil, "")
	request.Method = "GET"
	eachExecutor(t, smtp.NewUnisenderGo(smtp.Connection{}, false), func(t *testing.T, verify verifier) {
		assert.Empty(t, gocmp.Diff(&v1.VerifyCallbackResponse{
			Outcome: verified, Result: &v1.VerifyCallbackResponse_Challenge{Challenge: &v1.CallbackChallenge{StatusCode: 200}},
		}, verify(t, request), protocmp.Transform()))
	})
}
