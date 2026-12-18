package twilio

import (
	"context"
	"net/http"
	"net/url"
	"regexp"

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
	hook := req.GetUrl()
	endpoint, data, issue := a.callbackConfig(ctx, credentials, from, kind, hook)
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED || hook == "" || endpoint == "" {
		return &v1.ConfigureSMSCallbackResponse{Issue: issue}, nil
	}
	var result struct {
		SID string `json:"sid"`
	}
	status, err := a.call(ctx, credentials, http.MethodPost, endpoint, data, &result)
	if status == http.StatusForbidden {
		return &v1.ConfigureSMSCallbackResponse{}, nil
	}
	issue = setupIssue(status, err)
	return &v1.ConfigureSMSCallbackResponse{Registered: issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, Issue: issue}, nil
}

func (a *Adapter) callbackConfig(ctx context.Context, auth authorization, from string, kind Sender, hook string) (string, url.Values, v1.CheckIssue) {
	if kind == SenderService {
		endpoint := a.messaging + "/v1/Services/" + from
		var svc service
		status, err := a.call(ctx, auth, http.MethodGet, endpoint, nil, &svc)
		issue := setupIssue(status, err)
		if issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && svc.SID != from {
			issue = v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
		}
		return endpoint, url.Values{
			"InboundRequestUrl": {hook}, "InboundMethod": {http.MethodPost},
			"StatusCallback": {hook}, "UseInboundWebhookOnNumber": {"false"},
		}, issue
	}
	base := a.accountURL(auth.account) + "/IncomingPhoneNumbers"
	query := url.Values{"PageSize": {"1"}}
	if kind == SenderNumber {
		query = url.Values{"PageSize": {"20"}, "PhoneNumber": {from}}
	}
	var page struct {
		Numbers []number `json:"incoming_phone_numbers"`
	}
	status, err := a.call(ctx, auth, http.MethodGet, base+".json?"+query.Encode(), nil, &page)
	issue := setupIssue(status, err)
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED || kind == SenderAlphanumeric {
		return "", nil, issue
	}
	for _, item := range page.Numbers {
		if item.PhoneNumber == from && numberSID.MatchString(item.SID) {
			return base + "/" + item.SID + ".json", url.Values{"SmsUrl": {hook}, "SmsMethod": {http.MethodPost}}, issue
		}
	}
	return "", nil, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
}

func setupIssue(status int, err error) v1.CheckIssue {
	if status == http.StatusNotFound {
		return v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	}
	return optionsStatus(status, err).GetIssue()
}
