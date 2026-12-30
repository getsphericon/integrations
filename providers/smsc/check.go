package smsc

import (
	"context"
	"net/url"
	"regexp"
	"strconv"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

var currency = regexp.MustCompile(`^[A-Z]{3}$`)

// CheckConnection reads the balance, which takes the key and creates no message. It cannot tell
// whether the account is in test mode: SMSC has no method that says so.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	report := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN}
	key := req.GetAccount().GetCredentials().GetValues()["apiKey"]
	if !apiKey.MatchString(key) {
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
		return report, nil
	}
	var balance struct {
		Balance  text   `json:"balance"`
		Currency string `json:"currency"`
		Error    string `json:"error"`
	}
	answer, err := a.call(ctx, key, "/sys/balance.php", url.Values{"cur": {"1"}}, &balance)
	if err != nil {
		return nil, err
	}
	amount, parseErr := strconv.ParseFloat(string(balance.Balance), 64)
	switch {
	case answer.Issue != nil:
		report.Issue = answer.Issue
		switch report.Issue.GetKind() {
		case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
			report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		}
	case balance.Error != "" || parseErr != nil:
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	default:
		report.Access = v1.CheckState_CHECK_STATE_AVAILABLE
		// SMSC names the rouble by its old code.
		if balance.Currency == "RUR" {
			balance.Currency = "RUB"
		}
		if currency.MatchString(balance.Currency) {
			report.AccountBalance = &v1.AccountBalance{Amount: amount, Currency: balance.Currency}
		}
		report.Features = []*v1.FeatureCheck{{
			Capability:   v1.Capability_CAPABILITY_SMS_SEND,
			Availability: v1.CheckState_CHECK_STATE_UNKNOWN,
		}}
	}
	return report, nil
}
