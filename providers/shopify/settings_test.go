package shopify_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/shopify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	client := &http.Client{Transport: oauthTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(jsontest.Of(installation))),
		}, nil
	})}
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(shopify.New(client)))
	integrationstest.SettingsVersions(t, registry, shopify.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{
					ProviderId: shopify.ID, SettingsVersion: version, Id: example.Account["shop"],
					Access: &v1.Account_Oauth{Oauth: &v1.OAuthAccess{AccessToken: "example-access"}},
				},
			})
			require.NoError(t, err)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
		})
}
