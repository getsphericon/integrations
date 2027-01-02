package smtp_test

import (
	"net/url"
	"testing"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/smtp"
	"github.com/stretchr/testify/assert"
)

// SMTP2GO publishes no example, so this is written from its table of webhook parameters
// (https://developers.smtp2go.com/docs/webhooks-overview).
const smtp2goBounce = `{"event":"bounce","time":"2026-12-25T10:00:00Z","sendtime":"2026-12-25T09:59:00Z","sender":"news@example.com","from_address":"news@example.com","rcpt":"Member@example.com","auth":"example-smtp-user","host":"mx.example.com","message":"550 5.1.1 user unknown","email_id":"1TTTHD-0001Su-V0","id":"8d2c","message-id":"<om-7@example.com>","bounce":"hard","subject":"News","X-Sphericon-Origin":"test"}`

func TestSMTP2GOCallbacks(t *testing.T) {
	smtp2go := func(body string) *v1.VerifyCallbackRequest { return basicCallback(smtp.SMTP2GOID, webhookLogin, body) }
	event := func(name string) string { return jsontest.Edit(t, smtp2goBounce, jsontest.Replace("/event", name)) }
	notice := func(status v1.DeliveryStatus, hard bool) []reported {
		return []reported{{status: status, hard: hard, test: true, reason: "550 5.1.1 user unknown", domain: "example.com"}}
	}
	// form is the bounce as a webhook posts it unless it is set to JSON, under another id of the webhook.
	form := url.Values{
		"event": {"bounce"}, "time": {"2026-12-25T10:00:00Z"}, "rcpt": {"Member@example.com"}, "email_id": {"1TTTHD-0001Su-V0"},
		"id": {"other"}, "message-id": {"om-7@example.com"}, "bounce": {"hard"}, "x-sphericon-origin": {"test"},
	}.Encode()
	eachExecutor(t, smtp.NewSMTP2GO(smtp.Connection{}, false), func(t *testing.T, verify verifier) {
		for name, tc := range map[string]struct {
			body string
			want []reported
		}{
			"a hard bounce": {smtp2goBounce, notice(bounced, true)},
			"a soft bounce": {jsontest.Edit(t, smtp2goBounce, jsontest.Replace("/bounce", "soft")), notice(bounced, false)},
			"delivered":     {event("delivered"), notice(delivered, false)},
			"reject":        {event("reject"), notice(dropped, false)},
			"spam":          {event("spam"), notice(complained, false)},
			"a form":        {form, []reported{{status: bounced, hard: true, test: true}}},
			"a time that is a number": {
				jsontest.Edit(t, smtp2goBounce, jsontest.Replace("/time", 1798192800), jsontest.Add("/recipients", list{"member@example.com"})),
				notice(bounced, true),
			},
			"processed":   {event("processed"), nil},
			"open":        {event("open"), nil},
			"click":       {event("click"), nil},
			"unsubscribe": {event("unsubscribe"), nil},
			"resubscribe": {event("resubscribe"), nil},
		} {
			t.Run(name, func(t *testing.T) { assertNotices(t, verify(t, smtp2go(tc.body)), tc.want...) })
		}
		assertEventID(t, verify, smtp2go, smtp2goBounce, jsontest.Replace("/id", "other"),
			jsontest.Replace("/event", "spam"), jsontest.Replace("/time", "2026-12-25T10:00:01Z"), jsontest.Replace("/time", 1798192800),
			jsontest.Replace("/email_id", "1TTTHD-0001Su-V1"), jsontest.Replace("/rcpt", "other@example.com"))
		t.Run("a retry as a form", func(t *testing.T) {
			assert.Equal(t, eventID(t, verify(t, smtp2go(smtp2goBounce))), eventID(t, verify(t, smtp2go(form))))
		})
		assertOutcomes(t, verify, map[string]outcome{
			"another password": {withPassword(smtp2go(smtp2goBounce), "other"), unauthentic},
			"not JSON":         {smtp2go(`{`), malformed},
			"no form":          {smtp2go(`event=%zz`), malformed},
			"no event":         {smtp2go(`{}`), unreadable},
			"no address":       {smtp2go(`{"event":"delivered","time":"1"}`), unreadable},
			"no time":          {smtp2go(`{"event":"delivered","rcpt":"a@example.com"}`), unreadable},
		})
	})
}
