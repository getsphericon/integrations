package insales

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection reads one order and one customer, and names the store by its technical host, which
// stays the same when the access key is replaced.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	refused := func(state v1.CheckState, issue v1.CheckIssue) (*v1.CheckConnectionResponse, error) {
		return &v1.CheckConnectionResponse{Access: state, Issue: issue}, nil
	}
	s, issue := shopOf(req.GetCredentials())
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return refused(v1.CheckState_CHECK_STATE_UNAVAILABLE, issue)
	}
	issues := make(map[string]v1.CheckIssue)
	for _, read := range [...]struct{ stream, path string }{{ordersStream, "/admin/orders.json"}, {customersStream, "/admin/clients.json"}} {
		_, issue, err := a.call(ctx, s, http.MethodGet, read.path, url.Values{"per_page": {"1"}}, nil, new([]json.RawMessage))
		if err != nil {
			return nil, err
		}
		switch issue {
		case v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED:
			issues[read.stream] = issue
		case v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED:
			return refused(v1.CheckState_CHECK_STATE_UNAVAILABLE, issue)
		default:
			return refused(v1.CheckState_CHECK_STATE_UNKNOWN, issue)
		}
	}
	if issues[ordersStream] != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && issues[customersStream] != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return refused(v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED)
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: s.host,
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
