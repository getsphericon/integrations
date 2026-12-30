package bigcommerce

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection reads one order and one customer, and names the store by its hash, which stays the
// same when the access token is replaced. Webhooks need no scope of their own.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	s, ok := storeOf(req.GetAccount().GetCredentials().GetValues())
	if !ok {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	issues := make(map[string]*v1.Issue)
	// A store with no orders answers 204, which leaves the list as it is.
	var customers struct {
		Data []json.RawMessage `exchange:"required"`
	}
	for _, read := range [...]struct {
		stream, path string
		list         any
	}{{ordersStream, "/v2/orders", new([]json.RawMessage)}, {customersStream, "/v3/customers", &customers}} {
		_, issue, err := a.call(ctx, s, http.MethodGet, read.path, url.Values{"limit": {"1"}}, nil, read.list)
		if err != nil {
			return nil, err
		}
		issues[read.stream] = issue
	}
	// An answer that says nothing of one stream's permission says nothing of the account.
	for _, stream := range []string{ordersStream, customersStream} {
		switch issue := issues[stream]; issue.GetKind() {
		case v1.IssueKind_ISSUE_KIND_UNSPECIFIED, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
		case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS:
			return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}, nil
		default:
			return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issue}, nil
		}
	}
	if issues[ordersStream] != nil && issues[customersStream] != nil {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}}, nil
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: s.hash,
		ImportStreams: []*v1.ResourceAccess{
			access(customersStream, issues[customersStream]),
			access(ordersStream, issues[ordersStream]),
		},
		SubscriptionTopics: []*v1.ResourceAccess{access(ordersTopic, issues[ordersStream])},
	}, nil
}

func access(id string, issue *v1.Issue) *v1.ResourceAccess {
	if issue != nil {
		return &v1.ResourceAccess{Id: id, Availability: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}
	}
	return &v1.ResourceAccess{Id: id, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
}
