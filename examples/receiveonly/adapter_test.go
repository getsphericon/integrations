package receiveonly_test

import (
	"bytes"
	"os"
	"testing"

	"github.com/getsphericon/integrations/callbackkit"
	"github.com/getsphericon/integrations/examples/receiveonly"
	"github.com/getsphericon/integrations/integrationstest"
)

func TestReceiveOnlyCallbacks(t *testing.T) {
	integrationstest.CallbackGoldens(t, receiveonly.New(), os.DirFS("testdata"), "*.json")
}

func TestSetupPageMatchesManifest(t *testing.T) {
	want, err := os.ReadFile("SETUP.md")
	if err != nil {
		t.Fatal(err)
	}
	var page bytes.Buffer
	if err := callbackkit.WriteDocs(&page, receiveonly.New().Manifest()); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(page.Bytes(), want) {
		t.Fatal("setup page is stale, run go generate ./examples/receiveonly")
	}
}
