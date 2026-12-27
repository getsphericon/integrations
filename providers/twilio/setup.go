package twilio

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/hookownership"
)

var numberSID = regexp.MustCompile(`^PN[0-9a-fA-F]{32}$`)

func (a *Adapter) ConfigureHook(ctx context.Context, req *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error) {
	current, endpoint, kind := a.inspectHook(ctx, req.GetSettingsVersion(), req.GetCredentials(), req.GetSettings())
	if current.GetIssue() != nil {
		return &v1.ConfigureHookResponse{Issue: current.GetIssue()}, nil
	}
	if result := hookownership.WithoutWrite(req, current.GetUrl(), current.GetHeldElsewhere()); result != nil {
		return result, nil
	}
	hook := req.GetUrl()
	if req.GetAction() == v1.HookAction_HOOK_ACTION_RELEASE {
		hook = ""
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
	issue := setupIssue(status, code, err)
	return &v1.ConfigureHookResponse{Registered: hook != "" && issue == nil, Issue: issue}, nil
}

func (a *Adapter) InspectHook(ctx context.Context, req *v1.InspectHookRequest) (*v1.InspectHookResponse, error) {
	result, _, _ := a.inspectHook(ctx, req.GetSettingsVersion(), req.GetCredentials(), req.GetSettings())
	return result, nil
}

func (a *Adapter) inspectHook(ctx context.Context, version uint32, settings, values map[string]string) (*v1.InspectHookResponse, string, Sender) {
	reply := func(issue *v1.Issue) (*v1.InspectHookResponse, string, Sender) {
		return &v1.InspectHookResponse{Issue: issue}, "", ""
	}
	credentials, ok := auth(settings)
	if !ok {
		return reply(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
	}
	from, kind := values["from"], Sender(values["senderKind"])
	if version != 1 || kind == "" || SenderKind(from) != kind {
		return reply(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED})
	}
	switch kind {
	case SenderAlphanumeric:
		return reply(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED})
	case SenderService:
		endpoint := a.messaging + "/v1/Services/" + from
		var svc service
		status, code, err := a.callCode(ctx, credentials, http.MethodGet, endpoint, nil, &svc)
		if issue := setupIssue(status, code, err); issue != nil {
			return reply(issue)
		}
		if svc.SID != from {
			return reply(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED})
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
	if issue := setupIssue(status, code, err); issue != nil {
		return reply(issue)
	}
	for _, item := range page.Numbers {
		if item.PhoneNumber != from || !numberSID.MatchString(item.SID) {
			continue
		}
		held := item.SMSApplicationSID != "" || item.SMSFallbackURL != "" ||
			(item.SMSURL != "" && !strings.EqualFold(item.SMSMethod, http.MethodPost))
		if !held {
			var issue *v1.Issue
			if held, issue = a.inMessagingService(ctx, credentials, item.SID); issue != nil {
				return reply(issue)
			}
		}
		return &v1.InspectHookResponse{Url: item.SMSURL, HeldElsewhere: held}, base + "/" + item.SID + ".json", kind
	}
	return reply(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED})
}

// inMessagingService reports whether a Messaging Service answers the number's inbound messages
// instead of the number's own webhook. A listing it cannot read in full counts as held.
func (a *Adapter) inMessagingService(ctx context.Context, auth authorization, numberSID string) (bool, *v1.Issue) {
	const pageSize = "1000"
	var services struct {
		Services []service `json:"services"`
		Meta     struct {
			Next string `json:"next_page_url"`
		} `json:"meta"`
	}
	endpoint := a.messaging + "/v1/Services"
	status, code, err := a.callCode(ctx, auth, http.MethodGet, endpoint+"?PageSize="+pageSize, nil, &services)
	if issue := setupIssue(status, code, err); issue != nil {
		return false, issue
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
		if issue := setupIssue(status, code, err); issue != nil {
			return false, issue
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
	return held, nil
}

// setupIssue keeps the error code Twilio gave, if any.
func setupIssue(status int, code int32, err error) *v1.Issue {
	issue := optionsStatus(status, err).GetIssue()
	if status == http.StatusNotFound {
		issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	}
	if issue != nil {
		issue.ErrorCode = code
	}
	return issue
}
