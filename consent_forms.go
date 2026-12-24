package integrations

import (
	"context"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// The bounds of the forms of an account. An adapter leaves out what is past them.
const (
	MaxConsentForms     = 500
	MaxConsentQuestions = 100
	MaxConsentID        = 256
)

// ConsentFormLister reads the forms of an account whose questions can record a person's consent.
type ConsentFormLister interface {
	ListConsentForms(context.Context, *v1.ListConsentFormsRequest) (*v1.ListConsentFormsResponse, error)
}

func (r *Registry) ListConsentForms(ctx context.Context, req *v1.ListConsentFormsRequest) (*v1.ListConsentFormsResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, subscriptionTimeout)
	defer cancel()
	if !validConsentFormsRequest(req) {
		return unsupportedConsentForms(), nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	lister, ok := entry.provider.(ConsentFormLister)
	if !ok || !ReadsSettings(entry.manifest, req.GetSettingsVersion()) ||
		!entry.manifest.GetDataSource().GetReceiveEvents().GetAccountConsentForms() {
		return unsupportedConsentForms(), nil
	}
	result, err := observeProviderCall(ctx, r, entry, "ListConsentForms", req, lister.ListConsentForms)
	if err != nil {
		return nil, safeOperationError(err)
	}
	if !validConsentFormsResult(result) {
		return nil, errExecutorOperation
	}
	return result, nil
}

func (r *remote) ListConsentForms(ctx context.Context, req *v1.ListConsentFormsRequest) (*v1.ListConsentFormsResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, subscriptionTimeout)
	defer cancel()
	if !validConsentFormsRequest(req) {
		return unsupportedConsentForms(), nil
	}
	result, err := r.client.ListConsentForms(ctx, req)
	if err != nil {
		return nil, safeRPCError(err)
	}
	if !validConsentFormsResult(result) {
		return nil, errExecutorOperation
	}
	return result, nil
}

func (s *server) ListConsentForms(ctx context.Context, req *v1.ListConsentFormsRequest) (*v1.ListConsentFormsResponse, error) {
	lister, ok := s.executor.(ConsentFormLister)
	if !ok {
		return unsupportedConsentForms(), nil
	}
	result, err := lister.ListConsentForms(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return result, nil
}

func validConsentFormsRequest(req *v1.ListConsentFormsRequest) bool {
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 || req.GetAccountId() == "" || proto.Size(req) > 32<<10 ||
		(req.GetOauth() != nil && (req.GetOauth().GetAccount() != req.GetAccountId() || len(req.GetCredentials()) != 0)) {
		return false
	}
	_, err := proto.Marshal(req)
	return err == nil
}

// validConsentFormsResult holds the forms of an account to what the caller shows and saves. Their ids
// are the service's own, so they follow no pattern of the manifest's.
func validConsentFormsResult(result *v1.ListConsentFormsResponse) bool {
	if result == nil || len(result.GetForms()) > MaxConsentForms || proto.Size(result) > maxCallbackBodyBytes ||
		(result.GetIssue() != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && len(result.GetForms()) != 0) {
		return false
	}
	forms := make(map[string]struct{})
	for _, form := range result.GetForms() {
		if !validAccountResource(forms, form.GetId(), form.GetDisplayName()) ||
			len(form.GetQuestions()) == 0 || len(form.GetQuestions()) > MaxConsentQuestions {
			return false
		}
		questions := make(map[string]struct{})
		for _, question := range form.GetQuestions() {
			if !validAccountResource(questions, question.GetId(), question.GetWording()) {
				return false
			}
		}
	}
	_, err := proto.Marshal(result)
	return err == nil
}

func validAccountResource(seen map[string]struct{}, id, name string) bool {
	_, exists := seen[id]
	if exists || id == "" || len(id) > MaxConsentID || strings.TrimSpace(name) == "" {
		return false
	}
	seen[id] = struct{}{}
	return true
}

func unsupportedConsentForms() *v1.ListConsentFormsResponse {
	return &v1.ListConsentFormsResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}
}
