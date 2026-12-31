package smtp_test

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"testing"

	gosmtp "github.com/emersion/go-smtp"
	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/smtp"
)

type smtpSession struct {
	data chan []byte
}

func (*smtpSession) Reset()                                 {}
func (*smtpSession) Logout() error                          { return nil }
func (*smtpSession) Mail(string, *gosmtp.MailOptions) error { return nil }
func (*smtpSession) Rcpt(string, *gosmtp.RcptOptions) error { return nil }
func (s *smtpSession) Data(r io.Reader) error {
	data, err := io.ReadAll(r)
	if err == nil {
		s.data <- data
	}
	return err
}

func TestSMTPPreservesBinaryMIMEAndRefusesOversize(t *testing.T) {
	for _, mode := range []string{"embedded", "remote"} {
		t.Run(mode, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			data := make(chan []byte, 2)
			relay := gosmtp.NewServer(gosmtp.BackendFunc(func(*gosmtp.Conn) (gosmtp.Session, error) {
				return &smtpSession{data: data}, nil
			}))
			transcript, err := os.CreateTemp(t.TempDir(), "smtp")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = transcript.Close() })
			relay.Debug = transcript
			done := make(chan error, 1)
			go func() { done <- relay.Serve(listener) }()
			t.Cleanup(func() {
				_ = relay.Close()
				// A refused request can finish before Serve registers its listener.
				_ = listener.Close()
				if err := <-done; err != nil && !errors.Is(err, gosmtp.ErrServerClosed) {
					t.Errorf("relay: %v", err)
				}
			})
			registry := executor.NewRegistry()
			if err := registry.Register(smtp.New(smtp.Connection{}, true)); err != nil {
				t.Fatal(err)
			}
			var executor integrations.Executor = registry
			if mode == "remote" {
				executor = integrationstest.Remote(t, registry)
			}
			host, port, err := net.SplitHostPort(listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			credentials := map[string]string{"host": host, "port": port}
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: smtp.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("unauthenticated relay check failed: %v, %v", report, err)
			}
			if len(data) != 0 {
				t.Fatal("the Connection check sent mail")
			}
			raw := []byte("From: sender@example.com\r\nTo: recipient@example.com\r\nContent-Transfer-Encoding: 8bit\r\n\r\n\xff\xfe\r\n.dot\r\n")
			request := &v1.SendEmailRequest{
				Account:      &v1.Account{ProviderId: smtp.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)},
				EnvelopeFrom: "sender@example.com", EnvelopeTo: []string{"recipient@example.com"},
				Mime: raw,
			}
			response, err := executor.SendEmail(t.Context(), request)
			if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
				t.Fatalf("send failed: %v, %v", response, err)
			}
			commands, err := os.ReadFile(transcript.Name())
			if err != nil {
				t.Fatal(err)
			}
			for _, command := range []string{"MAIL FROM:<sender@example.com>", "RCPT TO:<recipient@example.com>"} {
				if !bytes.Contains(commands, []byte(command)) {
					t.Errorf("expected SMTP command %q", command)
				}
			}
			select {
			case got := <-data:
				if !bytes.Equal(got, raw) {
					t.Fatalf("SMTP DATA changed: %q", got)
				}
			default:
				t.Fatal("no message received")
			}
			request.Mime = []byte(strings.Repeat("x", integrations.MaxEmailMIMEBytes+1))
			response, err = executor.SendEmail(t.Context(), request)
			if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED || response.GetResult().GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_MESSAGE_TOO_LARGE {
				t.Fatalf("oversize message was not refused: %v, %v", response, err)
			}
			if len(data) != 0 {
				t.Fatal("oversize MIME reached the relay")
			}
		})
	}
}
