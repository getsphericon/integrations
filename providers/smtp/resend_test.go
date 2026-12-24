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
	"github.com/getsphericon/integrations/providers/smtp"
)

// The sample of Resend's email.bounced reference, with an example.com person.
const resendBounce = `{"type":"email.bounced","created_at":"2026-11-22T23:41:12.126Z","data":{"broadcast_id":"8b146471-e88e-4322-86af-016cd36fd216","created_at":"2026-11-22T23:41:11.894Z","email_id":"56761188-7520-42d8-8898-ff6fc54ce618","message_id":"<om-7@example.com>","from":"Acme <news@example.com>","to":["Member@example.com"],"subject":"Sending this example","bounce":{"message":"The recipient's email address is on the suppression list.","subType":"General","type":"Permanent"},"tags":{"category":"confirm_email"}}}`

// The samples of the email.failed and email.suppressed references, which carry no message_id.
const (
	resendEmail = "56761188-7520-42d8-8898-ff6fc54ce618"

	resendFailed = `{"type":"email.failed","created_at":"2026-11-22T23:41:12.126Z","data":{"broadcast_id":"8b146471-e88e-4322-86af-016cd36fd216","created_at":"2026-11-22T23:41:11.894Z","email_id":"56761188-7520-42d8-8898-ff6fc54ce618","from":"Acme <news@example.com>","to":["member@example.com"],"subject":"Sending this example","template_id":"43f68331-0622-4e15-8202-246a0388854b","failed":{"reason":"reached_daily_quota"},"tags":{"category":"confirm_email"}}}`

	resendSuppressed = `{"type":"email.suppressed","created_at":"2026-11-22T23:41:11.894Z","data":{"broadcast_id":"8b146471-e88e-4322-86af-016cd36fd216","created_at":"2026-11-22T23:41:11.894Z","email_id":"56761188-7520-42d8-8898-ff6fc54ce618","from":"Acme <news@example.com>","to":["member@example.com"],"subject":"Sending this example","template_id":"43f68331-0622-4e15-8202-246a0388854b","suppressed":{"message":"Resend has suppressed sending to this address because it is on the account-level suppression list. This does not count toward your bounce rate metric","type":"OnAccountSuppressionList"},"tags":{"category":"confirm_email"}}}`
)

const resendSecretKey = "an example signing key, 32 bytes"

func signedResend(body string, at time.Time) *v1.VerifyCallbackRequest {
	timestamp := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(resendSecretKey))
	_, _ = mac.Write([]byte("msg_1." + timestamp + "." + body))
	secret := "whsec_" + base64.StdEncoding.EncodeToString([]byte(resendSecretKey))
	return callback(smtp.ResendID, map[string]string{"signingSecret": secret}, body,
		"svix-id", "msg_1", "svix-timestamp", timestamp,
		"svix-signature", "v1,c2lnbmVkIHdpdGggYW4gb2xkIGtleQ== v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
}

func TestResendCallbacks(t *testing.T) {
	eachExecutor(t, smtp.NewResend(smtp.Connection{}, false), func(t *testing.T, verify func(*v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse) {
		assertNotices(t, verify(signedResend(resendBounce, time.Now())), reported{id: "msg_1", status: bounced, hard: true, messageID: resendEmail})
		for _, sample := range []string{resendFailed, resendSuppressed} {
			assertNotices(t, verify(signedResend(sample, time.Now())), reported{id: "msg_1", status: dropped, messageID: resendEmail})
		}
		for _, test := range []struct {
			old, new string
			want     reported
		}{
			{`"Permanent"`, `"Transient"`, reported{id: "msg_1", status: bounced, hard: false, messageID: resendEmail}},
			{`"Permanent"`, `"Undetermined"`, reported{id: "msg_1", status: bounced, hard: false, messageID: resendEmail}},
			{`"General"`, `"Suppressed"`, reported{id: "msg_1", status: dropped, hard: false, messageID: resendEmail}},
			{"email.bounced", "email.delivered", reported{id: "msg_1", status: delivered, hard: false, messageID: resendEmail}},
			{"email.bounced", "email.delivery_delayed", reported{id: "msg_1", status: delayed, hard: false, messageID: resendEmail}},
			{"email.bounced", "email.complained", reported{id: "msg_1", status: complained, hard: false, messageID: resendEmail}},
		} {
			assertNotices(t, verify(signedResend(strings.Replace(resendBounce, test.old, test.new, 1), time.Now())), test.want)
		}
		assertNotices(t, verify(signedResend(strings.Replace(resendBounce, "email.bounced", "email.opened", 1), time.Now())))

		forged := signedResend(resendBounce, time.Now())
		forged.Body = []byte(strings.Replace(resendBounce, "Member", "other", 1))
		assertOutcomes(t, verify, map[*v1.VerifyCallbackRequest]v1.CallbackOutcome{
			forged: unauthentic,
			signedResend(resendBounce, time.Now().Add(-10*time.Minute)): unauthentic,
			signedResend(resendBounce, time.Now().Add(10*time.Minute)):  unauthentic,
			signedResend(`{`, time.Now()):                               malformed,
		})
	})
}
