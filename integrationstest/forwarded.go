package integrationstest

import (
	"embed"
	"path"
)

//go:embed testdata/forwarded
var forwardedFixtures embed.FS

// ForwardedFixture reads a recorded webhook delivery for an Event source adapter.
func ForwardedFixture(provider, name string) ([]byte, error) {
	return forwardedFixtures.ReadFile(path.Join("testdata/forwarded", provider, name+".json"))
}
