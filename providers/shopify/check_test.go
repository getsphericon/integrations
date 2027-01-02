package shopify_test

import (
	"testing"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// installation is the answer about an app that may read customers and not orders.
var installation = data(object{"currentAppInstallation": object{"accessScopes": list{object{"handle": "read_customers"}}}})

func TestShopifyChecksTheAuthorizedAccount(t *testing.T) {
	each(t, func(t *testing.T, mode string) {
		calls := 0
		executor := executorFor(t, mode, adminAPI(t, func(string, object) any {
			calls++
			return installation
		}))
		report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: shop})
		require.NoError(t, err)
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
		assert.Equal(t, 1, calls)
	})
}
