package smsru

import (
	"context"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection reads the balance, which takes the key and creates no message.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	report := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN}
	key := req.GetAccount().GetCredentials().GetValues()["apiId"]
	if !apiID.MatchString(key) {
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
		return report, nil
	}
	var balance struct {
		verdict
		Balance *float64 `json:"balance"`
	}
	answer, err := a.call(ctx, key, "/my/balance", nil, &balance)
	if err != nil {
		return nil, err
	}
	switch {
	case answer.Issue != nil:
		report.Issue = answer.Issue
		switch report.Issue.GetKind() {
		case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
			report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		}
	case balance.Status != "OK" || balance.Balance == nil:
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
