package square

import (
	"context"
	"net/http"
	"net/url"
	"slices"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// merchant is the account id of the seller the token belongs to.
func (a *Adapter) merchant(ctx context.Context, s seller) (string, v1.CheckIssue, error) {
	var reply struct{ Merchant struct{ ID string } }
	_, issue, err := a.call(ctx, s, http.MethodGet, "/v2/merchants/me", nil, nil, &reply)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return "", issue, err
	}
	if reply.Merchant.ID == "" {
		return "", v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, nil
	}
	return s.prefix + reply.Merchant.ID, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// bound tells whether the token still belongs to the seller the Connection is bound to.
func (a *Adapter) bound(ctx context.Context, s seller, account string) (v1.CheckIssue, error) {
	merchant, issue, err := a.merchant(ctx, s)
	if err == nil && issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && merchant != account {
		issue = v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	}
	return issue, err
}

// locations are the ids of every location of the seller, inactive ones too, in the order of the ids.
func (a *Adapter) locations(ctx context.Context, s seller) ([]string, v1.CheckIssue, error) {
	var reply struct{ Locations []struct{ ID string } }
	_, issue, err := a.call(ctx, s, http.MethodGet, "/v2/locations", nil, nil, &reply)
	ids := make([]string, 0, len(reply.Locations))
	for _, location := range reply.Locations {
		if location.ID != "" {
			ids = append(ids, location.ID)
		}
	}
	slices.Sort(ids)
	return ids, issue, err
}

// CheckConnection names the seller by the merchant id, which stays the same when the access token is
// replaced, and reads the locations and one customer.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	failed := func(issue v1.CheckIssue, err error) (*v1.CheckConnectionResponse, error) {
		if err != nil {
			return nil, err
		}
		access := v1.CheckState_CHECK_STATE_UNKNOWN
		if issue == v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS || issue == v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED {
			access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		}
		return &v1.CheckConnectionResponse{Access: access, Issue: issue}, nil
	}
	s, ok := sellerOf(req.GetCredentials())
	if !ok {
		return failed(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil)
	}
	merchant, issue, err := a.merchant(ctx, s)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return failed(issue, err)
	}
	if _, issue, err = a.locations(ctx, s); err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return failed(issue, err)
	}
	if _, issue, err = a.call(ctx, s, http.MethodGet, "/v2/customers", url.Values{"limit": {"1"}}, nil, nil); err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return failed(issue, err)
	}
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: merchant}, nil
}
