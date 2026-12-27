package plivo

import (
	"context"
	"net/http"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection verifies access without creating a message.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	report := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN}
	credentials := req.GetCredentials()
	if !validCredentials(credentials) {
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
		return report, nil
	}

	var account struct {
		AuthID string `json:"auth_id"`
	}
	status, err := a.request(ctx, credentials, http.MethodGet, "", nil, &account)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	switch {
	case status == http.StatusUnauthorized, status == http.StatusNotFound:
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	case status == http.StatusForbidden:
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
	case status == http.StatusTooManyRequests:
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
	case status != http.StatusOK, err != nil, account.AuthID != credentials["authId"]:
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	default:
		report.Access = v1.CheckState_CHECK_STATE_AVAILABLE
		report.Features = []*v1.FeatureCheck{{
			Capability:   v1.Capability_CAPABILITY_SMS_SEND,
			Availability: v1.CheckState_CHECK_STATE_UNKNOWN,
		}}
	}
	return report, nil
}
