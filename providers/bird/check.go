package bird

import (
	"context"
	"encoding/json"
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
	region, key := req.GetCredentials()["region"], req.GetCredentials()["apiKey"]
	if !validKey(region, key) {
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
	}
	status, body, err := a.request(ctx, region, key, http.MethodGet, "workspace", nil)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var workspace struct {
		ID          string `json:"id"`
		SuspendedAt string `json:"suspended_at"`
	}
	switch {
	// 421 is the host of another region than the key's.
	case status == http.StatusUnauthorized, status == http.StatusMisdirectedRequest:
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
	case status == http.StatusForbidden:
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED})
	case status == http.StatusTooManyRequests:
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
		return report, nil
	case status != http.StatusOK, err != nil, json.Unmarshal(body, &workspace) != nil, !workspaceID.MatchString(workspace.ID):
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
