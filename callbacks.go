package integrations

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// CallbackExecutor verifies and normalizes a public callback without storing
// facts or answering the HTTP request. Registry and NewRemote both implement it.
type CallbackExecutor interface {
	VerifyCallback(context.Context, *integrationv1.VerifyCallbackRequest) (*integrationv1.VerifyCallbackResponse, error)
}

const (
	callbackTimeout      = 5 * time.Second
	maxCallbackBodyBytes = 1 << 20
)

func (r *Registry) VerifyCallback(ctx context.Context, req *integrationv1.VerifyCallbackRequest) (*integrationv1.VerifyCallbackResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, callbackTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validCallbackRequest(req) {
		return malformedCallback(), nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	provider, ok := entry.provider.(CallbackExecutor)
	if !ok || !ReadsSettings(entry.manifest, req.GetSettingsVersion()) {
		return unsupportedCallback(), nil
	}
	response, err := observeProviderCall(ctx, r, entry, "VerifyCallback", declaredHeaders(req, entry.manifest), provider.VerifyCallback)
	if err == nil && !validBusinessEvents(response.GetBusinessEvents()) {
		return nil, errExecutorOperation
	}
	return response, safeOperationError(err)
}

// declaredHeaders is the request with no header but Content-Type and those the manifest declares, so
// that an adapter never comes to read one that callers do not pass.
func declaredHeaders(req *integrationv1.VerifyCallbackRequest, manifest *integrationv1.ProviderManifest) *integrationv1.VerifyCallbackRequest {
	undeclared := func(header *integrationv1.CallbackHeader) bool {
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
// by itself, and whether each order is whole.
func validBusinessEvents(delivery *integrationv1.BusinessEvents) bool {
	if !validOrders(delivery.GetOperations()) {
		return false
	}
	references := delivery.GetNotificationReferences()
	if len(references) == 0 {
		return true
	}
	return len(delivery.GetOperations()) == 0 && delivery.GetDeliveryId() == "" && len(references) <= MaxNotificationReferences &&
		!slices.ContainsFunc(references, func(ref *integrationv1.NotificationReference) bool { return !ValidNotificationReference(ref) })
}

func (r *remote) VerifyCallback(ctx context.Context, req *integrationv1.VerifyCallbackRequest) (*integrationv1.VerifyCallbackResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, callbackTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validCallbackRequest(req) {
		return malformedCallback(), nil
	}
	response, err := r.client.VerifyCallback(ctx, req)
	if err != nil {
		return nil, safeRPCError(err)
	}
	if !validBusinessEvents(response.GetBusinessEvents()) {
		return nil, errExecutorOperation
	}
	return response, nil
}

func (s *server) VerifyCallback(ctx context.Context, req *integrationv1.VerifyCallbackRequest) (*integrationv1.VerifyCallbackResponse, error) {
	executor, ok := s.executor.(CallbackExecutor)
	if !ok {
		return unsupportedCallback(), nil
	}
	response, err := executor.VerifyCallback(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return response, nil
}

func validCallbackRequest(req *integrationv1.VerifyCallbackRequest) bool {
	if req == nil || len(req.Body) > maxCallbackBodyBytes || !utf8.ValidString(req.ProviderId) ||
		!utf8.ValidString(req.Method) || !utf8.ValidString(req.Url) {
		return false
	}
	if oauth := req.GetOauth(); oauth != nil &&
		(len(req.GetCredentials()) != 0 || len(req.GetSettings()) != 0 || !utf8.ValidString(oauth.GetAccount()) ||
			!utf8.ValidString(oauth.GetClientSecret()) || !utf8.ValidString(oauth.GetExpectedUrl())) {
		return false
	}
	for _, fields := range []map[string]string{req.Credentials, req.Settings} {
		for k, v := range fields {
			if !utf8.ValidString(k) || !utf8.ValidString(v) {
				return false
			}
		}
	}
	for _, header := range req.Headers {
		if !utf8.ValidString(header.GetName()) {
			return false
		}
	}
	return true
}

func malformedCallback() *integrationv1.VerifyCallbackResponse {
	return &integrationv1.VerifyCallbackResponse{Outcome: integrationv1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
}

func unsupportedCallback() *integrationv1.VerifyCallbackResponse {
	return &integrationv1.VerifyCallbackResponse{Outcome: integrationv1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED}
}
