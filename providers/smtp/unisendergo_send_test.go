package smtp

import (
	"io"
	"testing"

	gosmtp "github.com/emersion/go-smtp"
	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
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

func TestUnisenderGoMessagesAlwaysAskForNoFooterAndNoTracking(t *testing.T) {
	standIn(t, UnisenderGoID, "go1")
	const bare = "Subject: example\r\n\r\nX-UNISENDER-GO: in the body\r\n"
	const own = "Subject: example\r\nx-unisender-go: {\"template_id\":\"1\"}\r\n\r\nHello\r\n"
	unisender, plain := NewUnisenderGo(Connection{}, true), New(Connection{}, true)
	for name, tc := range map[string]struct {
		provider   integrations.Provider
		sent, want string
	}{
		"without the header":      {unisender, bare, unisenderGoAdded + bare},
		"with the caller's":       {unisender, own, own},
		"on a plain SMTP account": {plain, bare, bare},
	} {
		for _, mode := range []string{"embedded", "grpc"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				got := make(chan []byte, 1)
				out := sendTo(t, mode, keeping{got: got}, tc.provider, map[string]string{"server": "go1", "host": "127.0.0.1"}, tc.sent)
				assert.Empty(t, cmp.Diff(acceptedAs(""), out, protocmp.Transform()))
				require.Len(t, got, 1)
				assert.Equal(t, tc.want, string(<-got))
			})
		}
	}
}

// The header a caller echoes asks for the same as the one SendEmail adds.
func TestTheEchoedUnisenderGoHeaderAsksForTheSame(t *testing.T) {
	echoed := unisenderGoOptions(map[string]string{unisenderGoMessageID: "{message_id}"})
	jsontest.Same(t, []byte(jsontest.Edit(t, echoed, jsontest.Remove("/global_metadata"))), unisenderGoOptions(nil))
}
