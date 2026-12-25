package smtp

import "testing"

func TestRelayHost(t *testing.T) {
	for name, tc := range map[string]struct {
		adapter     *Adapter
		credentials map[string]string
		want        string
	}{
		"smtp":                     {New(Connection{}, false), map[string]string{"host": "smtp.example.com", "port": "587"}, "smtp.example.com"},
		"mailgun us":               {NewMailgun(Connection{}, false), map[string]string{"region": "us", "port": "587"}, "smtp.mailgun.org"},
		"mailgun eu":               {NewMailgun(Connection{}, false), map[string]string{"region": "eu", "port": "465"}, "smtp.eu.mailgun.org"},
		"mailgun unknown region":   {NewMailgun(Connection{}, false), map[string]string{"region": "asia", "port": "587"}, ""},
		"mailgun takes no host":    {NewMailgun(Connection{}, true), map[string]string{"host": "smtp.example.com", "port": "587"}, ""},
		"postmark transactional":   {NewPostmark(Connection{}, false), map[string]string{"messageType": "transactional", "port": "587"}, "smtp.postmarkapp.com"},
		"postmark broadcast":       {NewPostmark(Connection{}, false), map[string]string{"messageType": "broadcast", "port": "2525"}, "smtp-broadcasts.postmarkapp.com"},
		"postmark has no TLS port": {NewPostmark(Connection{}, false), map[string]string{"messageType": "broadcast", "port": "465"}, ""},
		"postmark port too large":  {NewPostmark(Connection{}, false), map[string]string{"messageType": "broadcast", "port": "66123"}, ""},
		"sendgrid global":          {NewSendGrid(Connection{}, false), map[string]string{"region": "global", "port": "2525"}, "smtp.sendgrid.net"},
		"sendgrid eu":              {NewSendGrid(Connection{}, false), map[string]string{"region": "eu", "port": "465"}, "smtp.eu.sendgrid.net"},
		"sendgrid unknown region":  {NewSendGrid(Connection{}, false), map[string]string{"region": "us", "port": "587"}, ""},
		"resend":                   {NewResend(Connection{}, false), map[string]string{"port": "465"}, "smtp.resend.com"},
		"resend has no 2525":       {NewResend(Connection{}, false), map[string]string{"port": "2525"}, ""},
		"brevo":                    {NewBrevo(Connection{}, false), map[string]string{"port": "2525"}, "smtp-relay.brevo.com"},
		"brevo has no 25":          {NewBrevo(Connection{}, false), map[string]string{"port": "25"}, ""},
		"mailjet":                  {NewMailjet(Connection{}, false), map[string]string{"port": "465"}, "in-v3.mailjet.com"},
		"smtp2go":                  {NewSMTP2GO(Connection{}, false), map[string]string{"port": "25"}, "mail.smtp2go.com"},
		"socketlabs":               {NewSocketLabs(Connection{}, false), map[string]string{"gateway": "smtp", "port": "465"}, "smtp.socketlabs.com"},
		"socketlabs subaccount":    {NewSocketLabs(Connection{}, false), map[string]string{"gateway": "smtp-cx", "port": "587"}, "smtp-cx.socketlabs.com"},
		"unisender go":             {NewUnisenderGo(Connection{}, false), map[string]string{"server": "go2", "port": "587"}, "smtp.go2.unisender.ru"},
		"unisender go no server":   {NewUnisenderGo(Connection{}, false), map[string]string{"server": "smtp.example.com", "port": "587"}, ""},
		"socketlabs takes no host": {NewSocketLabs(Connection{}, false), map[string]string{"gateway": "smtp.example.com", "port": "587"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			relay, ok := tc.adapter.relay(tc.adapter.providerID, 1, tc.credentials)
			if ok != (tc.want != "") {
				t.Fatalf("accepted: %v", ok)
			}
			if ok && relay.host != tc.want {
				t.Fatalf("host %q, want %q", relay.host, tc.want)
			}
		})
	}
}

// A login the Provider gives every account is not taken from the account.
func TestRelayUsername(t *testing.T) {
	for adapter, want := range map[*Adapter]string{
		NewSendGrid(Connection{}, false): "apikey",
		NewResend(Connection{}, false):   "resend",
		NewBrevo(Connection{}, false):    "login@smtp-brevo.com",
	} {
		relay, ok := adapter.relay(adapter.providerID, 1, map[string]string{
			"region": "global", "port": "587", "username": "login@smtp-brevo.com", "password": "key",
		})
		if !ok || relay.username != want || relay.password != "key" {
			t.Errorf("%s signs in as %q", adapter.providerID, relay.username)
		}
	}
}
