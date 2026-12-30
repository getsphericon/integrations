package telnyx

import (
	"context"
	"net/http"
	"strconv"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection reads the account's messaging profiles, which name its organization, and its
// balance. It sends nothing.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	report := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN}
	unavailable := func(issue *v1.Issue) (*v1.CheckConnectionResponse, error) {
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = issue
		return report, nil
	}
	key := req.GetAccount().GetCredentials().GetValues()["apiKey"]
	if !validKey(key) {
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
	}

	var profiles struct {
		Data []struct {
			OrganizationID string `json:"organization_id"`
		} `json:"data"`
	}
	answer, err := a.call(ctx, key, http.MethodGet, "messaging_profiles?page%5Bsize%5D=1", nil, &profiles)
	if err != nil {
		return nil, err
	}
	switch issue := answer.Issue; {
	case issue.GetKind() == v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, issue.GetKind() == v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
		return unavailable(issue)
	case issue != nil:
		report.Issue = issue
		return report, nil
	case profiles.Data != nil && len(profiles.Data) == 0:
		// Telnyx sends nothing without a messaging profile.
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED})
	case len(profiles.Data) == 0, !uuid.MatchString(profiles.Data[0].OrganizationID):
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
		return report, nil
	}
	report.Access = v1.CheckState_CHECK_STATE_AVAILABLE
	report.AccountId = profiles.Data[0].OrganizationID
	report.Features = []*v1.FeatureCheck{{
		Capability:   v1.Capability_CAPABILITY_SMS_SEND,
		Availability: v1.CheckState_CHECK_STATE_UNKNOWN,
	}}
	a.addBalance(ctx, key, report)
	return report, ctx.Err()
}

// addBalance leaves the report as it is when the balance cannot be read.
func (a *Adapter) addBalance(ctx context.Context, key string, report *v1.CheckConnectionResponse) {
	var balance struct {
		Data struct {
			Balance  string `json:"balance"`
			Currency string `json:"currency"`
		} `json:"data"`
	}
	answer, err := a.call(ctx, key, http.MethodGet, "balance", nil, &balance)
	permission := &v1.PermissionCheck{Permission: v1.Permission_PERMISSION_ACCOUNT_BALANCE_READ}
	if answer.Issue.GetKind() == v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
		permission.Availability = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Permissions = []*v1.PermissionCheck{permission}
		return
	}
	if err != nil || answer.Issue != nil || balance.Data.Currency == "" {
		return
	}
	amount, err := strconv.ParseFloat(balance.Data.Balance, 64)
	if err != nil {
		return
	}
	permission.Availability = v1.CheckState_CHECK_STATE_AVAILABLE
	report.Permissions = []*v1.PermissionCheck{permission}
	report.AccountBalance = &v1.AccountBalance{Amount: amount, Currency: balance.Data.Currency}
}
