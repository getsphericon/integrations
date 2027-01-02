package smtp_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
	"strings"
	"testing"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/smtp"
	"github.com/stretchr/testify/require"
)

// The sample of Resend's email.bounced reference, with an example.com person.
const resendBounce = `{"type":"email.bounced","created_at":"2026-11-22T23:41:12.126Z","data":{"broadcast_id":"8b146471-e88e-4322-86af-016cd36fd216","created_at":"2026-11-22T23:41:11.894Z","email_id":"56761188-7520-42d8-8898-ff6fc54ce618","message_id":"<om-7@example.com>","from":"Acme <news@example.com>","to":["Member@example.com"],"subject":"Sending this example","bounce":{"message":"The recipient's email address is on the suppression list.","subType":"General","type":"Permanent"},"tags":{"category":"confirm_email"}}}`

// The samples of the email.failed and email.suppressed references, which carry no message_id.
const (
	resendEmail = "56761188-7520-42d8-8898-ff6fc54ce618"

	resendFailed = `{"type":"email.failed","created_at":"2026-11-22T23:41:12.126Z","data":{"broadcast_id":"8b146471-e88e-4322-86af-016cd36fd216","created_at":"2026-11-22T23:41:11.894Z","email_id":"56761188-7520-42d8-8898-ff6fc54ce618","from":"Acme <news@example.com>","to":["member@example.com"],"subject":"Sending this example","template_id":"43f68331-0622-4e15-8202-246a0388854b","failed":{"reason":"reached_daily_quota"},"tags":{"category":"confirm_email"}}}`

	resendSuppressed = `{"type":"email.suppressed","created_at":"2026-11-22T23:41:11.894Z","data":{"broadcast_id":"8b146471-e88e-4322-86af-016cd36fd216","created_at":"2026-11-22T23:41:11.894Z","email_id":"56761188-7520-42d8-8898-ff6fc54ce618","from":"Acme <news@example.com>","to":["member@example.com"],"subject":"Sending this example","template_id":"43f68331-0622-4e15-8202-246a0388854b","suppressed":{"message":"Resend has suppressed sending to this address because it is on the account-level suppression list. This does not count toward your bounce rate metric","type":"OnAccountSuppressionList"},"tags":{"category":"confirm_email"}}}`
)

// resendCallback is a callback signed with the secret of the credentials.
func resendCallback(t *testing.T, credentials map[string]string, body string, at time.Time) *v1.VerifyCallbackRequest {
	t.Helper()
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(credentials["signingSecret"], "whsec_"))
	require.NoError(t, err)
	timestamp := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte("msg_1." + timestamp + "." + body))
	return callback(smtp.ResendID, credentials, body,
		"svix-id", "msg_1", "svix-timestamp", timestamp,
		"svix-signature", "v1,c2lnbmVkIHdpdGggYW4gb2xkIGtleQ== v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
}

func TestResendCallbacks(t *testing.T) {
	const suppressed = "Resend has suppressed sending to this address because it is on the account-level suppression list. This does not count toward your bounce rate metric"
	secret := map[string]string{"signingSecret": "whsec_" + base64.StdEncoding.EncodeToString([]byte("an example signing key, 32 bytes"))}
	signed := func(body string, at time.Time) *v1.VerifyCallbackRequest { return resendCallback(t, secret, body, at) }
	edited := func(changes ...jsontest.Change) string { return jsontest.Edit(t, resendBounce, changes...) }
	// The caller gets the id of Resend, which takes the place of its Message-ID.
	notice := func(status v1.DeliveryStatus, hard bool, reason string) reported {
		return reported{id: "msg_1", status: status, hard: hard, messageID: resendEmail, reason: reason, domain: "example.com"}
	}
	const listed = "The recipient's email address is on the suppression list."
	second := notice(bounced, true, listed)
	second.id, second.to = "msg_1:1", "other@example.com"

	forged := signed(resendBounce, time.Now())
	forged.Body = []byte(strings.Replace(resendBounce, "Member", "other", 1))
	eachExecutor(t, smtp.NewResend(smtp.Connection{}, false), func(t *testing.T, verify verifier) {
		for name, tc := range map[string]struct {
			body string
			want []reported
		}{
			"a bounce":              {resendBounce, []reported{notice(bounced, true, listed)}},
			"a failure":             {resendFailed, []reported{notice(dropped, false, "reached_daily_quota")}},
			"a suppression":         {resendSuppressed, []reported{notice(dropped, false, suppressed)}},
			"a transient bounce":    {edited(jsontest.Replace("/data/bounce/type", "Transient")), []reported{notice(bounced, false, listed)}},
			"an undetermined one":   {edited(jsontest.Replace("/data/bounce/type", "Undetermined")), []reported{notice(bounced, false, listed)}},
			"a suppressed bounce":   {edited(jsontest.Replace("/data/bounce/subType", "Suppressed")), []reported{notice(dropped, false, listed)}},
			"a delivery":            {edited(jsontest.Replace("/type", "email.delivered")), []reported{notice(delivered, false, "")}},
			"a delay":               {edited(jsontest.Replace("/type", "email.delivery_delayed")), []reported{notice(delayed, false, "")}},
			"a complaint":           {edited(jsontest.Replace("/type", "email.complained")), []reported{notice(complained, false, "")}},
			"nothing to report":     {edited(jsontest.Replace("/type", "email.opened")), nil},
			"a bounce for two":      {edited(jsontest.Add("/data/to/-", "other@example.com")), []reported{notice(bounced, true, listed), second}},
			"a bounce with a reply": {edited(jsontest.Add("/data/bounce/diagnosticCode", list{"550 no such user"})), []reported{notice(bounced, true, "550 no such user")}},
		} {
			t.Run(name, func(t *testing.T) {
				assertNotices(t, verify(t, signed(tc.body, time.Now())), tc.want...)
			})
		}
		assertOutcomes(t, verify, map[string]outcome{
			"forged":          {forged, unauthentic},
			"too old":         {signed(resendBounce, time.Now().Add(-10*time.Minute)), unauthentic},
			"from the future": {signed(resendBounce, time.Now().Add(10*time.Minute)), unauthentic},
			"not JSON":        {signed(`{`, time.Now()), malformed},
		})
	})
}
