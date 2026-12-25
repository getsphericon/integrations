package onesignal

import (
	"context"
	"encoding/json"
	"net/http"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection reads the app. It sends nothing, and it does not prove that push is configured.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	report := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN}
	unavailable := func(issue v1.CheckIssue) (*v1.CheckConnectionResponse, error) {
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = issue
		return report, nil
	}
	credentials := req.GetCredentials()
	if !validAccount(credentials) {
		return unavailable(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS)
	}

	status, _, body, err := a.request(ctx, credentials["apiKey"], http.MethodGet, "apps/"+credentials["appId"]+"?view=config", nil)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// The answer also holds the app's push credentials, so only its id is read.
	// https://documentation.onesignal.com/reference/view-an-app
	var app struct {
		ID string `json:"id"`
	}
	switch {
	case status == http.StatusUnauthorized, status == http.StatusNotFound:
		return unavailable(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS)
	case status == http.StatusForbidden:
		return unavailable(v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED)
	case status == http.StatusTooManyRequests:
		report.Issue = v1.CheckIssue_CHECK_ISSUE_THROTTLED
		return report, nil
	case status != http.StatusOK, err != nil, json.Unmarshal(body, &app) != nil, !uuid.MatchString(app.ID):
		report.Issue = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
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
