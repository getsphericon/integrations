package executor

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor/internal/manifest"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

const (
	callbackTimeout      = 5 * time.Second
	maxCallbackBodyBytes = 1 << 20
)

var verifyCallback = operation[integrations.CallbackExecutor, *v1.VerifyCallbackRequest, *v1.VerifyCallbackResponse]{
	name: "VerifyCallback", timeout: callbackTimeout, limit: maxCallbackBodyBytes + maxRequestBytes,
	of:     func(p integrations.Provider) integrations.CallbackExecutor { return p.Callbacks },
	method: integrations.CallbackExecutor.VerifyCallback, rpc: v1.ExecutorV6ServiceClient.VerifyCallback,
	// The inbound adapters read callbacks too: those of the services behind a plain relay, which reports
	// nothing by itself and so has no capability for it.
	declared: func(m *v1.ProviderManifest) bool {
		return len(m.GetInboundAdapters()) != 0 || manifest.HasCapability(m, v1.Capability_CAPABILITY_DELIVERY_CALLBACK, v1.Capability_CAPABILITY_TELEGRAM_BOT) ||
			m.GetDataSource().GetReceiveEvents().GetMode() == v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT
	},
	refuse: func(diagnostic v1.Diagnostic) *v1.VerifyCallbackResponse {
		if diagnostic == v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER {
			return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED}
		}
		return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
	},
	check: invalidUnless(func(req *v1.VerifyCallbackRequest) bool {
		return len(req.GetBody()) <= maxCallbackBodyBytes &&
			(req.GetOauth() == nil || (len(req.GetCredentials()) == 0 && len(req.GetSettings()) == 0))
	}),
	events: func(response *v1.VerifyCallbackResponse) []*v1.EventSourceResult {
		return response.GetBusinessEvents().GetOperations()
	},
	sound: func(response *v1.VerifyCallbackResponse) bool {
		return validBusinessEvents(response.GetBusinessEvents())
	},
}

func (r *Registry) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	op := verifyCallback
	op.method = func(adapter integrations.CallbackExecutor, ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
		r.mu.RLock()
		manifest := r.providers[req.GetProviderId()].Manifest
		r.mu.RUnlock()
		return adapter.VerifyCallback(ctx, declaredHeaders(req, manifest))
	}
	return op.run(ctx, r, req)
}

func (r *remote) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	return verifyCallback.call(ctx, r, req)
}

func (s *server) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	return verifyCallback.serve(ctx, s.executor, req)
}

// declaredHeaders is the request with no header but Content-Type and those the manifest declares, so
// that an adapter never comes to read one that callers do not pass.
func declaredHeaders(req *v1.VerifyCallbackRequest, manifest *v1.ProviderManifest) *v1.VerifyCallbackRequest {
	undeclared := func(header *v1.CallbackHeader) bool {
		return !strings.EqualFold(header.GetName(), "Content-Type") &&
			!slices.ContainsFunc(manifest.GetRequestHeaders(), func(name string) bool { return strings.EqualFold(header.GetName(), name) })
	}
	if !slices.ContainsFunc(req.GetHeaders(), undeclared) {
		return req
	}
	req = proto.CloneOf(req)
	req.Headers = slices.DeleteFunc(req.Headers, undeclared)
	return req
}

// validBusinessEvents tells whether a delivery holds either operations or references, each reference
// by itself, and whether each order and deal is whole.
func validBusinessEvents(delivery *v1.BusinessEvents) bool {
	if !validFacts(delivery.GetOperations()...) {
		return false
	}
	references := delivery.GetNotificationReferences()
	if len(references) == 0 {
		return true
	}
	return len(delivery.GetOperations()) == 0 && delivery.GetDeliveryId() == "" && len(references) <= integrations.MaxNotificationReferences &&
		!slices.ContainsFunc(references, func(ref *v1.NotificationReference) bool { return !integrations.ValidNotificationReference(ref) })
}
