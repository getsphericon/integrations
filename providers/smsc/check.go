package smsc

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

var currency = regexp.MustCompile(`^[A-Z]{3}$`)

// CheckConnection reads the balance, which takes the key and creates no message. It cannot tell
// whether the account is in test mode: SMSC has no method that says so.
func (a *Provider) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	report := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN}
	key := req.GetCredentials()["apiKey"]
	if !apiKey.MatchString(key) {
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
		return report, nil
	}
	var balance struct {
		Balance  text   `json:"balance"`
		Currency string `json:"currency"`
		Error    string `json:"error"`
		Code     int    `json:"error_code"`
	}
	status, err := a.call(ctx, key, "/sys/balance.php", url.Values{"cur": {"1"}}, &balance)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	amount, parseErr := strconv.ParseFloat(string(balance.Balance), 64)
	switch {
	case status == http.StatusUnauthorized, err == nil && balance.Code == 2:
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	case status == http.StatusForbidden:
		report.Access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
	case status == http.StatusTooManyRequests, err == nil && (balance.Code == 4 || balance.Code == 9):
		report.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
	case err != nil || balance.Code != 0 || balance.Error != "" || parseErr != nil:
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
