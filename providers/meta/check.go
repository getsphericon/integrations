package meta

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
	if req.GetProviderId() != ID || req.GetSettingsVersion() != settingsVersion {
		return &v1.CheckConnectionResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	token := req.GetCredentials()["accessToken"]
	if token == "" {
		return noAccess(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS), nil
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
		report := unknownAccess(v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED)
		report.Features = []*v1.FeatureCheck{sendUnavailable(v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED)}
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
	if number.ThroughputLevel == throughputHigh {
		feature.SendQuota.PerSecond = new(int64(upgradedThroughput))
	}
	if number.Status != whatsapp.NumberConnected {
		feature.Availability = v1.CheckState_CHECK_STATE_UNAVAILABLE
		feature.Issue = v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	}
	report := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, Features: []*v1.FeatureCheck{feature}}
	// The messaging limit is the business portfolio's, shared by its numbers. An unlimited or
	// unknown tier has no number.
	if recipients, ok := number.MessagingLimit.Recipients(); ok {
		report.SendQuota = &v1.SendQuota{PerDay: new(int64(recipients))}
	}
	return report
}

// checkToken reads the user the token was issued to. The client library has no call that needs no
// object id, so this one request is made here.
func (a *Adapter) checkToken(ctx context.Context, token string) *v1.CheckConnectionResponse {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.meURL, nil)
	if err != nil {
		return unknownAccess(v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := a.meClient.Do(req)
	if err != nil {
		return unknownAccess(v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusTooManyRequests {
		return unknownAccess(v1.CheckIssue_CHECK_ISSUE_THROTTLED)
	}
	var answer struct {
		ID    string `json:"id"`
		Error struct {
			Code *int `json:"code"`
		} `json:"error"`
	}
	decoded := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&answer) == nil
	switch {
	case decoded && resp.StatusCode == http.StatusOK && answer.ID != "":
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE}
	case decoded && answer.Error.Code != nil:
		return checkFailure(&whatsapp.APIError{Status: resp.StatusCode, Code: *answer.Error.Code}, false)
	default:
		return unknownAccess(v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE)
	}
}

// checkFailure reads the failure of a check's request. ofSender says the request named a number.
func checkFailure(err error, ofSender bool) *v1.CheckConnectionResponse {
	var unusable *whatsapp.ResponseError
	if errors.As(err, &unusable) && unusable.Status == http.StatusTooManyRequests {
		return unknownAccess(v1.CheckIssue_CHECK_ISSUE_THROTTLED)
	}
	var refused *whatsapp.APIError
	if !errors.As(err, &refused) || refused.Status < 400 || refused.Status >= 500 {
		return unknownAccess(v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE)
	}
	failure, _ := whatsappcloud.Classify(refused.Code)
	switch {
	case failure.Diagnostic == v1.Diagnostic_DIAGNOSTIC_THROTTLED || refused.Status == http.StatusTooManyRequests:
		return unknownAccess(v1.CheckIssue_CHECK_ISSUE_THROTTLED)
	case failure.Diagnostic == v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED:
		return noAccess(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS)
	case failure.Diagnostic == v1.Diagnostic_DIAGNOSTIC_FORBIDDEN:
		return noAccess(v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED)
	case !ofSender:
		return unknownAccess(v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE)
	}
	// Meta accepted the token and refuses this number. It answers an unknown id with code 100.
	issue := v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	if failure.Diagnostic == v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED {
		issue = v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, Features: []*v1.FeatureCheck{sendUnavailable(issue)},
	}
}

func noAccess(issue v1.CheckIssue) *v1.CheckConnectionResponse {
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}
}

func unknownAccess(issue v1.CheckIssue) *v1.CheckConnectionResponse {
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issue}
}

func sendUnavailable(issue v1.CheckIssue) *v1.FeatureCheck {
	return &v1.FeatureCheck{
		Capability: v1.Capability_CAPABILITY_WHATSAPP_SEND, Availability: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue,
	}
}
