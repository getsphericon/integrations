package meta

import (
	"context"
	"errors"
	"net/http"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/whatsappcloud"
	"github.com/getsphericon/sphericon/libs/whatsapp"
)

// The messages a second Meta documents for a business phone number.
// https://developers.facebook.com/docs/whatsapp/cloud-api/overview#throughput
const (
	defaultThroughput  = 80
	upgradedThroughput = 1000
)

// throughputHigh is the level of an upgraded number. Meta's reference lists no values of
// throughput.level and its examples show only STANDARD, so this name is not from it.
const throughputHigh = "HIGH"

// CheckConnection reads without sending anything. With a sender's settings it reports that number's
// state and limits, and without them it answers for the access token alone.
//
// A refusal of the token or its permissions is the account's: it takes access away. A refusal of the
// number, its WhatsApp Business account or its payment is the sender's: access stands and the
// feature is unavailable.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	if req.GetAccount().GetProviderId() != ID || req.GetAccount().GetSettingsVersion() != settingsVersion {
		return &v1.CheckConnectionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	token := req.GetAccount().GetCredentials().GetValues()["accessToken"]
	if token == "" {
		return noAccess(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	var report *v1.CheckConnectionResponse
	if len(req.GetUseSettings()) == 0 {
		report = a.checkToken(ctx, token)
	} else {
		report = a.checkSender(ctx, token, req.GetUseSettings())
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return report, nil
}

func (a *Adapter) checkSender(ctx context.Context, token string, settings map[string]string) *v1.CheckConnectionResponse {
	from, ok := senderOf(settings)
	if !ok {
		report := unknownAccess(nil)
		report.Features = []*v1.FeatureCheck{sendUnavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED})}
		return report
	}
	number, err := a.client.PhoneNumber(ctx, token, from.phoneNumberID)
	if err != nil {
		return checkFailure(err, true)
	}
	feature := &v1.FeatureCheck{
		Capability: v1.Capability_CAPABILITY_WHATSAPP_SEND, Availability: v1.CheckState_CHECK_STATE_AVAILABLE,
		SendQuota: &v1.SendQuota{PerSecond: new(int64(defaultThroughput))},
	}
	if number.DisplayPhoneNumber != "" {
		feature.UseSettings = map[string]string{"displayPhoneNumber": number.DisplayPhoneNumber}
	}
	if number.ThroughputLevel == throughputHigh {
		feature.SendQuota.PerSecond = new(int64(upgradedThroughput))
	}
	if number.Status != whatsapp.NumberConnected {
		feature.Availability = v1.CheckState_CHECK_STATE_UNAVAILABLE
		feature.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	}
	report := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, Features: []*v1.FeatureCheck{feature}}
	// The messaging limit is the business portfolio's, shared by its numbers. An unlimited or
	// unknown tier has no number.
	if recipients, ok := number.MessagingLimit.Recipients(); ok {
		report.SendQuota = &v1.SendQuota{PerDay: new(int64(recipients))}
	}
	return report
}

// checkToken reads the user the token was issued to, which needs no object id.
func (a *Adapter) checkToken(ctx context.Context, token string) *v1.CheckConnectionResponse {
	if _, err := a.client.TokenUser(ctx, token); err != nil {
		return checkFailure(err, false)
	}
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE}
}

// checkFailure reads the failure of a check's request. ofSender says the request named a number.
func checkFailure(err error, ofSender bool) *v1.CheckConnectionResponse {
	issue := issueOf(err)
	switch issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS:
		return noAccess(issue)
	case v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
		if failure, _ := whatsappcloud.Classify(int(issue.GetErrorCode())); failure.Diagnostic == v1.Diagnostic_DIAGNOSTIC_FORBIDDEN {
			return noAccess(issue)
		}
	case v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED:
	default:
		return unknownAccess(issue)
	}
	if !ofSender {
		return unknownAccess(issue)
	}
	// Meta accepted the token and refuses this number. It answers an unknown id with code 100.
	if issue.GetKind() == v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED {
		issue.Kind = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, Features: []*v1.FeatureCheck{sendUnavailable(issue)},
	}
}

// issueOf reads the client's error of a call that sends no message.
func issueOf(err error) *v1.Issue {
	var unusable *whatsapp.ResponseError
	if errors.As(err, &unusable) && unusable.Status == http.StatusTooManyRequests {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
	}
	var refused *whatsapp.APIError
	if !errors.As(err, &refused) {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
	issue := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, ErrorCode: int32(refused.Code)}
	failure, _ := whatsappcloud.Classify(refused.Code)
	switch {
	case refused.Status < 400 || refused.Status >= 500 || refused.Status == http.StatusRequestTimeout:
		issue.Kind = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	case failure.Diagnostic == v1.Diagnostic_DIAGNOSTIC_THROTTLED || refused.Status == http.StatusTooManyRequests:
		issue.Kind = v1.IssueKind_ISSUE_KIND_THROTTLED
	case failure.Diagnostic == v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED:
		issue.Kind = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
	case failure.Diagnostic == v1.Diagnostic_DIAGNOSTIC_FORBIDDEN || failure.Diagnostic == v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED:
		issue.Kind = v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
	}
	return issue
}

func noAccess(issue *v1.Issue) *v1.CheckConnectionResponse {
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}
}

func unknownAccess(issue *v1.Issue) *v1.CheckConnectionResponse {
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issue}
}

func sendUnavailable(issue *v1.Issue) *v1.FeatureCheck {
	return &v1.FeatureCheck{
		Capability: v1.Capability_CAPABILITY_WHATSAPP_SEND, Availability: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue,
	}
}
