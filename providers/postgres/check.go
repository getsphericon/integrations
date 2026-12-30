package postgres

import (
	"context"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/jackc/pgx/v5"
)

// CheckConnection signs in and names the database. Which table to read is a setting of the import. A feed is checked
// only when the request names one: a Data source needs none of its rights.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	to, ok := a.accountOf(req.GetAccount().GetCredentials().GetValues())
	if !ok {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}}, nil
	}
	if err := a.read(ctx, to, func(context.Context, pgx.Tx) error { return nil }); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		access, issue := v1.CheckState_CHECK_STATE_UNAVAILABLE, issueOf(err)
		if issue.GetKind() == v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
			access = v1.CheckState_CHECK_STATE_UNKNOWN
		}
		return &v1.CheckConnectionResponse{Access: access, Issue: issue}, nil
	}
	response := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: to.id()}
	if feed := req.GetWarehouseFeed(); feed != "" {
		response.Features = []*v1.FeatureCheck{a.checkFeed(ctx, to, feed)}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return response, nil
}
