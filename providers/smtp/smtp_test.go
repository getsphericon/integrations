package smtp_test

import (
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"testing"

	gosmtp "github.com/emersion/go-smtp"
	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/smtp"
	gocmp "github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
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

// newRelay gives each connection the session that open makes for it.
func newRelay(open func(conn *gosmtp.Conn) gosmtp.Session) *gosmtp.Server {
	return gosmtp.NewServer(gosmtp.BackendFunc(func(conn *gosmtp.Conn) (gosmtp.Session, error) { return open(conn), nil }))
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	return listener
}

// serve runs the relay until the test ends.
func serve(t *testing.T, relay *gosmtp.Server, listener net.Listener) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- relay.Serve(listener) }()
	t.Cleanup(func() {
		_ = relay.Close()
		// A refused request can finish before Serve registers its listener.
		_ = listener.Close()
		if err := <-done; !errors.Is(err, gosmtp.ErrServerClosed) {
			assert.NoError(t, err, "the relay")
		}
	})
}

// accountAt is an account of the relay that listens there, with more credentials by name and value.
func accountAt(t *testing.T, listener net.Listener, more ...string) *v1.Account {
	t.Helper()
	host, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	credentials := map[string]string{"host": host, "port": port}
	for i := 0; i < len(more); i += 2 {
		credentials[more[i]] = more[i+1]
	}
	return &v1.Account{ProviderId: smtp.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}
}

const plainMessage = "From: sender@example.com\r\nTo: recipient@example.com\r\n\r\nMessage\r\n"

func send(t *testing.T, executor integrations.EmailExecutor, account *v1.Account, mime string) *v1.SendEmailResponse {
	t.Helper()
	response, err := executor.SendEmail(t.Context(), &v1.SendEmailRequest{
		Account: account, EnvelopeFrom: "sender@example.com", EnvelopeTo: []string{"recipient@example.com"}, Mime: []byte(mime),
	})
	require.NoError(t, err)
	return response
}

func accepted() *v1.SendResult { return &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED} }

func refused(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendResult {
	return &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
}

func unconfirmed() *v1.SendResult {
	return &v1.SendResult{
		Outcome:    v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED,
		Diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
	}
}

func assertResult(t *testing.T, want *v1.SendResult, response *v1.SendEmailResponse) {
	t.Helper()
	assert.Empty(t, gocmp.Diff(&v1.SendEmailResponse{Result: want}, response, protocmp.Transform()))
}

func TestSMTPPreservesBinaryMIMEAndRefusesOversize(t *testing.T) {
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			data := make(chan []byte, 2)
			relay := newRelay(func(*gosmtp.Conn) gosmtp.Session { return &smtpSession{data: data} })
			transcript, err := os.CreateTemp(t.TempDir(), "smtp")
			require.NoError(t, err)
			t.Cleanup(func() { _ = transcript.Close() })
			relay.Debug = transcript
			listener := listen(t)
			serve(t, relay, listener)

			executor, account := executorOf(t, mode, smtp.New(smtp.Connection{}, true)), accountAt(t, listener)
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: account})
			require.NoError(t, err)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			assert.Empty(t, data, "the check of a connection sends no mail")

			const raw = "From: sender@example.com\r\nTo: recipient@example.com\r\nContent-Transfer-Encoding: 8bit\r\n\r\n\xff\xfe\r\n.dot\r\n"
			assertResult(t, accepted(), send(t, executor, account, raw))
			commands, err := os.ReadFile(transcript.Name())
			require.NoError(t, err)
			assert.Contains(t, string(commands), "MAIL FROM:<sender@example.com>")
			assert.Contains(t, string(commands), "RCPT TO:<recipient@example.com>")
			require.Len(t, data, 1)
			assert.Equal(t, raw, string(<-data))

			oversize := strings.Repeat("x", integrations.MaxEmailMIMEBytes+1)
			assertResult(t, refused(v1.Diagnostic_DIAGNOSTIC_MESSAGE_TOO_LARGE, v1.FailureKind_FAILURE_KIND_VALIDATION),
				send(t, executor, account, oversize))
			assert.Empty(t, data, "an oversize message does not reach the relay")
		})
	}
}
