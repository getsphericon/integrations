package meta

import (
	"context"
	"encoding/json"
	"net/http"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection reads the sending number's status without sending anything.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	if req.GetProviderId() != ID || req.GetSettingsVersion() != 1 {
		return &v1.CheckConnectionResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	unavailable := func(issue v1.CheckIssue) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}
	}
	acct, ok := accountOf(req.GetCredentials())
	if !ok {
		return unavailable(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS), nil
	}
	status, body, err := a.call(ctx, acct, http.MethodGet, a.base+"/"+acct.phoneNumberID+"?fields=status", nil)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	switch {
	case status >= 200 && status < 300 && err == nil:
	case status >= 400 && status < 500:
		code, _ := errorCode(body)
		switch {
		case status == http.StatusTooManyRequests || code == 130429:
			return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: v1.CheckIssue_CHECK_ISSUE_THROTTLED}, nil
		case status == http.StatusUnauthorized || code == 190 || code == 0:
			return unavailable(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS), nil
		case status == http.StatusForbidden || code == 10 || code == 200:
			return unavailable(v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED), nil
		default:
			// Meta refuses an unknown phone number ID with code 100.
			return unavailable(v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED), nil
		}
	default:
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE}, nil
	}
	var number struct {
		Status string `json:"status"`
	}
	if json.Unmarshal(body, &number) != nil {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE}, nil
	}
	feature := &v1.FeatureCheck{Capability: v1.Capability_CAPABILITY_WHATSAPP_SEND, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
	if number.Status != "CONNECTED" {
		feature.Availability = v1.CheckState_CHECK_STATE_UNAVAILABLE
		feature.Issue = v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	}
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, Features: []*v1.FeatureCheck{feature}}, nil
}
