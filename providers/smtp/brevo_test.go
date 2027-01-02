package smtp_test

import (
	"testing"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/smtp"
)

// The sample of Brevo's hard_bounce reference, with an example.com person and the echoed headers.
const brevoHardBounce = `{"event":"hard_bounce","email":"Member@example.com","id":26224,"date":"2020-10-09 00:00:00","ts":1604933619,"message-id":"<201798300811.5787683@relay.example.com>","ts_event":1604933654,"subject":"My first Transactional","X-Mailin-custom":"<om-7@example.com>","sending_ip":"192.0.2.1","template_id":22,"tags":["sphericon-origin-test"],"reason":"server is down","ts_epoch":1604933653,"source":"SMTP"}`

// brevoNotice is what an event of the sample reports, by its status.
func brevoNotice(status v1.DeliveryStatus, hard bool) reported {
	return reported{status: status, hard: hard, test: true, reason: "server is down"}
}

func TestBrevoCallbacks(t *testing.T) {
	brevo := func(body string) *v1.VerifyCallbackRequest { return basicCallback(smtp.BrevoID, webhookLogin, body) }
	event := func(name string) string { return jsontest.Edit(t, brevoHardBounce, jsontest.Replace("/event", name)) }
	eachExecutor(t, smtp.NewBrevo(smtp.Connection{}, false), func(t *testing.T, verify verifier) {
		for name, tc := range map[string]struct {
			body string
			want []reported
		}{
			"hard_bounce":   {brevoHardBounce, []reported{brevoNotice(bounced, true)}},
			"soft_bounce":   {event("soft_bounce"), []reported{brevoNotice(bounced, false)}},
			"delivered":     {event("delivered"), []reported{brevoNotice(delivered, false)}},
			"deferred":      {event("deferred"), []reported{brevoNotice(delayed, false)}},
			"blocked":       {event("blocked"), []reported{brevoNotice(dropped, false)}},
			"invalid_email": {event("invalid_email"), []reported{brevoNotice(dropped, false)}},
			"error":         {event("error"), []reported{brevoNotice(dropped, false)}},
			"spam":          {event("spam"), []reported{brevoNotice(complained, false)}},
			"complaint":     {event("complaint"), []reported{brevoNotice(complained, false)}},
			"request":       {event("request"), nil},
			"the tag of the X-Mailin-Tag header": {
				jsontest.Edit(t, brevoHardBounce, jsontest.Remove("/tags"), jsontest.Add("/tag", "sphericon-origin-test")),
				[]reported{brevoNotice(bounced, true)},
			},
			"a batch": {
				batch(event("delivered"), event("unique_opened"), event("spam")),
				[]reported{brevoNotice(delivered, false), brevoNotice(complained, false)},
			},
		} {
			t.Run(name, func(t *testing.T) { assertNotices(t, verify(t, brevo(tc.body)), tc.want...) })
		}
		assertEventID(t, verify, brevo, brevoHardBounce, jsontest.Replace("/ts_epoch", 1604933700),
			jsontest.Replace("/event", "soft_bounce"), jsontest.Replace("/ts_event", 1604933655),
			jsontest.Replace("/message-id", "<another@relay.example.com>"), jsontest.Replace("/email", "other@example.com"))
		assertOutcomes(t, verify, map[string]outcome{
			"another password":   {withPassword(brevo(brevoHardBounce), "other"), unauthentic},
			"not JSON":           {brevo(`{`), malformed},
			"null":               {brevo(`null`), unreadable},
			"nothing":            {brevo(``), malformed},
			"events in no array": {brevo(event("delivered") + "," + event("spam")), malformed},
		})
	})
}

// An event that cannot be read does not hold back the ones beside it.
func TestBrevoReadsEachEventByItself(t *testing.T) {
	brevo := func(body string) *v1.VerifyCallbackRequest { return basicCallback(smtp.BrevoID, webhookLogin, body) }
	complaint := jsontest.Edit(t, brevoHardBounce, jsontest.Replace("/event", "spam"))
	untagged := jsontest.Edit(t, complaint, jsontest.Remove("/tags"))
	eachExecutor(t, smtp.NewBrevo(smtp.Connection{}, false), func(t *testing.T, verify verifier) {
		for name, bad := range map[string]string{
			"a time that is an object":  jsontest.Edit(t, brevoHardBounce, jsontest.Replace("/ts", object{})),
			"no time":                   `{"event":"delivered","email":"member@example.com"}`,
			"no address":                `{"event":"delivered","ts":1}`,
			"a name that is a number":   `{"event":42}`,
			"an ignored event, by name": `{"event":"opened","email":["x"],"tags":"y"}`,
		} {
			t.Run(name, func(t *testing.T) {
				assertNotices(t, verify(t, brevo(batch(bad, complaint))), brevoNotice(complained, false))
			})
		}
		// A tag that is not a string does not lose the event.
		for name, tc := range map[string]struct {
			tag  any
			test bool
		}{
			"a tag":                         {"sphericon-origin-test", true},
			"a list":                        {list{"sphericon-origin-test"}, true},
			"a list in a string":            {jsontest.Of(list{"other", "sphericon-origin-test"}), true},
			"another tag":                   {"sphericon-origin-tests", false},
			"a list of another in a string": {jsontest.Of(list{"sphericon-origin-tests"}), false},
			"an object":                     {object{"a": "sphericon-origin-test"}, false},
			"null":                          {nil, false},
		} {
			t.Run("tagged with "+name, func(t *testing.T) {
				want := brevoNotice(complained, false)
				want.test = tc.test
				assertNotices(t, verify(t, brevo(jsontest.Edit(t, untagged, jsontest.Add("/tag", tc.tag)))), want)
			})
		}
		assertOutcomes(t, verify, map[string]outcome{
			"nothing that can be read": {brevo(`[{"event":"delivered"}]`), unreadable},
		})
	})
}
