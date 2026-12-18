package ses

import (
	"context"
	"errors"
	"math"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/aws/aws-sdk-go-v2/service/sesv2/types"
	"github.com/aws/smithy-go"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	client := a.clientFor(req.GetCredentials())
	if client == nil || req.GetProviderId() != ID || req.GetSettingsVersion() != 1 {
		return checkFailure(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS), nil
	}
	result := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE}
	switch inspect := req.GetEmailInspection().(type) {
	case *v1.CheckConnectionRequest_ConfigurationSet:
		_, err := client.GetConfigurationSet(ctx, &sesv2.GetConfigurationSetInput{ConfigurationSetName: new(inspect.ConfigurationSet)})
		if _, missing := errors.AsType[*types.NotFoundException](err); missing {
			result.ConfigurationSetExists = new(false)
		} else if err != nil {
			return checkError(err), nil
		} else {
			result.ConfigurationSetExists = new(true)
		}
	case *v1.CheckConnectionRequest_EmailDomain:
		out, err := client.GetEmailIdentity(ctx, &sesv2.GetEmailIdentityInput{EmailIdentity: new(inspect.EmailDomain)})
		if err != nil {
			return checkError(err), nil
		}
		result.MailFrom = &v1.MailFromCheck{
			Region: req.GetCredentials()["region"], VerifiedForSending: out.VerifiedForSendingStatus,
		}
		if attr := out.MailFromAttributes; attr != nil {
			result.MailFrom.Domain = aws.ToString(attr.MailFromDomain)
			result.MailFrom.Status = string(attr.MailFromDomainStatus)
			result.MailFrom.MxFailureBehavior = string(attr.BehaviorOnMxFailure)
		}
	default:
		out, err := client.GetAccount(ctx, &sesv2.GetAccountInput{})
		if err != nil {
			return checkError(err), nil
		}
		result.SendQuota = &v1.SendQuota{
			Enforcement: aws.ToString(out.EnforcementStatus),
			Sandbox:     req.GetCredentials()["endpoint"] == "" && !out.ProductionAccessEnabled,
		}
		if quota := out.SendQuota; quota != nil {
			result.SendQuota.PerSecond = limit(quota.MaxSendRate)
			result.SendQuota.PerDay = limit(quota.Max24HourSend)
		}
		sending := v1.CheckState_CHECK_STATE_AVAILABLE
		if !out.SendingEnabled || result.SendQuota.Enforcement == "SHUTDOWN" {
			sending = v1.CheckState_CHECK_STATE_UNAVAILABLE
		}
		result.Features = []*v1.FeatureCheck{{Capability: v1.Capability_CAPABILITY_EMAIL_SEND, Availability: sending}}
	}
	return result, nil
}

func limit(value float64) *int64 {
	if value <= 0 || math.IsNaN(value) || value >= math.MaxInt64 {
		return nil
	}
	return new(max(1, int64(value)))
}

func checkError(err error) *v1.CheckConnectionResponse {
	if api, ok := errors.AsType[smithy.APIError](err); ok {
		switch {
		case invalidCredentials(api.ErrorCode()):
			return checkFailure(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS)
		case api.ErrorCode() == "AccessDeniedException" || api.ErrorCode() == "AccessDenied":
			return checkFailure(v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED)
		}
	}
	return checkFailure(v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE)
}

func checkFailure(issue v1.CheckIssue) *v1.CheckConnectionResponse {
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issue}
}
