package smsru

import (
	"context"
	"net/http"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection reads the balance, which takes the key and creates no message.
func (a *Provider) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	report := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN}
	key := req.GetCredentials()["apiId"]
	if !apiID.MatchString(key) {
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
		return report, nil
	}
	var balance struct {
		verdict
		Balance *float64 `json:"balance"`
	}
	status, err := a.call(ctx, key, "/my/balance", nil, &balance)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	kind := httpFailure(status)
	if err == nil && balance.refused() {
		kind = sendFailure(balance.Code)
	}
	switch {
	case kind == v1.FailureKind_FAILURE_KIND_AUTHENTICATION:
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	case kind == v1.FailureKind_FAILURE_KIND_PERMISSION:
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
	case status == http.StatusTooManyRequests, kind == v1.FailureKind_FAILURE_KIND_THROTTLED:
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
	case err != nil || balance.Status != "OK" || balance.Balance == nil:
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	default:
		report.Access = v1.CheckState_CHECK_STATE_AVAILABLE
		// SMS.ru keeps balances in roubles.
		report.AccountBalance = &v1.AccountBalance{Amount: *balance.Balance, Currency: "RUB"}
		report.Features = []*v1.FeatureCheck{{
			Capability:   v1.Capability_CAPABILITY_SMS_SEND,
			Availability: v1.CheckState_CHECK_STATE_UNKNOWN,
		}}
	}
	return report, nil
}
