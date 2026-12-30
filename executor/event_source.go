package executor

import (
	"context"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// maxEventSourceBytes is what gRPC receives in one message by default. The caller bounds the body itself.
const maxEventSourceBytes = 4 << 20

var normalizeEventSource = operation[integrations.EventSourceNormalizer, *v1.NormalizeEventSourceRequest, *v1.NormalizeEventSourceResponse]{
	name: "NormalizeEventSource", timeout: integrations.SendTimeout, limit: maxEventSourceBytes,
	to:     noAccount,
	of:     func(p integrations.Provider) integrations.EventSourceNormalizer { return p.EventSource },
	method: integrations.EventSourceNormalizer.NormalizeEventSource, rpc: v1.ExecutorV6ServiceClient.NormalizeEventSource,
	declared: func(manifest *v1.ProviderManifest) bool {
		return manifest.GetDataSource().GetReceiveEvents().GetMode() == v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED
	},
	refuse: withIssue(func(issue *v1.Issue) *v1.NormalizeEventSourceResponse {
		return &v1.NormalizeEventSourceResponse{Issue: issue}
	}),
	events: (*v1.NormalizeEventSourceResponse).GetResults,
	sound:  func(response *v1.NormalizeEventSourceResponse) bool { return validFacts(response.GetResults()...) },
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
