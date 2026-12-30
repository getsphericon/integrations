package woocommerce

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection reads one order, one customer and the site's own address, and names the store by
// the typed address, which stays the same when the key is replaced. Whether the key may write shows only when a webhook is created.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	s, ok := storeOf(req.GetAccount().GetCredentials().GetValues())
	if !ok {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	issues := make(map[string]*v1.Issue)
	for _, stream := range []string{ordersStream, customersStream} {
		reply, err := a.call(ctx, s, http.MethodGet, "/"+stream, url.Values{"per_page": {"1"}, "_fields": {"id"}}, nil, new([]json.RawMessage))
		if err != nil {
			return nil, err
		}
		switch issue := reply.Issue; issue.GetKind() {
		case v1.IssueKind_ISSUE_KIND_UNSPECIFIED, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
			issues[stream] = issue
		case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED:
			return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}, nil
		default:
			return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issue}, nil
		}
	}
	if issues[ordersStream] != nil && issues[customersStream] != nil {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}}, nil
	}
	switch issue, err := a.checkAddress(ctx, s); {
	case err != nil:
		return nil, err
	case issue.GetKind() == v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED:
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}, nil
	case issue != nil:
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issue}, nil
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: s.address,
		ImportStreams: []*v1.ResourceAccess{
			access(customersStream, issues[customersStream]),
			access(ordersStream, issues[ordersStream]),
		},
		SubscriptionTopics: []*v1.ResourceAccess{access(ordersTopic, issues[ordersStream])},
	}, nil
}

// checkAddress compares the typed address with those the site gives itself, so that a store that
// answers both with and without "www" is not two accounts. The typed address stays the id: a copy of a
// store goes on naming the original. Either of the two addresses is accepted, as a WordPress installed
// apart from its site answers at its own. A site that closes its index or names no address passes.
func (a *Adapter) checkAddress(ctx context.Context, s store) (*v1.Issue, error) {
	var index struct{ Home, URL any }
	var raw json.RawMessage
	reply, err := a.call(ctx, s, http.MethodGet, indexPath, url.Values{"_fields": {"url,home"}}, nil, &raw)
	if err != nil {
		return nil, err
	}
	if reply.Status >= 400 && reply.Status < 500 && reply.Status != http.StatusTooManyRequests {
		return nil, nil
	}
	if issue := reply.Issue; issue != nil {
		return issue, nil
	}
	// An index of another shape names no address.
	_ = json.Unmarshal(raw, &index)
	named := false
	for _, value := range []any{index.Home, index.URL} {
		address, ok := reportedAddress(value)
		if !ok {
			continue
		}
		if address == s.address {
			return nil, nil
		}
		named = true
	}
	if named {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}, nil
	}
	return nil, nil
}

func access(id string, issue *v1.Issue) *v1.ResourceAccess {
	if issue != nil {
		return &v1.ResourceAccess{Id: id, Availability: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}
	}
	return &v1.ResourceAccess{Id: id, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
}
