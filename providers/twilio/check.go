package twilio

import (
	"context"
	"net/http"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection inspects account and sender access without creating a message.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	credentials, ok := auth(req.GetAccount().GetCredentials().GetValues())
	if !ok {
		return &v1.CheckConnectionResponse{
			Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		}, nil
	}
	var account struct {
		SID string `json:"sid" exchange:"required"`
	}
	answer, err := a.call(ctx, credentials, http.MethodGet, a.accountURL(credentials.account)+".json", nil, &account)
	if err != nil {
		return nil, err
	}
	report := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN}
	if answer.Issue != nil {
		report.Issue = answer.Issue
		if report.Issue.GetKind() == v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || report.Issue.GetKind() == v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
			report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		}
		return report, nil
	}
	if account.SID != credentials.account {
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		return report, nil
	}
	report.Access = v1.CheckState_CHECK_STATE_AVAILABLE
	report.Features = []*v1.FeatureCheck{{Capability: v1.Capability_CAPABILITY_SMS_SEND, Availability: v1.CheckState_CHECK_STATE_UNKNOWN}}
	return report, nil
}
