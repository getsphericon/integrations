package twilio

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

var numberSID = regexp.MustCompile(`^PN[0-9a-fA-F]{32}$`)

func (a *Adapter) ConfigureHook(ctx context.Context, req *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error) {
	current, endpoint, kind := a.inspectHook(ctx, req.GetSettingsVersion(), req.GetCredentials(), req.GetSettings())
	if current.GetIssue() != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ConfigureHookResponse{Issue: current.GetIssue(), ErrorCode: current.GetErrorCode()}, nil
	}
	if current.GetHeldElsewhere() {
		return &v1.ConfigureHookResponse{HeldElsewhere: true}, nil
	}
	hook := req.GetUrl()
	switch req.GetAction() {
	case v1.HookAction_HOOK_ACTION_REGISTER:
		if current.GetUrl() == hook {
			return &v1.ConfigureHookResponse{Registered: true}, nil
		}
		if current.GetUrl() != "" && current.GetUrl() != req.GetPreviousUrl() {
			return &v1.ConfigureHookResponse{HeldElsewhere: true}, nil
		}
	case v1.HookAction_HOOK_ACTION_RELEASE:
		if current.GetUrl() != hook {
			return &v1.ConfigureHookResponse{HeldElsewhere: current.GetUrl() != ""}, nil
		}
		hook = ""
	default:
		return &v1.ConfigureHookResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	data := url.Values{"SmsUrl": {hook}, "SmsMethod": {http.MethodPost}}
	if kind == SenderService {
		data = url.Values{
			"InboundRequestUrl": {hook}, "InboundMethod": {http.MethodPost},
			"StatusCallback": {hook}, "UseInboundWebhookOnNumber": {"false"},
		}
	}
	credentials, _ := auth(req.GetCredentials())
	var result struct {
		SID string `json:"sid"`
	}
	status, code, err := a.callCode(ctx, credentials, http.MethodPost, endpoint, data, &result)
	if status == http.StatusForbidden && hook != "" {
		return &v1.ConfigureHookResponse{}, nil
	}
	issue := setupIssue(status, err)
	return &v1.ConfigureHookResponse{Registered: hook != "" && issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, Issue: issue, ErrorCode: issueCode(issue, code)}, nil
}

func (a *Adapter) InspectHook(ctx context.Context, req *v1.InspectHookRequest) (*v1.InspectHookResponse, error) {
	result, _, _ := a.inspectHook(ctx, req.GetSettingsVersion(), req.GetCredentials(), req.GetSettings())
	return result, nil
}

func (a *Adapter) inspectHook(ctx context.Context, version uint32, settings, values map[string]string) (*v1.InspectHookResponse, string, Sender) {
	reply := func(issue v1.CheckIssue, code int32) (*v1.InspectHookResponse, string, Sender) {
		return &v1.InspectHookResponse{Issue: issue, ErrorCode: issueCode(issue, code)}, "", ""
	}
	credentials, ok := auth(settings)
	if !ok {
		return reply(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, 0)
	}
	from, kind := values["from"], Sender(values["senderKind"])
	if version != 1 || kind == "" || SenderKind(from) != kind {
		return reply(v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, 0)
	}
	switch kind {
	case SenderAlphanumeric:
		return reply(v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED, 0)
	case SenderService:
		endpoint := a.messaging + "/v1/Services/" + from
		var svc service
		status, code, err := a.callCode(ctx, credentials, http.MethodGet, endpoint, nil, &svc)
		if issue := setupIssue(status, err); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return reply(issue, code)
		}
		if svc.SID != from {
			return reply(v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, 0)
		}
		held := svc.UseInboundWebhookOnNumber || svc.FallbackURL != "" ||
			(svc.StatusCallback != "" && svc.StatusCallback != svc.InboundRequestURL) ||
			(svc.InboundMethod != "" && !strings.EqualFold(svc.InboundMethod, http.MethodPost))
		return &v1.InspectHookResponse{Url: svc.InboundRequestURL, HeldElsewhere: held}, endpoint, kind
	}
	base := a.accountURL(credentials.account) + "/IncomingPhoneNumbers"
	query := url.Values{"PageSize": {"1"}}
	if kind == SenderNumber {
		query = url.Values{"PageSize": {"20"}, "PhoneNumber": {from}}
	}
	var page struct {
		Numbers []number `json:"incoming_phone_numbers"`
	}
	status, code, err := a.callCode(ctx, credentials, http.MethodGet, base+".json?"+query.Encode(), nil, &page)
	if issue := setupIssue(status, err); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return reply(issue, code)
	}
	for _, item := range page.Numbers {
		if item.PhoneNumber != from || !numberSID.MatchString(item.SID) {
			continue
		}
		held := item.SMSApplicationSID != "" || item.SMSFallbackURL != "" ||
			(item.SMSURL != "" && !strings.EqualFold(item.SMSMethod, http.MethodPost))
		if !held {
			var issue v1.CheckIssue
			var code int32
			if held, issue, code = a.inMessagingService(ctx, credentials, item.SID); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
				return reply(issue, code)
			}
		}
		return &v1.InspectHookResponse{Url: item.SMSURL, HeldElsewhere: held}, base + "/" + item.SID + ".json", kind
	}
	return reply(v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, 0)
}

// inMessagingService reports whether a Messaging Service answers the number's inbound messages
// instead of the number's own webhook. A listing it cannot read in full counts as held.
func (a *Adapter) inMessagingService(ctx context.Context, auth authorization, numberSID string) (bool, v1.CheckIssue, int32) {
	const pageSize = "1000"
	var services struct {
		Services []service `json:"services"`
		Meta     struct {
			Next string `json:"next_page_url"`
		} `json:"meta"`
	}
	endpoint := a.messaging + "/v1/Services"
	status, code, err := a.callCode(ctx, auth, http.MethodGet, endpoint+"?PageSize="+pageSize, nil, &services)
	if issue := setupIssue(status, err); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return false, issue, code
	}
	held := services.Meta.Next != ""
	for _, svc := range services.Services {
		if !serviceSID.MatchString(svc.SID) {
			continue
		}
		var members struct {
			Numbers []struct {
				SID string `json:"sid"`
			} `json:"phone_numbers"`
			Meta struct {
				Next string `json:"next_page_url"`
			} `json:"meta"`
		}
		status, code, err := a.callCode(ctx, auth, http.MethodGet, endpoint+"/"+svc.SID+"/PhoneNumbers?PageSize="+pageSize, nil, &members)
		if issue := setupIssue(status, err); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return false, issue, code
		}
		if members.Meta.Next != "" && !svc.UseInboundWebhookOnNumber {
			held = true
		}
		for _, member := range members.Numbers {
			if member.SID == numberSID && !svc.UseInboundWebhookOnNumber {
				held = true
			}
		}
	}
	return held, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, 0
}

func setupIssue(status int, err error) v1.CheckIssue {
	if status == http.StatusNotFound {
		return v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	}
	return optionsStatus(status, err).GetIssue()
}

// issueCode keeps the error code Twilio gave only on an answer that is an issue.
func issueCode(issue v1.CheckIssue, code int32) int32 {
	if issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return 0
	}
	return code
}
