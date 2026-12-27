package twilio

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

type number struct {
	SID          string          `json:"sid"`
	PhoneNumber  string          `json:"phone_number"`
	Capabilities map[string]bool `json:"capabilities"`
	// The incoming webhook of a number, read by InspectHook.
	SMSURL            string `json:"sms_url"`
	SMSMethod         string `json:"sms_method"`
	SMSFallbackURL    string `json:"sms_fallback_url"`
	SMSApplicationSID string `json:"sms_application_sid"`
}

type service struct {
	SID  string `json:"sid"`
	Name string `json:"friendly_name"`
	// The incoming webhook of a Messaging Service, read by InspectHook.
	StatusCallback            string `json:"status_callback"`
	InboundMethod             string `json:"inbound_method"`
	FallbackURL               string `json:"fallback_url"`
	InboundRequestURL         string `json:"inbound_request_url"`
	UseInboundWebhookOnNumber bool   `json:"use_inbound_webhook_on_number"`
}

func (a *Adapter) ListOptions(ctx context.Context, req *v1.ListOptionsRequest) (*v1.ListOptionsResponse, error) {
	credentials, ok := auth(req.GetCredentials())
	kind, selected := Sender(req.GetDependencies()["senderKind"]), req.GetSelectedValue()
	if !ok {
		return optionsIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	if req.GetSettingsVersion() != 1 || req.GetSource() != "senders" ||
		len(req.GetDependencies()) != 1 || (kind != SenderNumber && kind != SenderService) {
		return optionsIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}), nil
	}

	params := url.Values{"PageSize": {"50"}}
	if req.GetPageToken() != "" {
		origin, signature, _ := strings.Cut(req.GetPageToken(), ".")
		if origin == "" || !hmac.Equal([]byte(signature), []byte(pageSignature(credentials, req, origin))) {
			return optionsIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}), nil
		}
		params.Set("PageToken", origin)
	}
	endpoint := a.messaging + "/v1/Services"
	if kind == SenderNumber {
		endpoint = a.accountURL(credentials.account) + "/IncomingPhoneNumbers.json"
		if selected != "" {
			if !phone.MatchString(selected) {
				return &v1.ListOptionsResponse{}, nil
			}
			params.Set("PhoneNumber", selected)
		}
	} else if selected != "" {
		if !serviceSID.MatchString(selected) {
			return &v1.ListOptionsResponse{}, nil
		}
		var item service
		status, err := a.call(ctx, credentials, http.MethodGet, endpoint+"/"+selected, nil, &item)
		if issue := optionsStatus(status, err); issue != nil || status == http.StatusNotFound {
			if status == http.StatusNotFound {
				return &v1.ListOptionsResponse{}, nil
			}
			return issue, nil
		}
		if item.SID == selected {
			return &v1.ListOptionsResponse{Options: []*v1.ResourceOption{serviceOption(item)}}, nil
		}
		return &v1.ListOptionsResponse{}, nil
	}
	var page struct {
		Numbers  []number  `json:"incoming_phone_numbers"`
		Services []service `json:"services"`
		Next     string    `json:"next_page_uri"`
		Meta     struct {
			Next string `json:"next_page_url"`
		} `json:"meta"`
	}
	status, err := a.call(ctx, credentials, http.MethodGet, endpoint+"?"+params.Encode(), nil, &page)
	if issue := optionsStatus(status, err); issue != nil {
		return issue, nil
	}
	reply := &v1.ListOptionsResponse{}
	search := strings.ToLower(req.GetSearch())
	for _, item := range page.Numbers {
		if item.Capabilities["sms"] && phone.MatchString(item.PhoneNumber) &&
			(selected == "" || selected == item.PhoneNumber) && strings.Contains(item.PhoneNumber, search) {
			reply.Options = append(reply.Options, &v1.ResourceOption{Value: item.PhoneNumber, Label: item.PhoneNumber})
		}
	}
	for _, item := range page.Services {
		if serviceSID.MatchString(item.SID) && (strings.Contains(strings.ToLower(item.Name), search) || strings.Contains(strings.ToLower(item.SID), search)) {
			reply.Options = append(reply.Options, serviceOption(item))
		}
	}
	if selected == "" {
		if next, err := url.Parse(page.Next + page.Meta.Next); err == nil {
			token := next.Query().Get("PageToken")
			if token != "" && len(token) < 1024 && !strings.Contains(token, ".") {
				reply.NextPageToken = token + "." + pageSignature(credentials, req, token)
			}
		}
	}
	return reply, nil
}

func serviceOption(item service) *v1.ResourceOption {
	label := item.Name
	if label == "" {
		label = item.SID
	}
	return &v1.ResourceOption{Value: item.SID, Label: label}
}

func pageSignature(auth authorization, req *v1.ListOptionsRequest, token string) string {
	payload, _ := json.Marshal([]string{auth.account, auth.user, req.GetDependencies()["senderKind"], req.GetSearch(), token})
	signature := hmac.New(sha256.New, []byte(auth.secret))
	_, _ = signature.Write(payload)
	return hex.EncodeToString(signature.Sum(nil))
}

func optionsStatus(status int, err error) *v1.ListOptionsResponse {
	switch status {
	case http.StatusUnauthorized:
		return optionsIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
	case http.StatusForbidden:
		return optionsIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED})
	case http.StatusTooManyRequests:
		return optionsIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED})
	case http.StatusOK:
		if err == nil {
			return nil
		}
	}
	return optionsIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE})
}

func optionsIssue(issue *v1.Issue) *v1.ListOptionsResponse {
	return &v1.ListOptionsResponse{Issue: issue}
}
