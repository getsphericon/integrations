package telnyx

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection reads the account's messaging profiles, which name its organization, and its
// balance. It sends nothing.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	report := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN}
	unavailable := func(issue v1.CheckIssue) (*v1.CheckConnectionResponse, error) {
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = issue
		return report, nil
	}
	key := req.GetCredentials()["apiKey"]
	if !validKey(key) {
		return unavailable(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS)
	}

	status, body, err := a.request(ctx, key, http.MethodGet, "messaging_profiles?page%5Bsize%5D=1", nil)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var profiles struct {
		Data []struct {
			OrganizationID string `json:"organization_id"`
		} `json:"data"`
	}
	switch {
	case status == http.StatusUnauthorized:
		return unavailable(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS)
	case status == http.StatusForbidden:
		return unavailable(v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED)
	case status == http.StatusTooManyRequests:
		report.Issue = v1.CheckIssue_CHECK_ISSUE_THROTTLED
		return report, nil
	case status != http.StatusOK, err != nil, json.Unmarshal(body, &profiles) != nil, profiles.Data == nil:
		report.Issue = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
		return report, nil
	case len(profiles.Data) == 0:
		// Telnyx sends nothing without a messaging profile.
		return unavailable(v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED)
	case !uuid.MatchString(profiles.Data[0].OrganizationID):
		report.Issue = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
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
	status, body, err := a.request(ctx, key, http.MethodGet, "balance", nil)
	permission := &v1.PermissionCheck{Permission: v1.Permission_PERMISSION_ACCOUNT_BALANCE_READ}
	if status == http.StatusForbidden {
		permission.Availability = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Permissions = []*v1.PermissionCheck{permission}
		return
	}
	var balance struct {
		Data struct {
			Balance  string `json:"balance"`
			Currency string `json:"currency"`
		} `json:"data"`
	}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &balance) != nil || balance.Data.Currency == "" {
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
