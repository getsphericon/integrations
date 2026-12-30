package magento

import (
	"context"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection reads one row of each list and names the store by the typed address, which stays
// the same when the integration's keys are replaced.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	s, ok := storeOf(req.GetAccount().GetCredentials().GetValues())
	if !ok {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	issues := make(map[string]*v1.Issue)
	for _, read := range [...]struct{ stream, resource string }{
		{ordersStream, ordersPath}, {ordersStream, creditMemosPath}, {customersStream, customersPath},
	} {
		var out page[struct{}]
		issue, err := a.search(ctx, s, read.resource, criteria{size: 1}, &out)
		if err != nil {
			return nil, err
		}
		switch issue.GetKind() {
		case v1.IssueKind_ISSUE_KIND_UNSPECIFIED:
		case v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
			issues[read.stream] = issue
		case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED:
			return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}, nil
		default:
			return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issue}, nil
		}
	}
	if len(issues) == 2 {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}}, nil
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: s.address,
		ImportStreams: []*v1.ResourceAccess{
			access(customersStream, issues[customersStream]),
			access(ordersStream, issues[ordersStream]),
		},
	}, nil
}

func access(id string, issue *v1.Issue) *v1.ResourceAccess {
	if issue != nil {
		return &v1.ResourceAccess{Id: id, Availability: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}
	}
	return &v1.ResourceAccess{Id: id, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
}
