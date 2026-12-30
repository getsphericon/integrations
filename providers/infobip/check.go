package infobip

import (
	"context"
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
	credentials := req.GetAccount().GetCredentials().GetValues()
	name, key := host(credentials["baseUrl"]), credentials["apiKey"]
	if name == "" || !validKey(key) {
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
		return report, nil
	}
	var balance struct {
		Amount   *float64 `json:"balance"`
		Currency string   `json:"currency"`
	}
	answer, err := a.call(ctx, name, key, http.MethodGet, "/account/1/balance", nil, &balance)
	if err != nil {
		return nil, err
	}
	permission := &v1.PermissionCheck{Permission: v1.Permission_PERMISSION_ACCOUNT_BALANCE_READ}
	switch {
	case answer.Status == http.StatusForbidden:
		permission.Availability = v1.CheckState_CHECK_STATE_UNAVAILABLE
	case answer.Issue != nil:
		report.Issue = answer.Issue
		if report.Issue.GetKind() == v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
			report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		}
		return report, nil
	case balance.Amount == nil || balance.Currency == "":
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
		return report, nil
	default:
		permission.Availability = v1.CheckState_CHECK_STATE_AVAILABLE
		report.AccountBalance = &v1.AccountBalance{Amount: *balance.Amount, Currency: balance.Currency}
	}
	report.Access = v1.CheckState_CHECK_STATE_AVAILABLE
	report.Permissions = []*v1.PermissionCheck{permission}
	report.Features = []*v1.FeatureCheck{
		{Capability: v1.Capability_CAPABILITY_SMS_SEND, Availability: v1.CheckState_CHECK_STATE_UNKNOWN},
		{Capability: v1.Capability_CAPABILITY_WHATSAPP_SEND, Availability: v1.CheckState_CHECK_STATE_UNKNOWN},
	}
	return report, nil
}
