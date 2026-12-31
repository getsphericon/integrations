package smtp

import (
	"context"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection negotiates the same SMTP session as SendEmail, without submitting a message.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	credentials, ok := a.relay(req.GetAccount().GetProviderId(), req.GetAccount().GetSettingsVersion(), req.GetAccount().GetCredentials().GetValues())
	if !ok {
		return &v1.CheckConnectionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, closeConn, err := a.dial(ctx, credentials)
	if err != nil {
		report := classify(err, v1.Diagnostic_DIAGNOSTIC_SENDER_CONFIGURATION)
		issue := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
		switch report.GetResult().GetFailureKind() {
		case v1.FailureKind_FAILURE_KIND_AUTHENTICATION:
			issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
		case v1.FailureKind_FAILURE_KIND_PERMISSION:
			issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
		case v1.FailureKind_FAILURE_KIND_VALIDATION:
			issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
		case v1.FailureKind_FAILURE_KIND_THROTTLED:
			issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
		}
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issue}, nil
	}
	defer closeConn()
	_ = conn.Quit()
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE,
		Features: []*v1.FeatureCheck{{
			Capability: v1.Capability_CAPABILITY_EMAIL_SEND, Availability: v1.CheckState_CHECK_STATE_AVAILABLE,
		}},
	}, nil
}
