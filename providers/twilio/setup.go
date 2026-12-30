package twilio

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/hookownership"
)

var numberSID = regexp.MustCompile(`^PN[0-9a-fA-F]{32}$`)

func (a *Adapter) ConfigureHook(ctx context.Context, req *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error) {
	current, endpoint, kind, err := a.inspectHook(ctx, req.GetAccount().GetSettingsVersion(), req.GetAccount().GetCredentials().GetValues(), req.GetSettings())
	if err != nil {
		return nil, err
	}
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
	credentials, _ := auth(req.GetAccount().GetCredentials().GetValues())
	var result struct {
		SID string `json:"sid"`
	}
	answer, err := a.call(ctx, credentials, http.MethodPost, endpoint, data, &result)
	if err != nil {
		return nil, err
	}
	if answer.Status == http.StatusForbidden && hook != "" {
		return &v1.ConfigureHookResponse{}, nil
	}
	issue := setupIssue(answer)
	return &v1.ConfigureHookResponse{Registered: hook != "" && issue == nil, Issue: issue}, nil
}

func (a *Adapter) InspectHook(ctx context.Context, req *v1.InspectHookRequest) (*v1.InspectHookResponse, error) {
	result, _, _, err := a.inspectHook(ctx, req.GetAccount().GetSettingsVersion(), req.GetAccount().GetCredentials().GetValues(), req.GetSettings())
	return result, err
}

func (a *Adapter) inspectHook(ctx context.Context, version uint32, settings, values map[string]string) (*v1.InspectHookResponse, string, Sender, error) {
	reply := func(issue *v1.Issue) (*v1.InspectHookResponse, string, Sender, error) {
		return &v1.InspectHookResponse{Issue: issue}, "", "", nil
	}
	failed := func(err error) (*v1.InspectHookResponse, string, Sender, error) {
		return nil, "", "", err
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
		answer, err := a.call(ctx, credentials, http.MethodGet, endpoint, nil, &svc)
		if err != nil {
			return failed(err)
		}
		if issue := setupIssue(answer); issue != nil {
			return reply(issue)
		}
		if svc.SID != from {
			return reply(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED})
		}
		held := svc.UseInboundWebhookOnNumber || svc.FallbackURL != "" ||
			(svc.StatusCallback != "" && svc.StatusCallback != svc.InboundRequestURL) ||
			(svc.InboundMethod != "" && !strings.EqualFold(svc.InboundMethod, http.MethodPost))
		return &v1.InspectHookResponse{Url: svc.InboundRequestURL, HeldElsewhere: held}, endpoint, kind, nil
	}
	base := a.accountURL(credentials.account) + "/IncomingPhoneNumbers"
	query := url.Values{"PageSize": {"1"}}
	if kind == SenderNumber {
		query = url.Values{"PageSize": {"20"}, "PhoneNumber": {from}}
	}
	var page struct {
		Numbers []number `json:"incoming_phone_numbers"`
	}
	answer, err := a.call(ctx, credentials, http.MethodGet, base+".json?"+query.Encode(), nil, &page)
	if err != nil {
		return failed(err)
	}
	if issue := setupIssue(answer); issue != nil {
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
			if held, issue, err = a.inMessagingService(ctx, credentials, item.SID); err != nil {
				return failed(err)
			} else if issue != nil {
				return reply(issue)
			}
		}
		return &v1.InspectHookResponse{Url: item.SMSURL, HeldElsewhere: held}, base + "/" + item.SID + ".json", kind, nil
	}
	return reply(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED})
}

// inMessagingService reports whether a Messaging Service answers the number's inbound messages
// instead of the number's own webhook. A listing it cannot read in full counts as held.
func (a *Adapter) inMessagingService(ctx context.Context, auth authorization, numberSID string) (bool, *v1.Issue, error) {
	const pageSize = "1000"
	var services struct {
		Services []service `json:"services"`
		Meta     struct {
			Next string `json:"next_page_url"`
		} `json:"meta"`
	}
	endpoint := a.messaging + "/v1/Services"
	answer, err := a.call(ctx, auth, http.MethodGet, endpoint+"?PageSize="+pageSize, nil, &services)
	if err != nil {
		return false, nil, err
	}
	if issue := setupIssue(answer); issue != nil {
		return false, issue, nil
	}
	held := services.Services == nil || services.Meta.Next != ""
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
		answer, err := a.call(ctx, auth, http.MethodGet, endpoint+"/"+svc.SID+"/PhoneNumbers?PageSize="+pageSize, nil, &members)
		if err != nil {
			return false, nil, err
		}
		if issue := setupIssue(answer); issue != nil {
			return false, issue, nil
		}
		if (members.Numbers == nil || members.Meta.Next != "") && !svc.UseInboundWebhookOnNumber {
			held = true
		}
		for _, member := range members.Numbers {
			if member.SID == numberSID && !svc.UseInboundWebhookOnNumber {
				held = true
			}
		}
	}
	return held, nil, nil
}

// setupIssue is the answer's issue, where a resource that is not there is one to set up.
func setupIssue(answer exchange.Answer) *v1.Issue {
	issue := answer.Issue
	if answer.Status == http.StatusNotFound {
		issue.Kind = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	}
	return issue
}
