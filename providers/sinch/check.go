package sinch

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// appChannel is all that is read of a channel of the app.
type appChannel struct {
	Name string `json:"channel"`
}

// CheckConnection reads the app, whose answer holds the tokens of its channels: nothing of it is
// kept beyond its id and the names of its channels. It sends nothing.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	report := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN}
	account, ok := accountOf(req.GetCredentials())
	if !ok {
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	token, status := a.token(ctx, account)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// The token endpoint refuses a wrong key with 400 too.
	if status == http.StatusBadRequest {
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	var body []byte
	var err error
	if status == http.StatusOK {
		status, body, err = a.call(ctx, token, http.MethodGet,
			account.origin+"/v1/projects/"+account.project+"/apps/"+account.app, nil)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	var app struct {
		ID       string       `json:"id"`
		Channels []appChannel `json:"channel_credentials"`
	}
	switch {
	// The project has no such app in this region.
	case status == http.StatusUnauthorized, status == http.StatusNotFound:
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	case status == http.StatusForbidden:
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}), nil
	case status == http.StatusTooManyRequests:
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
		return report, nil
	case status != http.StatusOK, err != nil, json.Unmarshal(body, &app) != nil, app.ID != account.app:
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
		return report, nil
	}
	if !slices.Contains(app.Channels, appChannel{channel}) {
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}), nil
	}
	report.Access = v1.CheckState_CHECK_STATE_AVAILABLE
	report.AccountId = app.ID
	report.Features = []*v1.FeatureCheck{{
		Capability:   v1.Capability_CAPABILITY_SMS_SEND,
		Availability: v1.CheckState_CHECK_STATE_UNKNOWN,
	}}
	return report, nil
}

func unavailable(issue *v1.Issue) *v1.CheckConnectionResponse {
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}
}
