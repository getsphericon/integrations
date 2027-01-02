package smtp_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/smtp"
)

// The sample of Brevo's hard_bounce reference, with an example.com person and the echoed headers.
const brevoHardBounce = `{"event":"hard_bounce","email":"Member@example.com","id":26224,"date":"2020-10-09 00:00:00","ts":1604933619,"message-id":"<201798300811.5787683@relay.example.com>","ts_event":1604933654,"subject":"My first Transactional","X-Mailin-custom":"<om-7@example.com>","sending_ip":"192.0.2.1","template_id":22,"tags":["sphericon-origin-test"],"reason":"server is down","ts_epoch":1604933653,"source":"SMTP"}`

func brevo(body string) *v1.VerifyCallbackRequest {
	basic := &http.Request{Header: http.Header{}}
	basic.SetBasicAuth("callback", "secret")
	return callback(smtp.BrevoID, map[string]string{"user": "callback", "password": "secret"}, body,
		"Authorization", basic.Header.Get("Authorization"))
}

func TestBrevoCallbacks(t *testing.T) {
	eachExecutor(t, smtp.NewBrevo(smtp.Connection{}, false), func(t *testing.T, verify func(*v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse) {
		event := func(name string) string { return strings.Replace(brevoHardBounce, "hard_bounce", name, 1) }
		id := func(body string) string {
			notices := verify(brevo(body)).GetNotices().GetNotices()
			if len(notices) != 1 || !notices[0].GetEmail().GetTestSend() {
				t.Fatalf("got %v", notices)
			}
			return notices[0].GetEventId()
		}
		for name, want := range map[string]reported{
			"hard_bounce":   {status: bounced, hard: true},
			"soft_bounce":   {status: bounced},
			"delivered":     {status: delivered},
			"deferred":      {status: delayed},
			"blocked":       {status: dropped},
			"invalid_email": {status: dropped},
			"error":         {status: dropped},
			"spam":          {status: complained},
			"complaint":     {status: complained},
		} {
			want.id = id(event(name))
			assertNotices(t, verify(brevo(event(name))), want)
		}
		first, again := id(brevoHardBounce), id(brevoHardBounce)
		if first != again || first == id(event("soft_bounce")) {
			t.Error("an event id does not follow its event")
		}
		// The tag of the X-Mailin-Tag header arrives in "tag".
		if id(strings.Replace(brevoHardBounce, `"tags":["sphericon-origin-test"]`, `"tag":"sphericon-origin-test"`, 1)) == "" {
			t.Error("no event id")
		}
		batch := "[" + event("delivered") + "," + event("unique_opened") + "," + event("spam") + "]"
		if got := verify(brevo(batch)).GetNotices().GetNotices(); len(got) != 2 {
			t.Errorf("a batch reports %v", got)
		}
		assertNotices(t, verify(brevo(event("request"))))

		forged := brevo(brevoHardBounce)
		forged.Account.Access = integrations.ByCredentials(map[string]string{"user": "callback", "password": "other"})
		assertOutcomes(t, verify, map[*v1.VerifyCallbackRequest]v1.CallbackOutcome{
			forged:        unauthentic,
			brevo(`{`):    malformed,
			brevo(`null`): v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE,
			brevo(``):     malformed,
			brevo(event("delivered") + "," + event("spam")): malformed,
		})
	})
}

// An event that cannot be read does not hold back the ones beside it.
func TestBrevoReadsEachEventByItself(t *testing.T) {
	complaint := strings.Replace(brevoHardBounce, "hard_bounce", "spam", 1)
	eachExecutor(t, smtp.NewBrevo(smtp.Connection{}, false), func(t *testing.T, verify func(*v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse) {
		for _, bad := range []string{
			strings.Replace(brevoHardBounce, `"ts":1604933619`, `"ts":{}`, 1),
			`{"event":"delivered","email":"member@example.com"}`,
			`{"event":"delivered","ts":1}`,
			`{"event":42}`,
			`{"event":"opened","email":["x"],"tags":"y"}`,
		} {
			notices := verify(brevo("[" + bad + "," + complaint + "]")).GetNotices().GetNotices()
			if len(notices) != 1 || notices[0].GetStatus() != complained {
				t.Errorf("beside %s the batch reports %v", bad, notices)
			}
		}
		// A tag that is not a string does not lose the event.
		for tag, test := range map[string]bool{
			`"sphericon-origin-test"`: true, `["sphericon-origin-test"]`: true, `"[\"other\", \"sphericon-origin-test\"]"`: true,
			`"sphericon-origin-tests"`: false, `"[\"sphericon-origin-tests\"]"`: false, `{"a":"sphericon-origin-test"}`: false, `null`: false,
		} {
			tagged := strings.Replace(complaint, `"tags":["sphericon-origin-test"]`, `"tag":`+tag, 1)
			if notices := verify(brevo(tagged)).GetNotices().GetNotices(); len(notices) != 1 || notices[0].GetEmail().GetTestSend() != test {
				t.Errorf("the tag %s: %v", tag, notices)
			}
		}
		if out := verify(brevo(`[{"event":"delivered"}]`)); out.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE {
			t.Errorf("a batch nothing can be read of: %v", out)
		}
	})
}
