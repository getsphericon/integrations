package integrationstest

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
)

// SettingsExample is what a caller stored for one account in one settings version: the account's
// settings and those of one sender. An adapter keeps one for each version it reads in
// testdata/settings/<provider_id>/v<version>.json, beside its tests.
type SettingsExample struct {
	Account map[string]string `json:"account,omitempty"`
	Sender  map[string]string `json:"sender,omitempty"`
}

// ReadSettingsExamples reads v<version>.json of dir for each version and fails on a missing one.
func ReadSettingsExamples(dir fs.FS, versions []uint32) (map[uint32]SettingsExample, error) {
	examples := make(map[uint32]SettingsExample, len(versions))
	for _, version := range versions {
		name := fmt.Sprintf("v%d.json", version)
		data, err := fs.ReadFile(dir, name)
		if err != nil {
			return nil, fmt.Errorf("no saved example of settings version %d: %w", version, err)
		}
		var example SettingsExample
		if err := json.Unmarshal(data, &example); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		examples[version] = example
	}
	return examples, nil
}

func examplesDir(providerID string) fs.FS {
	return os.DirFS(filepath.Join("testdata", "settings", providerID))
}

// LoadSettingsExample reads the saved example of one version.
func LoadSettingsExample(t testing.TB, providerID string, version uint32) SettingsExample {
	t.Helper()
	examples, err := ReadSettingsExamples(examplesDir(providerID), []uint32{version})
	if err != nil {
		t.Fatal(err)
	}
	return examples[version]
}

// SettingsVersions runs one operation that carries settings with the saved example of each version
// the manifest of providerID declares, embedded and over gRPC. It fails when a declared version has
// no example.
func SettingsVersions(
	t *testing.T, registry *executor.Registry, providerID string,
	run func(t *testing.T, executor integrations.Executor, version uint32, example SettingsExample),
) {
	t.Helper()
	manifests, err := registry.ListProviders(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var versions []uint32
	for _, manifest := range manifests {
		if manifest.GetProviderId() == providerID {
			versions = manifest.GetSettingsVersionsRead()
		}
	}
	if len(versions) == 0 {
		t.Fatalf("provider %q is not registered", providerID)
	}
	examples, err := ReadSettingsExamples(examplesDir(providerID), versions)
	if err != nil {
		t.Fatalf("provider %q: %v", providerID, err)
	}
	for name, executor := range map[string]integrations.Executor{"embedded": registry, "remote": Remote(t, registry)} {
		for _, version := range versions {
			t.Run(fmt.Sprintf("%s/v%d", name, version), func(t *testing.T) {
				run(t, executor, version, examples[version])
			})
		}
	}
}
