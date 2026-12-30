package onesignal

import (
	"context"
	"net/http"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection reads the app. It sends nothing, and it does not prove that push is configured.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	report := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN}
	unavailable := func(issue *v1.Issue) (*v1.CheckConnectionResponse, error) {
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = issue
		return report, nil
	}
	credentials := req.GetAccount().GetCredentials().GetValues()
	if !validAccount(credentials) {
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
	}

	// The answer also holds the app's push credentials, so only its id is read.
	// https://documentation.onesignal.com/reference/view-an-app
	var app struct {
		ID string `json:"id"`
	}
	answer, err := a.call(ctx, credentials["apiKey"], http.MethodGet, "apps/"+credentials["appId"]+"?view=config", nil, &app)
	if err != nil {
		return nil, err
	}
	switch issue := answer.Issue; {
	case answer.Status == http.StatusNotFound:
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
	case issue.GetKind() == v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, issue.GetKind() == v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
		return unavailable(issue)
	case issue != nil:
		report.Issue = issue
		return report, nil
	case !uuid.MatchString(app.ID):
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
		return report, nil
	}
	report.Access = v1.CheckState_CHECK_STATE_AVAILABLE
	report.AccountId = app.ID
	report.Features = []*v1.FeatureCheck{{
		Capability:   v1.Capability_CAPABILITY_MOBILE_PUSH_SEND,
		Availability: v1.CheckState_CHECK_STATE_UNKNOWN,
	}}
	return report, nil
}
