package awssms

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/pinpointsmsvoicev2"
	"github.com/aws/aws-sdk-go-v2/service/pinpointsmsvoicev2/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
)

var accountID = regexp.MustCompile(`^[0-9]{12}$`)

// CheckConnection asks STS whose the key is, which needs no permission, and the SMS service
// whether the account is in the sandbox. It sends nothing.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	region, provider, ok := options(req.GetAccount().GetCredentials().GetValues())
	if !ok || req.GetAccount().GetSettingsVersion() != 1 {
		return checkFailure(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	identity, err := sts.New(sts.Options{Region: region, Credentials: provider, HTTPClient: a.client, Retryer: aws.NopRetryer{}}).
		GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return checkError(err), nil
	}
	if !accountID.MatchString(aws.ToString(identity.Account)) {
		return checkFailure(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}), nil
	}
	report := &v1.CheckConnectionResponse{
		Access:    v1.CheckState_CHECK_STATE_AVAILABLE,
		AccountId: aws.ToString(identity.Account),
		Features: []*v1.FeatureCheck{{
			Capability: v1.Capability_CAPABILITY_SMS_SEND, Availability: v1.CheckState_CHECK_STATE_UNKNOWN,
		}},
	}
	attributes, err := a.smsClient(region, provider).DescribeAccountAttributes(ctx, &pinpointsmsvoicev2.DescribeAccountAttributesInput{})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// A key without the permission still sends: the sandbox just stays unsaid.
	if accessDenied(err) {
		return report, nil
	}
	if err != nil {
		return checkError(err), nil
	}
	for _, attribute := range attributes.AccountAttributes {
		if attribute.Name == types.AccountAttributeNameAccountTier {
			// AWS documents the attribute and not its values.
			report.SendQuota = &v1.SendQuota{Sandbox: strings.EqualFold(aws.ToString(attribute.Value), "sandbox")}
		}
	}
	return report, nil
}

func checkError(err error) *v1.CheckConnectionResponse {
	switch {
	case invalidCredentials(err):
		return checkFailure(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
	case accessDenied(err):
		return checkFailure(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED})
	case throttled(err):
		issue := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
		if response, ok := errors.AsType[*smithyhttp.ResponseError](err); ok {
			issue.RetryAfter = exchange.RetryAfter(response.Response.Header)
		}
		return checkFailure(issue)
	}
	return checkFailure(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE})
}

// checkFailure says access is unavailable only when asking again would not change the answer.
func checkFailure(issue *v1.Issue) *v1.CheckConnectionResponse {
	access := v1.CheckState_CHECK_STATE_UNKNOWN
	if issue.GetKind() == v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || issue.GetKind() == v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
		access = v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
	return &v1.CheckConnectionResponse{Access: access, Issue: issue}
}
