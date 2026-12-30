package smtp_test

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/smtp"
)

// An account saved in each settings version the adapter reads reaches its relay: the adapter reads
// the settings and goes on to look the relay up, which this test answers with no network at all.
func TestSavedSettingsVersions(t *testing.T) {
	resolver := net.DefaultResolver
	t.Cleanup(func() { net.DefaultResolver = resolver })
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("offline")
	}}

	registry := executor.NewRegistry()
	for _, adapter := range []integrations.Provider{
		smtp.New(smtp.Connection{}, false), smtp.NewMailgun(smtp.Connection{}, false), smtp.NewPostmark(smtp.Connection{}, false),
		smtp.NewSendGrid(smtp.Connection{}, false), smtp.NewResend(smtp.Connection{}, false), smtp.NewBrevo(smtp.Connection{}, false),
		smtp.NewMailjet(smtp.Connection{}, false), smtp.NewSMTP2GO(smtp.Connection{}, false),
		smtp.NewSocketLabs(smtp.Connection{}, false),
		smtp.NewUnisenderGo(smtp.Connection{}, false),
	} {
		if err := registry.Register(adapter); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{smtp.ID, smtp.MailgunID, smtp.PostmarkID, smtp.SendGridID, smtp.ResendID, smtp.BrevoID, smtp.MailjetID, smtp.SMTP2GOID, smtp.SocketLabsID, smtp.UnisenderGoID} {
		t.Run(id, func(t *testing.T) {
			integrationstest.SettingsVersions(t, registry, id,
				func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
					report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
						Account: &v1.Account{ProviderId: id, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
					})
					if err != nil || report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
						t.Fatalf("check returned %v, %v", report, err)
					}
				})
		})
	}
}
