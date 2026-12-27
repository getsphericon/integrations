package shopify

import (
	"context"
	"slices"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	oauth := req.GetOauth()
	if oauth.GetAccessToken() == "" {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	var response struct {
		Data struct {
			Installation *struct {
				AccessScopes []struct{ Handle string } `json:"accessScopes"`
			} `json:"currentAppInstallation"`
		}
		Errors []graphqlError
	}
	body := strings.NewReader(`{"query":"{ currentAppInstallation { accessScopes { handle } } }"}`)
	issue, err := a.request(ctx, oauth.GetAccount(), graphqlPath, "application/json", oauth.GetAccessToken(), body, &response)
	if err != nil {
		return nil, err
	}
	switch issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}, nil
	case v1.IssueKind_ISSUE_KIND_UNSPECIFIED:
	default:
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issue}, nil
	}
	if errorsIssue(response.Errors).GetKind() == v1.IssueKind_ISSUE_KIND_THROTTLED {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}}, nil
	}
	if response.Data.Installation == nil || len(response.Errors) > 0 {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}, nil
	}
	scopes := make([]string, 0, len(response.Data.Installation.AccessScopes))
	for _, scope := range response.Data.Installation.AccessScopes {
		scopes = append(scopes, scope.Handle)
	}
	slices.Sort(scopes)
	return &v1.CheckConnectionResponse{
		Access:        v1.CheckState_CHECK_STATE_AVAILABLE,
		GrantedScopes: slices.Compact(scopes),
		ImportStreams: []*v1.ResourceAccess{
			scopeAccess(scopes, "customers", "read_customers"),
			scopeAccess(scopes, "orders", "read_orders"),
		},
		SubscriptionTopics: []*v1.ResourceAccess{scopeAccess(scopes, orderSubscriptionTopic, "read_orders")},
	}, nil
}

func scopeAccess(scopes []string, id, scope string) *v1.ResourceAccess {
	if !slices.Contains(scopes, scope) {
		return &v1.ResourceAccess{Id: id, Availability: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}}
	}
	return &v1.ResourceAccess{Id: id, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
}
