package vonage

import (
	"context"
	"net/http"

	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const accountBalanceEndpoint = "https://rest.nexmo.com/account/get-balance"

// CheckConnection uses the Account API's balance read to confirm authorization.
// The Messages API does not report SMS send readiness through this operation.
func (a *Adapter) CheckConnection(ctx context.Context, input *integrationv1.CheckConnectionRequest) (*integrationv1.CheckConnectionResponse, error) {
	report := &integrationv1.CheckConnectionResponse{
		Access: integrationv1.CheckState_CHECK_STATE_UNKNOWN,
		Issue:  &integrationv1.Issue{Kind: integrationv1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		Features: []*integrationv1.FeatureCheck{{
			Capability:   integrationv1.Capability_CAPABILITY_SMS_SEND,
			Availability: integrationv1.CheckState_CHECK_STATE_UNKNOWN,
		}},
	}
	credentials := input.GetAccount().GetCredentials().GetValues()
	key, secret := credentials["apiKey"], credentials["apiSecret"]
	if key == "" || secret == "" {
		report.Access = integrationv1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = &integrationv1.Issue{Kind: integrationv1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
		return report, nil
	}
	var balance struct {
		Value *float64 `json:"value"`
	}
	answer, err := a.call(ctx, key, secret, http.MethodGet, accountBalanceEndpoint, nil, &balance)
	if err != nil {
		return nil, err
	}
	switch {
	case answer.Issue != nil:
		report.Issue = answer.Issue
		switch answer.Issue.GetKind() {
		case integrationv1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS:
			report.Access = integrationv1.CheckState_CHECK_STATE_UNAVAILABLE
		// A key that may not read the balance may still send.
		case integrationv1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
			report.Permissions = balancePermission(integrationv1.CheckState_CHECK_STATE_UNAVAILABLE)
		}
	case balance.Value != nil:
		report.Access = integrationv1.CheckState_CHECK_STATE_AVAILABLE
		report.Issue = nil
		report.Permissions = balancePermission(integrationv1.CheckState_CHECK_STATE_AVAILABLE)
		report.AccountBalance = &integrationv1.AccountBalance{Amount: *balance.Value, Currency: "EUR"}
	}
	return report, nil
}

func balancePermission(state integrationv1.CheckState) []*integrationv1.PermissionCheck {
	return []*integrationv1.PermissionCheck{{
		Permission:   integrationv1.Permission_PERMISSION_ACCOUNT_BALANCE_READ,
		Availability: state,
	}}
}
