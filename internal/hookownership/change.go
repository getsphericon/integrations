// Package hookownership decides whether an adapter may change a callback.
package hookownership

import v1 "github.com/getsphericon/integrations/gen/integration/v1"

// WithoutWrite returns the result when the current callback requires no write or
// cannot be changed. A nil result lets the adapter perform the requested write.
func WithoutWrite(req *v1.ConfigureHookRequest, current string, heldElsewhere bool) *v1.ConfigureHookResponse {
	if heldElsewhere {
		return &v1.ConfigureHookResponse{HeldElsewhere: true}
	}
	switch req.GetAction() {
	case v1.HookAction_HOOK_ACTION_REGISTER:
		switch {
		case current == req.GetUrl():
			return &v1.ConfigureHookResponse{Registered: true}
		case current != "" && current != req.GetPreviousUrl():
			return &v1.ConfigureHookResponse{HeldElsewhere: true}
		}
	case v1.HookAction_HOOK_ACTION_RELEASE:
		if current != req.GetUrl() {
			return &v1.ConfigureHookResponse{HeldElsewhere: current != ""}
		}
	default:
		return &v1.ConfigureHookResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}
	}
	return nil
}
