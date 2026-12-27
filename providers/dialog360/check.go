package dialog360

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection reads the health of the number the API key selects, without sending anything.
// https://docs.360dialog.com/docs/messaging-api/api-reference/health
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	if req.GetProviderId() != ID || req.GetSettingsVersion() != 1 {
		return &v1.CheckConnectionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	unavailable := func(issue *v1.Issue) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}
	}
	unknown := func(issue *v1.Issue) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issue}
	}
	acct, ok := accountOf(req.GetCredentials())
	if !ok {
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	status, body, err := a.call(ctx, acct.key, http.MethodGet, "health_status?fields=display_phone_number", nil)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if status >= 400 && status < 500 {
		switch f, _ := refusalOf(status, body); f.Kind {
		case v1.FailureKind_FAILURE_KIND_AUTHENTICATION:
			return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
		case v1.FailureKind_FAILURE_KIND_PERMISSION:
			return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}), nil
		case v1.FailureKind_FAILURE_KIND_THROTTLED:
			return unknown(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}), nil
		}
	}
	var number struct {
		ID      string `json:"id"`
		Display string `json:"display_phone_number"`
		Health  struct {
			CanSend string `json:"can_send_message"`
		} `json:"health_status"`
	}
	if status != http.StatusOK || err != nil || json.Unmarshal(body, &number) != nil || !phoneNumberID.MatchString(number.ID) {
		return unknown(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}), nil
	}
	// The key is of another number than the typed one, so it is the wrong key for this account. An
	// answer without the number proves nothing against the key, which it has just shown to work.
	if shown := digits(number.Display); shown != "" && shown != digits(acct.phoneNumber) {
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	feature := &v1.FeatureCheck{Capability: v1.Capability_CAPABILITY_WHATSAPP_SEND}
	switch number.Health.CanSend {
	case "AVAILABLE", "LIMITED":
		feature.Availability = v1.CheckState_CHECK_STATE_AVAILABLE
	case "BLOCKED":
		feature.Availability = v1.CheckState_CHECK_STATE_UNAVAILABLE
		feature.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	default:
		feature.Availability = v1.CheckState_CHECK_STATE_UNKNOWN
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: number.ID, Features: []*v1.FeatureCheck{feature},
	}, nil
}

// digits drops the plus, spaces and dashes that a displayed number is written with.
func digits(number string) string {
	return strings.Map(func(r rune) rune {
		if r < '0' || r > '9' {
			return -1
		}
		return r
	}, number)
}
