package infobip

import (
	"context"
	"encoding/json"
	"net/http"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection reads the account balance, which sends nothing. Infobip names no account in it, and the
// base URL is what the member typed, which proves nothing about the key, so no account_id is returned.
//
// Reading the balance needs a scope that sending does not, so a key that Infobip authenticates and
// forbids the balance to is available.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	report := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN}
	name, key := host(req.GetCredentials()["baseUrl"]), req.GetCredentials()["apiKey"]
	if name == "" || !validKey(key) {
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
		return report, nil
	}
	code, body, err := a.request(ctx, name, key, http.MethodGet, "/account/1/balance", nil)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var balance struct {
		Amount   *float64 `json:"balance"`
		Currency string   `json:"currency"`
	}
	permission := &v1.PermissionCheck{Permission: v1.Permission_PERMISSION_ACCOUNT_BALANCE_READ}
	switch {
	case code == http.StatusUnauthorized:
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
		return report, nil
	case code == http.StatusTooManyRequests:
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
		return report, nil
	case code == http.StatusForbidden:
		permission.Availability = v1.CheckState_CHECK_STATE_UNAVAILABLE
	case code == http.StatusOK && err == nil && json.Unmarshal(body, &balance) == nil && balance.Amount != nil && balance.Currency != "":
		permission.Availability = v1.CheckState_CHECK_STATE_AVAILABLE
		report.AccountBalance = &v1.AccountBalance{Amount: *balance.Amount, Currency: balance.Currency}
	default:
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
		return report, nil
	}
	report.Access = v1.CheckState_CHECK_STATE_AVAILABLE
	report.Permissions = []*v1.PermissionCheck{permission}
	report.Features = []*v1.FeatureCheck{
		{Capability: v1.Capability_CAPABILITY_SMS_SEND, Availability: v1.CheckState_CHECK_STATE_UNKNOWN},
		{Capability: v1.Capability_CAPABILITY_WHATSAPP_SEND, Availability: v1.CheckState_CHECK_STATE_UNKNOWN},
	}
	return report, nil
}
