package integrationstest

import (
	"encoding/json"
	"io/fs"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// CallbackGoldens exercises a provider through both executors. Each matching
// fixture contains request and response objects in protobuf JSON format.
func CallbackGoldens(t *testing.T, provider integrations.Provider, fixtures fs.FS, pattern string) {
	t.Helper()
	paths, err := fs.Glob(fixtures, pattern)
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatalf("no callback fixtures matched %q", pattern)
	}
	registry := executor.NewRegistry()
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			var executor integrations.CallbackExecutor = registry
			if mode == "grpc" {
				executor = Remote(t, registry)
			}
			for _, path := range paths {
				t.Run(path, func(t *testing.T) {
					assertCallbackGolden(t, executor, fixtures, path)
				})
			}
		})
	}
}

func assertCallbackGolden(t *testing.T, executor integrations.CallbackExecutor, fixtures fs.FS, path string) {
	t.Helper()
	body, err := fs.ReadFile(fixtures, path)
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Request  json.RawMessage `json:"request"`
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(body, &fixture); err != nil {
		t.Fatal(err)
	}
	request := &v1.VerifyCallbackRequest{}
	want := &v1.VerifyCallbackResponse{}
	if err := protojson.Unmarshal(fixture.Request, request); err != nil {
		t.Fatal(err)
	}
	if err := protojson.Unmarshal(fixture.Response, want); err != nil {
		t.Fatal(err)
	}
	got, err := executor.VerifyCallback(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(got, want) {
		t.Fatalf("response = %v\n    want = %v", got, want)
	}
}
