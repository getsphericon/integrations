package integrations

import (
	"context"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// MaxEventSourceOperations bounds the number of items in a single delivery.
const MaxEventSourceOperations = 100

// maxEventSourceBytes is what gRPC receives in one message by default. The caller bounds the body itself.
const maxEventSourceBytes = 4 << 20

// EventSourceNormalizer normalizes an authenticated body without access to
// the caller's Key, Workspace, source state or trust declaration.
type EventSourceNormalizer interface {
	NormalizeEventSource(context.Context, *v1.NormalizeEventSourceRequest) (*v1.NormalizeEventSourceResponse, error)
}

var normalizeEventSource = operation[EventSourceNormalizer, *v1.NormalizeEventSourceRequest, *v1.NormalizeEventSourceResponse]{
	name: "NormalizeEventSource", timeout: sendTimeout, limit: maxEventSourceBytes,
	of:     func(p Provider) EventSourceNormalizer { return p.EventSource },
	method: EventSourceNormalizer.NormalizeEventSource, rpc: v1.ExecutorV6ServiceClient.NormalizeEventSource,
	declared: func(manifest *v1.ProviderManifest) bool {
		return manifest.GetDataSource().GetReceiveEvents().GetMode() == v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED
	},
	refuse: withIssue(func(issue *v1.Issue) *v1.NormalizeEventSourceResponse {
		return &v1.NormalizeEventSourceResponse{Issue: issue}
	}),
	sound: func(response *v1.NormalizeEventSourceResponse) bool { return validFacts(response.GetResults()...) },
}

func (r *Registry) NormalizeEventSource(ctx context.Context, req *v1.NormalizeEventSourceRequest) (*v1.NormalizeEventSourceResponse, error) {
	return normalizeEventSource.run(ctx, r, req)
}

func (r *remote) NormalizeEventSource(ctx context.Context, req *v1.NormalizeEventSourceRequest) (*v1.NormalizeEventSourceResponse, error) {
	return normalizeEventSource.call(ctx, r, req)
}

func (s *server) NormalizeEventSource(ctx context.Context, req *v1.NormalizeEventSourceRequest) (*v1.NormalizeEventSourceResponse, error) {
	return normalizeEventSource.serve(ctx, s.executor, req)
}
