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
)

// refusingSession answers one command with reply and accepts the others.
type refusingSession struct {
	smtpSession
	command string
	reply   *gosmtp.SMTPError
}

func (s *refusingSession) answer(command string) error {
	if s.command == command {
		return s.reply
	}
	return nil
}

func (s *refusingSession) Mail(string, *gosmtp.MailOptions) error { return s.answer("MAIL") }
func (s *refusingSession) Rcpt(string, *gosmtp.RcptOptions) error { return s.answer("RCPT") }
func (s *refusingSession) Data(r io.Reader) error {
	if _, err := io.Copy(io.Discard, r); err != nil {
		return err
	}
	return s.answer("DATA")
}

func TestSpentQuotaIsToldFromAPermanentRefusal(t *testing.T) {
	const (
		quota      = v1.FailureKind_FAILURE_KIND_QUOTA
		validation = v1.FailureKind_FAILURE_KIND_VALIDATION
	)
	for name, tc := range map[string]struct {
		code int
		// text carries the enhanced code on every line, as the providers send it.
		text string
		kind v1.FailureKind
	}{
		"Gmail user limit":  {550, "5.4.5 Daily user sending limit exceeded.", quota},
		"Gmail relay limit": {550, "5.4.5 Daily SMTP relay limit exceeded for user.", quota},
		"Gmail user limit on several lines": {
			550, "5.4.5 Daily user sending\n5.4.5 limit exceeded. For more information, go to\n5.4.5 https://support.google.com/a/answer/166852", quota,
		},
		"Gmail relay limit on several lines": {
			550, "5.4.5 Daily SMTP relay limit\n5.4.5 exceeded for user.", quota,
		},
		"Microsoft 365 mailbox limit": {
			554, "5.2.0 STOREDRV.Submission.Exception:SubmissionQuotaExceededException", quota,
		},
		"Microsoft 365 mailbox limit on several lines": {
			554, "5.2.0 Failed to process message.\n5.2.0 STOREDRV.Submission.Exception:SubmissionQuotaExceededException", quota,
		},
		"Microsoft 365 tenant limit": {
			550, "5.7.233 Your message can't be sent because your tenant exceeded its daily limit for sending email to external recipients (tenant external recipient rate limit).", quota,
		},
		"Microsoft 365 tenant limit on several lines": {
			550, "5.7.233 Your message can't be sent because your tenant exceeded its daily\n5.7.233 limit for sending email to external recipients (tenant external recipient rate limit).", quota,
		},
		"another Microsoft 365 submission exception": {
			554, "5.2.0 STOREDRV.Submission.Exception:SendAsDeniedException.MapiExceptionSendAsDenied", validation,
		},
		"congestion that names no limit": {550, "5.4.5 Mail system congestion.", validation},
		"unknown recipient":              {550, "5.1.1 The email account that you tried to reach does not exist.", validation},
		"quota words under another code": {550, "5.7.1 Daily user sending limit exceeded.", validation},
		"daily quota on a 4xx reply":     {454, "4.7.0 Daily message quota exceeded.", quota},
		"sending rate on a 4xx reply":    {454, "4.7.0 Maximum sending rate exceeded.", v1.FailureKind_FAILURE_KIND_THROTTLED},
		"another 4xx reply":              {451, "4.3.0 Try again later.", v1.FailureKind_FAILURE_KIND_UNSPECIFIED},
	} {
		for command, permanent := range map[string]v1.Diagnostic{
			"MAIL": v1.Diagnostic_DIAGNOSTIC_SENDER_CONFIGURATION,
			"RCPT": v1.Diagnostic_DIAGNOSTIC_RECIPIENT_REJECTED,
			"DATA": v1.Diagnostic_DIAGNOSTIC_RECIPIENT_REJECTED,
		} {
			diagnostic := map[v1.FailureKind]v1.Diagnostic{
				quota:                                   v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED,
				validation:                              permanent,
				v1.FailureKind_FAILURE_KIND_THROTTLED:   v1.Diagnostic_DIAGNOSTIC_THROTTLED,
				v1.FailureKind_FAILURE_KIND_UNSPECIFIED: v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE,
			}[tc.kind]
			t.Run(name+"/"+command, func(t *testing.T) {
				listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				relay := gosmtp.NewServer(gosmtp.BackendFunc(func(*gosmtp.Conn) (gosmtp.Session, error) {
					return &refusingSession{command: command, reply: &gosmtp.SMTPError{
						Code: tc.code, EnhancedCode: gosmtp.NoEnhancedCode, Message: tc.text,
					}}, nil
				}))
				done := make(chan error, 1)
				go func() { done <- relay.Serve(listener) }()
				t.Cleanup(func() {
					_ = relay.Close()
					_ = listener.Close()
					if err := <-done; err != nil && !errors.Is(err, gosmtp.ErrServerClosed) {
						t.Errorf("relay: %v", err)
					}
				})
				host, port, err := net.SplitHostPort(listener.Addr().String())
				if err != nil {
					t.Fatal(err)
				}
				registry := executor.NewRegistry()
				if err := registry.Register(smtp.New(smtp.Connection{}, true)); err != nil {
					t.Fatal(err)
				}
				for mode, sender := range map[string]integrations.EmailExecutor{
					"embedded": registry,
					"remote":   integrationstest.Remote(t, registry),
				} {
					report, err := sender.SendEmail(t.Context(), &v1.SendEmailRequest{
						Account:      &v1.Account{ProviderId: smtp.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"host": host, "port": port})},
						EnvelopeFrom: "sender@example.com", EnvelopeTo: []string{"recipient@example.com"},
						Mime: []byte("From: sender@example.com\r\nTo: recipient@example.com\r\n\r\nMessage\r\n"),
					})
					if err != nil || report.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED ||
						report.GetResult().GetFailureKind() != tc.kind || report.GetResult().GetDiagnostic() != diagnostic {
						t.Errorf("%s: send returned %v, %v, want a refusal with %v and %v", mode, report, err, tc.kind, diagnostic)
					}
				}
			})
		}
	}
}
