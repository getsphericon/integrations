package smtp

import (
	"io"
	"net"
	"strconv"
	"testing"

	gosmtp "github.com/emersion/go-smtp"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// replying is a relay that accepts a message with a reply of its own.
type replying struct{ reply string }

func (r replying) NewSession(*gosmtp.Conn) (gosmtp.Session, error) { return r, nil }
func (replying) Reset()                                            {}
func (replying) Logout() error                                     { return nil }
func (replying) Mail(string, *gosmtp.MailOptions) error            { return nil }
func (replying) Rcpt(string, *gosmtp.RcptOptions) error            { return nil }

func (r replying) Data(body io.Reader) error {
	if _, err := io.Copy(io.Discard, body); err != nil {
		return err
	}
	return &gosmtp.SMTPError{Code: 250, EnhancedCode: gosmtp.EnhancedCode{2, 0, 0}, Message: r.reply}
}

// The test server stands in for Resend's relay by taking its place in the table of relays.
func TestResendAcceptanceNamesTheEmail(t *testing.T) {
	relays := hosts[ResendID].relays
	real := relays[""]
	relays[""] = "127.0.0.1"
	t.Cleanup(func() { relays[""] = real })

	const id = "56761188-7520-42d8-8898-ff6fc54ce618"
	for name, tc := range map[string]struct{ reply, want string }{
		"the id":   {id, id},
		"a phrase": {"Ok: queued as " + id, id},
		"no id":    {"Ok: queued", ""},
		"two ids":  {id + " " + id, ""},
	} {
		t.Run(name, func(t *testing.T) {
			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			server := gosmtp.NewServer(replying{tc.reply})
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(func() { _ = server.Close() })
			port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)

			// A plain SMTP account of the relay is answered as a Resend one is.
			out, err := New(Connection{}, true).Email.SendEmail(t.Context(), &v1.SendEmailRequest{
				Account:      &v1.Account{ProviderId: ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"host": "127.0.0.1", "port": port})},
				EnvelopeFrom: "news@example.com", EnvelopeTo: []string{"member@example.com"},
				Mime: []byte("Subject: example\r\n\r\nHello\r\n"),
			})
			if err != nil || out.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED || out.GetMessageId() != tc.want {
				t.Fatalf("got %v %v, want id %q", out, err, tc.want)
			}
		})
	}
}
