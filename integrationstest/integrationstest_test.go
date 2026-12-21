package integrationstest_test

import (
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/integrationstest"
)

func TestRemoteCleanupWithoutRPC(t *testing.T) {
	integrationstest.Remote(t, integrations.NewRegistry())
}
