package wix

import (
	"context"
	"net/http"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection reads one order and one contact, and names the account by the site's ID, which stays
// the same when the key is replaced.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	s, ok := siteOf(req.GetAccount().GetCredentials().GetValues())
	if !ok {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	_, orders, err := a.call(ctx, s, http.MethodPost, ordersSearchPath, searchRequest{Search: query{Paging: paging{Limit: 1}}}, new(ordersPage))
	if err != nil {
		return nil, err
	}
	_, contacts, err := a.call(ctx, s, http.MethodPost, contactsQueryPath, queryRequest{Query: query{Paging: paging{Limit: 1}}}, new(contactsPage))
	if err != nil {
		return nil, err
	}
	// A refused key refuses both, and an answer that says nothing of one says nothing of the account.
	for _, issue := range []*v1.Issue{orders, contacts} {
		switch issue.GetKind() {
		case v1.IssueKind_ISSUE_KIND_UNSPECIFIED, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED:
		case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS:
			return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}, nil
		default:
			return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issue}, nil
		}
	}
	if orders != nil && contacts != nil {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: contacts}, nil
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: s.id,
		ImportStreams: []*v1.ResourceAccess{access(contactsStream, contacts), access(ordersStream, orders)},
	}, nil
}

func access(id string, issue *v1.Issue) *v1.ResourceAccess {
	if issue != nil {
		return &v1.ResourceAccess{Id: id, Availability: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}
	}
	return &v1.ResourceAccess{Id: id, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
}
