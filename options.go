package integrations

import (
	"context"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// OptionLister reads account-bound setup choices without changing external
// state. Implementations must check dependency values and account authorization
// for exact lookups as well as for search. Page tokens must be valid only for
// the account, source, dependencies and search that issued them.
type OptionLister interface {
	ListOptions(context.Context, *v1.ListOptionsRequest) (*v1.ListOptionsResponse, error)
}

const optionsTimeout = 5 * time.Second

var listOptions = operation[OptionLister, *v1.ListOptionsRequest, *v1.ListOptionsResponse]{
	name: "ListOptions", timeout: optionsTimeout,
	of:     func(p Provider) OptionLister { return p.Options },
	method: OptionLister.ListOptions, rpc: v1.ExecutorV6ServiceClient.ListOptions,
	unsaid: true,
	refuse: withIssue(func(issue *v1.Issue) *v1.ListOptionsResponse { return &v1.ListOptionsResponse{Issue: issue} }),
	check: invalidUnless(func(req *v1.ListOptionsRequest) bool {
		return req.GetSource() != "" && (req.GetSelectedValue() == "" || (req.GetPageToken() == "" && req.GetSearch() == ""))
	}),
}

func (r *Registry) ListOptions(ctx context.Context, req *v1.ListOptionsRequest) (*v1.ListOptionsResponse, error) {
	return listOptions.run(ctx, r, req)
}

func (r *remote) ListOptions(ctx context.Context, req *v1.ListOptionsRequest) (*v1.ListOptionsResponse, error) {
	return listOptions.call(ctx, r, req)
}

func (s *server) ListOptions(ctx context.Context, req *v1.ListOptionsRequest) (*v1.ListOptionsResponse, error) {
	return listOptions.serve(ctx, s.executor, req)
}
