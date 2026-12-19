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

func (a *Adapter) ConfigureSMSCallback(ctx context.Context, req *v1.ConfigureSMSCallbackRequest) (*v1.ConfigureSMSCallbackResponse, error) {
	credentials, ok := auth(req.GetCredentials())
	if !ok {
		return &v1.ConfigureSMSCallbackResponse{Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS}, nil
	}
	settings := req.GetSettings()
	from, kind := settings["from"], Sender(settings["senderKind"])
	if req.GetSettingsVersion() != 1 || kind == "" || SenderKind(from) != kind {
		return &v1.ConfigureSMSCallbackResponse{Issue: v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED}, nil
	}
	if kind == SenderAlphanumeric {
		return &v1.ConfigureSMSCallbackResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	hook := req.GetUrl()
	endpoint, data, issue, code := a.callbackConfig(ctx, credentials, from, kind, hook)
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED || hook == "" || endpoint == "" {
		return &v1.ConfigureSMSCallbackResponse{Issue: issue, ErrorCode: code}, nil
	}
	var result struct {
		SID string `json:"sid"`
	}
	status, code, err := a.callCode(ctx, credentials, http.MethodPost, endpoint, data, &result)
	if status == http.StatusForbidden {
		return &v1.ConfigureSMSCallbackResponse{}, nil
	}
	issue = setupIssue(status, err)
	return &v1.ConfigureSMSCallbackResponse{Registered: issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, Issue: issue, ErrorCode: issueCode(issue, code)}, nil
}

func (a *Adapter) callbackConfig(ctx context.Context, auth authorization, from string, kind Sender, hook string) (string, url.Values, v1.CheckIssue, int32) {
	if kind == SenderService {
		endpoint := a.messaging + "/v1/Services/" + from
		var svc service
		status, code, err := a.callCode(ctx, auth, http.MethodGet, endpoint, nil, &svc)
		issue := setupIssue(status, err)
		if issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && svc.SID != from {
			issue = v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
		}
		return endpoint, url.Values{
			"InboundRequestUrl": {hook}, "InboundMethod": {http.MethodPost},
			"StatusCallback": {hook}, "UseInboundWebhookOnNumber": {"false"},
		}, issue, issueCode(issue, code)
	}
	base := a.accountURL(auth.account) + "/IncomingPhoneNumbers"
	query := url.Values{"PageSize": {"1"}}
	if kind == SenderNumber {
		query = url.Values{"PageSize": {"20"}, "PhoneNumber": {from}}
	}
	var page struct {
		Numbers []number `json:"incoming_phone_numbers"`
	}
	status, code, err := a.callCode(ctx, auth, http.MethodGet, base+".json?"+query.Encode(), nil, &page)
	issue := setupIssue(status, err)
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return "", nil, issue, issueCode(issue, code)
	}
	for _, item := range page.Numbers {
		if item.PhoneNumber == from && numberSID.MatchString(item.SID) {
			return base + "/" + item.SID + ".json", url.Values{"SmsUrl": {hook}, "SmsMethod": {http.MethodPost}}, issue, 0
		}
	}
	return "", nil, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, 0
}

// ReadSMSCallback reads the incoming webhook that ConfigureSMSCallback sets and changes nothing.
// It reports the sender as held when something else answers its inbound messages.
func (a *Adapter) ReadSMSCallback(ctx context.Context, req *v1.ReadSMSCallbackRequest) (*v1.ReadSMSCallbackResponse, error) {
	reply := func(issue v1.CheckIssue, code ...int32) (*v1.ReadSMSCallbackResponse, error) {
		out := &v1.ReadSMSCallbackResponse{Issue: issue}
		if len(code) > 0 {
			out.ErrorCode = issueCode(issue, code[0])
		}
		return out, nil
	}
	credentials, ok := auth(req.GetCredentials())
	if !ok {
		return reply(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS)
	}
	settings := req.GetSettings()
	from, kind := settings["from"], Sender(settings["senderKind"])
	if req.GetSettingsVersion() != 1 || kind == "" || SenderKind(from) != kind {
		return reply(v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED)
	}
	switch kind {
	case SenderAlphanumeric:
		return reply(v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED)
	case SenderService:
		var svc service
		status, code, err := a.callCode(ctx, credentials, http.MethodGet, a.messaging+"/v1/Services/"+from, nil, &svc)
		if issue := setupIssue(status, err); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return reply(issue, code)
		}
		if svc.SID != from {
			return reply(v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED)
		}
		return &v1.ReadSMSCallbackResponse{Url: svc.InboundRequestURL, HeldElsewhere: svc.UseInboundWebhookOnNumber}, nil
	}
	base := a.accountURL(credentials.account) + "/IncomingPhoneNumbers"
	var page struct {
		Numbers []number `json:"incoming_phone_numbers"`
	}
	status, code, err := a.callCode(ctx, credentials, http.MethodGet, base+".json?"+url.Values{"PageSize": {"20"}, "PhoneNumber": {from}}.Encode(), nil, &page)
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
		return &v1.ReadSMSCallbackResponse{Url: item.SMSURL, HeldElsewhere: held}, nil
	}
	return reply(v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED)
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
