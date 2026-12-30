package ses

import (
	"context"
	"errors"
	"math"
	"net/http"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/aws/aws-sdk-go-v2/service/sesv2/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
)

func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	client := a.clientFor(req.GetAccount().GetCredentials().GetValues())
	if client == nil || req.GetAccount().GetProviderId() != ID || req.GetAccount().GetSettingsVersion() != 1 {
		return checkFailure(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	// A set endpoint means an SES-compatible service, which may lack calls and records of Amazon SES.
	compatible := req.GetAccount().GetCredentials().GetValues()["endpoint"] != ""
	result := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE}
	switch domain := req.GetEmailDomain(); {
	case domain != "":
		out, err := client.GetEmailIdentity(ctx, &sesv2.GetEmailIdentityInput{EmailIdentity: new(domain)})
		if err != nil {
			return checkError(err), nil
		}
		region := req.GetAccount().GetCredentials().GetValues()["region"]
		if compatible {
			region = ""
		}
		result.MailFrom = mailFrom(region, out.MailFromAttributes)
	case req.GetUseSettings()["configurationSet"] != "":
		// A sender's setting is inspected alone: it needs its own permission, and an
		// SES-compatible service may answer it without the account calls.
		_, err := client.GetConfigurationSet(ctx, &sesv2.GetConfigurationSetInput{ConfigurationSetName: new(req.GetUseSettings()["configurationSet"])})
		if _, missing := errors.AsType[*types.NotFoundException](err); missing {
			result.Warnings = append(result.Warnings, &v1.CheckWarning{
				Code: v1.CheckWarningCode_CHECK_WARNING_CODE_SETTING_NOT_FOUND, Property: "configurationSet",
			})
		} else if err != nil {
			return checkError(err), nil
		}
	default:
		out, err := client.GetAccount(ctx, &sesv2.GetAccountInput{})
		// The service has no account call: its quota and whether it may send stay unsaid.
		if _, missing := errors.AsType[*types.NotFoundException](err); missing && compatible {
			return result, nil
		}
		if err != nil {
			return checkError(err), nil
		}
		// Amazon names the quota of every account.
		if out.SendQuota == nil && !compatible {
			return checkFailure(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}), nil
		}
		result.SendQuota = &v1.SendQuota{
			Enforcement: aws.ToString(out.EnforcementStatus),
			Sandbox:     !compatible && !out.ProductionAccessEnabled,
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

// mailFrom recommends the records of Amazon SES in amazonRegion, and none without one.
func mailFrom(amazonRegion string, attributes *types.MailFromAttributes) *v1.MailFromCheck {
	report := &v1.MailFromCheck{}
	if amazonRegion != "" {
		report.MxTarget = "feedback-smtp." + amazonRegion + ".amazonses.com"
		report.MxPreference = 10
		report.SpfInclude = "amazonses.com"
		report.RecommendedTxt = "v=spf1 include:amazonses.com ~all"
	}
	if attributes != nil && aws.ToString(attributes.MailFromDomain) != "" {
		report.Domain = aws.ToString(attributes.MailFromDomain)
		report.Status = mailFromStatuses[attributes.MailFromDomainStatus]
		report.MxFailureBehavior = mxFailureBehaviors[attributes.BehaviorOnMxFailure]
	}
	return report
}

var mailFromStatuses = map[types.MailFromDomainStatus]v1.MailFromStatus{
	types.MailFromDomainStatusPending:          v1.MailFromStatus_MAIL_FROM_STATUS_PENDING,
	types.MailFromDomainStatusSuccess:          v1.MailFromStatus_MAIL_FROM_STATUS_SUCCESS,
	types.MailFromDomainStatusFailed:           v1.MailFromStatus_MAIL_FROM_STATUS_FAILED,
	types.MailFromDomainStatusTemporaryFailure: v1.MailFromStatus_MAIL_FROM_STATUS_TEMPORARY_FAILURE,
}

var mxFailureBehaviors = map[types.BehaviorOnMxFailure]v1.MxFailureBehavior{
	types.BehaviorOnMxFailureUseDefaultValue: v1.MxFailureBehavior_MX_FAILURE_BEHAVIOR_FALL_BACK,
	types.BehaviorOnMxFailureRejectMessage:   v1.MxFailureBehavior_MX_FAILURE_BEHAVIOR_REJECT,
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
			return checkFailure(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
		case api.ErrorCode() == "AccessDeniedException" || api.ErrorCode() == "AccessDenied":
			return checkFailure(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED})
		}
	}
	response, answered := errors.AsType[*smithyhttp.ResponseError](err)
	if throttles.IsErrorThrottle(err) == aws.TrueTernary || answered && response.HTTPStatusCode() == http.StatusTooManyRequests {
		issue := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
		if answered {
			issue.RetryAfter = exchange.RetryAfter(response.Response.Header)
		}
		return checkFailure(issue)
	}
	return checkFailure(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE})
}

func checkFailure(issue *v1.Issue) *v1.CheckConnectionResponse {
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issue}
}
