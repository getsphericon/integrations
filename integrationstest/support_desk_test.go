package integrationstest_test

import (
	"os"
	"testing"

	"github.com/getsphericon/integrations/integrationstest"
)

func TestSupportDeskSignedCallback(t *testing.T) {
	integrationstest.CallbackGoldens(t, integrationstest.SupportDesk{}, os.DirFS("testdata/support_desk"), "*.json")
}
