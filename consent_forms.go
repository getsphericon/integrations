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

var listConsentForms = operation[ConsentFormLister, *v1.ListConsentFormsRequest, *v1.ListConsentFormsResponse]{
	name: "ListConsentForms", timeout: subscriptionTimeout,
	of:     func(p Provider) ConsentFormLister { return p.ConsentForms },
	method: ConsentFormLister.ListConsentForms, rpc: v1.ExecutorV6ServiceClient.ListConsentForms,
	declared: func(manifest *v1.ProviderManifest) bool {
		return manifest.GetDataSource().GetReceiveEvents().GetAccountConsentForms()
	},
	refuse: withIssue(func(issue *v1.Issue) *v1.ListConsentFormsResponse { return &v1.ListConsentFormsResponse{Issue: issue} }),
	check:  invalidUnless(func(req *v1.ListConsentFormsRequest) bool { return ofOneAccount(req) }),
	sound:  validConsentFormsResult,
}

func (r *Registry) ListConsentForms(ctx context.Context, req *v1.ListConsentFormsRequest) (*v1.ListConsentFormsResponse, error) {
	return listConsentForms.run(ctx, r, req)
}

func (r *remote) ListConsentForms(ctx context.Context, req *v1.ListConsentFormsRequest) (*v1.ListConsentFormsResponse, error) {
	return listConsentForms.call(ctx, r, req)
}

func (s *server) ListConsentForms(ctx context.Context, req *v1.ListConsentFormsRequest) (*v1.ListConsentFormsResponse, error) {
	return listConsentForms.serve(ctx, s.executor, req)
}

// ofOneAccount tells whether a request names its account, and by one kind of credentials alone.
func ofOneAccount(req interface {
	GetAccountId() string
	GetCredentials() map[string]string
	GetOauth() *v1.OAuthConnection
},
) bool {
	return req.GetAccountId() != "" &&
		(req.GetOauth() == nil || (req.GetOauth().GetAccount() == req.GetAccountId() && len(req.GetCredentials()) == 0))
}

// validConsentFormsResult holds the forms of an account to what the caller shows and saves. Their ids
// are the service's own, so they follow no pattern of the manifest's.
func validConsentFormsResult(result *v1.ListConsentFormsResponse) bool {
	if len(result.GetForms()) > MaxConsentForms || proto.Size(result) > maxCallbackBodyBytes ||
		(result.GetIssue() != nil && len(result.GetForms()) != 0) {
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
