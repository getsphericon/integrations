package smtp_test

import (
	"errors"
	"io"
	"testing"

	gosmtp "github.com/emersion/go-smtp"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/smtp"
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
	for name, tc := range map[string]struct {
		answer string
		want   *v1.SendResult
	}{
		"250":                  {"250 2.0.0 OK\r\n", accepted()},
		"another 2xx":          {"251 User not local; will forward\r\n", accepted()},
		"2xx on several lines": {"252-Queued\r\n252 Delivery will be attempted\r\n", accepted()},
		"3xx":                  {"354 Go ahead\r\n", unconfirmed()},
		"no class of SMTP":     {"650 OK\r\n", unconfirmed()},
		"4xx": {
			"451 4.3.0 Local error in processing\r\n",
			refused(v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE, v1.FailureKind_FAILURE_KIND_UNSPECIFIED),
		},
		"5xx": {
			"554 5.7.1 Message rejected\r\n",
			refused(v1.Diagnostic_DIAGNOSTIC_RECIPIENT_REJECTED, v1.FailureKind_FAILURE_KIND_VALIDATION),
		},
		"250 cut off in its only line":  {"250 2.0.0 O", unconfirmed()},
		"5xx cut off in its only line":  {"554 5.7.1 Mess", unconfirmed()},
		"5xx cut off between its lines": {"554-5.7.1 Message rejected\r\n", unconfirmed()},
		"no answer":                     {"", unconfirmed()},
	} {
		t.Run(name, func(t *testing.T) {
			for _, mode := range []string{"embedded", "grpc"} {
				t.Run(mode, func(t *testing.T) {
					listener := listen(t)
					serve(t, newRelay(func(conn *gosmtp.Conn) gosmtp.Session {
						return &answeringSession{conn: conn, answer: tc.answer}
					}), listener)
					executor := executorOf(t, mode, smtp.New(smtp.Connection{}, true))
					assertResult(t, tc.want, send(t, executor, accountAt(t, listener), plainMessage))
				})
			}
		})
	}
}
