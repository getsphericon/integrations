package smtp_test

import (
	"errors"
	"io"
	"net"
	"testing"

	gosmtp "github.com/emersion/go-smtp"
	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/smtp"
	"google.golang.org/protobuf/proto"
)

// answeringSession writes answer, whole or cut off, after the end of a message and closes the connection.
type answeringSession struct {
	smtpSession
	conn   *gosmtp.Conn
	answer string
}

func (s *answeringSession) Data(r io.Reader) error {
	if _, err := io.Copy(io.Discard, r); err != nil {
		return err
	}
	_, err := io.WriteString(s.conn.Conn(), s.answer)
	return errors.Join(err, s.conn.Conn().Close())
}

func TestTheAnswerToTheEndOfAMessageSaysWhetherItWasTaken(t *testing.T) {
	accepted := &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}
	unconfirmed := &v1.SendResult{
		Outcome:    v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED,
		Diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
	}
	refused := func(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendResult {
		return &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
	}
	for name, tc := range map[string]struct {
		answer string
		want   *v1.SendResult
	}{
		"250":                  {"250 2.0.0 OK\r\n", accepted},
		"another 2xx":          {"251 User not local; will forward\r\n", accepted},
		"2xx on several lines": {"252-Queued\r\n252 Delivery will be attempted\r\n", accepted},
		"3xx":                  {"354 Go ahead\r\n", unconfirmed},
		"no class of SMTP":     {"650 OK\r\n", unconfirmed},
		"4xx": {
			"451 4.3.0 Local error in processing\r\n",
			refused(v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE, v1.FailureKind_FAILURE_KIND_UNSPECIFIED),
		},
		"5xx": {
			"554 5.7.1 Message rejected\r\n",
			refused(v1.Diagnostic_DIAGNOSTIC_RECIPIENT_REJECTED, v1.FailureKind_FAILURE_KIND_VALIDATION),
		},
		"250 cut off in its only line":  {"250 2.0.0 O", unconfirmed},
		"5xx cut off in its only line":  {"554 5.7.1 Mess", unconfirmed},
		"5xx cut off between its lines": {"554-5.7.1 Message rejected\r\n", unconfirmed},
		"no answer":                     {"", unconfirmed},
	} {
		t.Run(name, func(t *testing.T) {
			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			relay := gosmtp.NewServer(gosmtp.BackendFunc(func(conn *gosmtp.Conn) (gosmtp.Session, error) {
				return &answeringSession{conn: conn, answer: tc.answer}, nil
			}))
			go func() { _ = relay.Serve(listener) }()
			t.Cleanup(func() { _ = relay.Close() })
			host, port, err := net.SplitHostPort(listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			registry := executor.NewRegistry()
			if err := registry.Register(smtp.New(smtp.Connection{}, true)); err != nil {
				t.Fatal(err)
			}
			for mode, sender := range map[string]integrations.EmailExecutor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
				got, err := sender.SendEmail(t.Context(), &v1.SendEmailRequest{
					Account: &v1.Account{
						ProviderId: smtp.ID, SettingsVersion: 1,
						Access: integrations.ByCredentials(map[string]string{"host": host, "port": port}),
					},
					EnvelopeFrom: "sender@example.com", EnvelopeTo: []string{"recipient@example.com"},
					Mime: []byte("Subject: Example\r\n\r\nMessage\r\n"),
				})
				if err != nil || !proto.Equal(got.GetResult(), tc.want) {
					t.Errorf("%s: the send returned %v, %v, want %v", mode, got, err, tc.want)
				}
			}
		})
	}
}
