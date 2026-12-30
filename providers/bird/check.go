package bird

import (
	"context"
	"net/http"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection reads the workspace of the API key, which sends nothing. A workspace key cannot
// read the wallet balance. https://bird.com/openapi.json
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	report := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN}
	unavailable := func(issue *v1.Issue) (*v1.CheckConnectionResponse, error) {
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = issue
		return report, nil
	}
	credentials := req.GetAccount().GetCredentials().GetValues()
	region, key := credentials["region"], credentials["apiKey"]
	if !validKey(region, key) {
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
	}
	var workspace struct {
		ID          string `json:"id"`
		SuspendedAt string `json:"suspended_at"`
	}
	answer, err := a.call(ctx, region, key, http.MethodGet, "workspace", nil, &workspace)
	if err != nil {
		return nil, err
	}
	if issue := answer.Issue; issue != nil {
		issue.ErrorCode = int32(errorCode(answer.Body))
		switch issue.GetKind() {
		case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
			return unavailable(issue)
		}
		report.Issue = issue
		return report, nil
	}
	if !workspaceID.MatchString(workspace.ID) {
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
		return report, nil
	}
	report.Access = v1.CheckState_CHECK_STATE_AVAILABLE
	report.AccountId = workspace.ID
	feature := &v1.FeatureCheck{Capability: v1.Capability_CAPABILITY_SMS_SEND, Availability: v1.CheckState_CHECK_STATE_UNKNOWN}
	// A suspended workspace sends nothing and can still be read.
	if workspace.SuspendedAt != "" {
		feature.Availability = v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
	report.Features = []*v1.FeatureCheck{feature}
	return report, nil
}
