package smtp

import (
	"bytes"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"

	gosmtp "github.com/emersion/go-smtp"
	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

// keeping is a relay that keeps what it was sent.
type keeping struct {
	replying
	got chan []byte
}

func (k keeping) NewSession(*gosmtp.Conn) (gosmtp.Session, error) { return k, nil }

func (k keeping) Data(body io.Reader) error {
	raw, err := io.ReadAll(body)
	k.got <- raw
	return err
}

const unisenderGoAdded = `X-UNISENDER-GO: {"skip_unsubscribe":1,"track_links":0,"track_read":0,"strict":true}` + "\r\n"

// The test server stands in for Unisender Go's relay by taking its place in the table of relays, on a port
// that counts as a mail port for the test.
func TestUnisenderGoMessagesAlwaysAskForNoFooterAndNoTracking(t *testing.T) {
	relays, ports := hosts[UnisenderGoID].relays, mailPorts
	real := relays["go1"]
	relays["go1"] = "127.0.0.1"
	t.Cleanup(func() { relays["go1"], mailPorts = real, ports })

	const bare = "Subject: example\r\n\r\nX-UNISENDER-GO: in the body\r\n"
	const own = "Subject: example\r\nx-unisender-go: {\"template_id\":\"1\"}\r\n\r\nHello\r\n"
	for name, tc := range map[string]struct{ provider, sent, want string }{
		"without the header":      {UnisenderGoID, bare, unisenderGoAdded + bare},
		"with the caller's":       {UnisenderGoID, own, own},
		"on a plain SMTP account": {ID, bare, bare},
	} {
		for _, mode := range []string{"embedded", "remote"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				got := make(chan []byte, 1)
				server := gosmtp.NewServer(keeping{got: got})
				go func() { _ = server.Serve(listener) }()
				t.Cleanup(func() { _ = server.Close() })

				port := listener.Addr().(*net.TCPAddr).Port
				mailPorts = append(slices.Clone(ports), uint16(port))

				registry := executor.NewRegistry()
				for _, provider := range []integrations.Provider{New(Connection{}, true), NewUnisenderGo(Connection{}, true)} {
					if err := registry.Register(provider); err != nil {
						t.Fatal(err)
					}
				}
				var sender integrations.EmailExecutor = registry
				if mode == "remote" {
					sender = integrationstest.Remote(t, registry)
				}
				out, err := sender.SendEmail(t.Context(), &v1.SendEmailRequest{
					Account: &v1.Account{
						ProviderId: tc.provider, SettingsVersion: 1,
						Access: integrations.ByCredentials(map[string]string{"server": "go1", "host": "127.0.0.1", "port": strconv.Itoa(port)}),
					},
					EnvelopeFrom: "news@example.com", EnvelopeTo: []string{"member@example.com"}, Mime: []byte(tc.sent),
				})
				if err != nil || out.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
					t.Fatalf("got %v %v", out, err)
				}
				if raw := <-got; !bytes.Equal(raw, []byte(tc.want)) {
					t.Errorf("the relay received %q", raw)
				}
			})
		}
	}
}

// The header a caller echoes asks for the same as the one SendEmail adds.
func TestTheEchoedUnisenderGoHeaderAsksForTheSame(t *testing.T) {
	echoed := unisenderGoOptions(map[string]string{unisenderGoMessageID: "{message_id}"})
	if !strings.HasPrefix(echoed, strings.TrimSuffix(unisenderGoOptions(nil), "}")+",") {
		t.Errorf("the echoed header is %s", echoed)
	}
}
