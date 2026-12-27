package vonage

import (
	"context"
	"encoding/json"
	"io"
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
	key, secret := input.GetCredentials()["apiKey"], input.GetCredentials()["apiSecret"]
	if key == "" || secret == "" {
		report.Access = integrationv1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = &integrationv1.Issue{Kind: integrationv1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
		return report, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, accountBalanceEndpoint, nil)
	if err != nil {
		return report, err
	}
	req.SetBasicAuth(key, secret)
	req.Header.Set("Accept", "application/json")
	res, err := a.client.Do(req)
	if err != nil {
		return report, ctx.Err()
	}
	defer func() {
		// The body is read-only; a failed Close loses nothing.
		_ = res.Body.Close()
	}()

	switch res.StatusCode {
	case http.StatusUnauthorized:
		report.Access = integrationv1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = &integrationv1.Issue{Kind: integrationv1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	case http.StatusForbidden:
		report.Issue = &integrationv1.Issue{Kind: integrationv1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
		report.Permissions = balancePermission(integrationv1.CheckState_CHECK_STATE_UNAVAILABLE)
	case http.StatusTooManyRequests:
		report.Issue = &integrationv1.Issue{Kind: integrationv1.IssueKind_ISSUE_KIND_THROTTLED}
	case http.StatusOK:
		// Require a complete bounded payload with the documented balance field.
		const maxResponseBytes = 16 << 10
		raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
		var balance struct {
			Value *float64 `json:"value"`
		}
		if err == nil && len(raw) <= maxResponseBytes && json.Unmarshal(raw, &balance) == nil && balance.Value != nil {
			report.Access = integrationv1.CheckState_CHECK_STATE_AVAILABLE
			report.Issue = nil
			report.Permissions = balancePermission(integrationv1.CheckState_CHECK_STATE_AVAILABLE)
			report.AccountBalance = &integrationv1.AccountBalance{Amount: *balance.Value, Currency: "EUR"}
		}
	}
	return report, ctx.Err()
}

func balancePermission(state integrationv1.CheckState) []*integrationv1.PermissionCheck {
	return []*integrationv1.PermissionCheck{{
		Permission:   integrationv1.Permission_PERMISSION_ACCOUNT_BALANCE_READ,
		Availability: state,
	}}
}
