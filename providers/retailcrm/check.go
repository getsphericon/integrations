package retailcrm

import (
	"cmp"
	"context"
	"encoding/json"
	"net/url"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection reads what each stream reads, and names the account by its technical domain, which
// stays the same when the key is replaced or another address of the account is typed.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	refused := func(state v1.CheckState, issue *v1.Issue) (*v1.CheckConnectionResponse, error) {
		return &v1.CheckConnectionResponse{Access: state, Issue: issue}, nil
	}
	acc, issue := accountOf(req.GetAccount().GetCredentials().GetValues())
	if issue != nil {
		return refused(v1.CheckState_CHECK_STATE_UNAVAILABLE, issue)
	}
	// The settings give the time zone, which both streams need, and the statuses say which orders are
	// cancelled.
	paths := [...]string{"/settings", "/orders", "/reference/statuses", "/customers"}
	issues := make(map[string]*v1.Issue)
	for _, path := range paths {
		var query url.Values
		if path == "/orders" || path == "/customers" {
			query = url.Values{"limit": {"20"}}
		}
		issue, err := a.call(ctx, acc, path, query, new(json.RawMessage))
		if err != nil {
			return nil, err
		}
		switch issue.GetKind() {
		case v1.IssueKind_ISSUE_KIND_UNSPECIFIED, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
			issues[path] = issue
		case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED:
			return refused(v1.CheckState_CHECK_STATE_UNAVAILABLE, issue)
		default:
			return refused(v1.CheckState_CHECK_STATE_UNKNOWN, issue)
		}
	}
	orders := cmp.Or(issues["/settings"], issues["/orders"], issues["/reference/statuses"])
	customers := cmp.Or(issues["/settings"], issues["/customers"])
	if orders != nil && customers != nil {
		return refused(v1.CheckState_CHECK_STATE_UNAVAILABLE, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED})
	}
	id, issue, err := a.identity(ctx, acc)
	switch {
	case err != nil:
		return nil, err
	case issue.GetKind() == v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED:
		return refused(v1.CheckState_CHECK_STATE_UNAVAILABLE, issue)
	case issue != nil:
		return refused(v1.CheckState_CHECK_STATE_UNKNOWN, issue)
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: id,
		ImportStreams: []*v1.ResourceAccess{access(customersStream, customers), access(ordersStream, orders)},
	}, nil
}

func access(id string, issue *v1.Issue) *v1.ResourceAccess {
	if issue != nil {
		return &v1.ResourceAccess{Id: id, Availability: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}
	}
	return &v1.ResourceAccess{Id: id, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
}
