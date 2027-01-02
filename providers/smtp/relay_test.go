package smtp

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRelayHost(t *testing.T) {
	for name, tc := range map[string]struct {
		providerID  string
		credentials map[string]string
		want        string
		// private hosts are allowed, so that only the relay's own address can refuse the one given.
		private bool
	}{
		"smtp":                     {ID, map[string]string{"host": "smtp.example.com", "port": "587"}, "smtp.example.com", false},
		"mailgun us":               {MailgunID, map[string]string{"region": "us", "port": "587"}, "smtp.mailgun.org", false},
		"mailgun eu":               {MailgunID, map[string]string{"region": "eu", "port": "465"}, "smtp.eu.mailgun.org", false},
		"mailgun unknown region":   {MailgunID, map[string]string{"region": "asia", "port": "587"}, "", false},
		"mailgun takes no host":    {MailgunID, map[string]string{"host": "smtp.example.com", "port": "587"}, "", true},
		"postmark transactional":   {PostmarkID, map[string]string{"messageType": "transactional", "port": "587"}, "smtp.postmarkapp.com", false},
		"postmark broadcast":       {PostmarkID, map[string]string{"messageType": "broadcast", "port": "2525"}, "smtp-broadcasts.postmarkapp.com", false},
		"postmark has no TLS port": {PostmarkID, map[string]string{"messageType": "broadcast", "port": "465"}, "", false},
		"postmark port too large":  {PostmarkID, map[string]string{"messageType": "broadcast", "port": "66123"}, "", false},
		"sendgrid global":          {SendGridID, map[string]string{"region": "global", "port": "2525"}, "smtp.sendgrid.net", false},
		"sendgrid eu":              {SendGridID, map[string]string{"region": "eu", "port": "465"}, "smtp.eu.sendgrid.net", false},
		"sendgrid unknown region":  {SendGridID, map[string]string{"region": "us", "port": "587"}, "", false},
		"resend":                   {ResendID, map[string]string{"port": "465"}, "smtp.resend.com", false},
		"resend has no 2525":       {ResendID, map[string]string{"port": "2525"}, "", false},
		"brevo":                    {BrevoID, map[string]string{"port": "2525"}, "smtp-relay.brevo.com", false},
		"brevo has no 25":          {BrevoID, map[string]string{"port": "25"}, "", false},
		"mailjet":                  {MailjetID, map[string]string{"port": "465"}, "in-v3.mailjet.com", false},
		"smtp2go":                  {SMTP2GOID, map[string]string{"port": "25"}, "mail.smtp2go.com", false},
		"socketlabs":               {SocketLabsID, map[string]string{"gateway": "smtp", "port": "465"}, "smtp.socketlabs.com", false},
		"socketlabs subaccount":    {SocketLabsID, map[string]string{"gateway": "smtp-cx", "port": "587"}, "smtp-cx.socketlabs.com", false},
		"unisender go":             {UnisenderGoID, map[string]string{"server": "go2", "port": "587"}, "smtp.go2.unisender.ru", false},
		"unisender go no server":   {UnisenderGoID, map[string]string{"server": "smtp.example.com", "port": "587"}, "", false},
		"socketlabs takes no host": {SocketLabsID, map[string]string{"gateway": "smtp.example.com", "port": "587"}, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			relay, ok := (&Adapter{providerID: tc.providerID, allowPrivate: tc.private}).relay(tc.providerID, 1, tc.credentials)
			assert.Equal(t, tc.want != "", ok)
			if ok {
				assert.Equal(t, tc.want, relay.host)
			}
		})
	}
}

// A login the Provider gives every account is not taken from the account.
func TestRelayUsername(t *testing.T) {
	for providerID, want := range map[string]string{
		SendGridID: "apikey",
		ResendID:   "resend",
		BrevoID:    "login@smtp-brevo.com",
	} {
		t.Run(providerID, func(t *testing.T) {
			relay, ok := (&Adapter{providerID: providerID}).relay(providerID, 1, map[string]string{
				"region": "global", "port": "587", "username": "login@smtp-brevo.com", "password": "key",
			})
			assert.True(t, ok)
			assert.Equal(t, want, relay.username)
			assert.Equal(t, "key", relay.password)
		})
	}
}
