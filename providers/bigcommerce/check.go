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
	s, ok := storeOf(req.GetCredentials())
	if !ok {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS}, nil
	}
	issues := make(map[string]v1.CheckIssue)
	for _, read := range [...]struct{ stream, path string }{{ordersStream, "/v2/orders"}, {customersStream, "/v3/customers"}} {
		_, issue, err := a.call(ctx, s, http.MethodGet, read.path, url.Values{"limit": {"1"}}, nil, new(json.RawMessage))
		if err != nil {
			return nil, err
		}
		issues[read.stream] = issue
	}
	// An answer that says nothing of one stream's permission says nothing of the account.
	for _, stream := range []string{ordersStream, customersStream} {
		switch issue := issues[stream]; issue {
		case v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED:
		case v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS:
			return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}, nil
		default:
			return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issue}, nil
		}
	}
	if issues[ordersStream] != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && issues[customersStream] != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED}, nil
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

func access(id string, issue v1.CheckIssue) *v1.ResourceAccess {
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ResourceAccess{Id: id, Availability: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}
	}
	return &v1.ResourceAccess{Id: id, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
}
