package smtp_test

import (
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/smtp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
)

// resolver keeps the names it is asked for and answers none.
type resolver struct {
	mu    sync.Mutex
	names map[string]bool
}

func (r *resolver) dial(context.Context, string, string) (net.Conn, error) {
	client, server := net.Pipe()
	go func() {
		defer func() { _ = server.Close() }()
		// A connection that is no packet one carries a message after its length in two bytes.
		message := make([]byte, 2+512)
		n, _ := io.ReadAtLeast(server, message, 2)
		var parser dnsmessage.Parser
		if _, err := parser.Start(message[2:max(n, 2)]); err != nil {
			return
		}
		if question, err := parser.Question(); err == nil {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.names[strings.TrimSuffix(question.Name.String(), ".")] = true
		}
	}()
	return client, nil
}

// asked are the names it was asked for since the last call.
func (r *resolver) asked() map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := r.names
	r.names = map[string]bool{}
	return names
}

// An account saved in each settings version the adapter reads reaches its relay: the adapter reads
// the settings and goes on to look up the relay they name, which this test answers with no network at all.
func TestSavedSettingsVersions(t *testing.T) {
	offline := &resolver{names: map[string]bool{}}
	usual := net.DefaultResolver
	t.Cleanup(func() { net.DefaultResolver = usual })
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: offline.dial}

	registry := executor.NewRegistry()
	for _, adapter := range []integrations.Provider{
		smtp.New(smtp.Connection{}, false), smtp.NewMailgun(smtp.Connection{}, false), smtp.NewPostmark(smtp.Connection{}, false),
		smtp.NewSendGrid(smtp.Connection{}, false), smtp.NewResend(smtp.Connection{}, false), smtp.NewBrevo(smtp.Connection{}, false),
		smtp.NewMailjet(smtp.Connection{}, false), smtp.NewSMTP2GO(smtp.Connection{}, false),
		smtp.NewSocketLabs(smtp.Connection{}, false),
		smtp.NewUnisenderGo(smtp.Connection{}, false),
	} {
		require.NoError(t, registry.Register(adapter))
	}
	for id, relay := range map[string]string{
		smtp.ID:            "smtp.example.com",
		smtp.MailgunID:     "smtp.eu.mailgun.org",
		smtp.PostmarkID:    "smtp-broadcasts.postmarkapp.com",
		smtp.SendGridID:    "smtp.eu.sendgrid.net",
		smtp.ResendID:      "smtp.resend.com",
		smtp.BrevoID:       "smtp-relay.brevo.com",
		smtp.MailjetID:     "in-v3.mailjet.com",
		smtp.SMTP2GOID:     "mail.smtp2go.com",
		smtp.SocketLabsID:  "smtp.socketlabs.com",
		smtp.UnisenderGoID: "smtp.go1.unisender.ru",
	} {
		t.Run(id, func(t *testing.T) {
			integrationstest.SettingsVersions(t, registry, id,
				func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
					offline.asked()
					report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
						Account: &v1.Account{ProviderId: id, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
					})
					require.NoError(t, err)
					assert.Equal(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, report.GetIssue().GetKind())
					assert.Contains(t, offline.asked(), relay)
				})
		})
	}
}
