package postgres

import (
	"context"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/jackc/pgx/v5"
)

// CheckConnection signs in and names the database. Which table to read is a setting of the import.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	to, ok := a.accountOf(req.GetCredentials())
	if !ok {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED}, nil
	}
	if err := a.read(ctx, to, func(context.Context, pgx.Tx) error { return nil }); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		access, issue := v1.CheckState_CHECK_STATE_UNAVAILABLE, issueOf(err)
		if issue == v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE {
			access = v1.CheckState_CHECK_STATE_UNKNOWN
		}
		return &v1.CheckConnectionResponse{Access: access, Issue: issue}, nil
	}
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: to.id()}, nil
}
