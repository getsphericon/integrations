package retailcrm

import (
	"context"
	"encoding/json"
	"net/url"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection reads what each stream reads, and names the account by its technical domain, which
// stays the same when the key is replaced or another address of the account is typed.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	refused := func(state v1.CheckState, issue v1.CheckIssue) (*v1.CheckConnectionResponse, error) {
		return &v1.CheckConnectionResponse{Access: state, Issue: issue}, nil
	}
	acc, issue := accountOf(req.GetCredentials())
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return refused(v1.CheckState_CHECK_STATE_UNAVAILABLE, issue)
	}
	// The settings give the time zone, which both streams need, and the statuses say which orders are
	// cancelled.
	paths := [...]string{"/settings", "/orders", "/reference/statuses", "/customers"}
	issues := make(map[string]v1.CheckIssue)
	for _, path := range paths {
		var query url.Values
		if path == "/orders" || path == "/customers" {
			query = url.Values{"limit": {"20"}}
		}
		issue, err := a.call(ctx, acc, path, query, new(json.RawMessage))
		if err != nil {
			return nil, err
		}
		switch issue {
		case v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED:
			issues[path] = issue
		case v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED:
			return refused(v1.CheckState_CHECK_STATE_UNAVAILABLE, issue)
		default:
			return refused(v1.CheckState_CHECK_STATE_UNKNOWN, issue)
		}
	}
	orders := max(issues["/settings"], issues["/orders"], issues["/reference/statuses"])
	customers := max(issues["/settings"], issues["/customers"])
	if orders != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && customers != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return refused(v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED)
	}
	id, issue, err := a.identity(ctx, acc)
	switch {
	case err != nil:
		return nil, err
	case issue == v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED:
		return refused(v1.CheckState_CHECK_STATE_UNAVAILABLE, issue)
	case issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED:
		return refused(v1.CheckState_CHECK_STATE_UNKNOWN, issue)
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: id,
		ImportStreams: []*v1.ResourceAccess{access(customersStream, customers), access(ordersStream, orders)},
	}, nil
}

func access(id string, issue v1.CheckIssue) *v1.ResourceAccess {
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ResourceAccess{Id: id, Availability: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}
	}
	return &v1.ResourceAccess{Id: id, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
}
