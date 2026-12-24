package zendesk

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"slices"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const (
	ticketsTopic = "tickets"
	// webhookScope is what the Webhooks API is managed with, and its signing secrets are shown with.
	webhookScope = "webhooks:read webhooks:write"
	webhookName  = "Sphericon"
	webhookPages = "100"
	active       = "active"
)

var (
	// ticketEventTypes are the events VerifyCallback reads.
	ticketEventTypes = []string{"zen:event-type:ticket.created", "zen:event-type:ticket.status_changed"}
	webhookID        = regexp.MustCompile(`^[0-9A-Za-z]{1,64}$`)
)

type webhook struct {
	ID            string   `json:"id,omitempty"`
	Name          string   `json:"name,omitempty"`
	Status        string   `json:"status"`
	Endpoint      string   `json:"endpoint,omitempty"`
	HTTPMethod    string   `json:"http_method,omitempty"`
	RequestFormat string   `json:"request_format,omitempty"`
	Subscriptions []string `json:"subscriptions,omitempty"`
}

// delivers says whether the webhook sends every event the adapter reads, as it reads them.
func (w webhook) delivers() bool {
	return w.HTTPMethod == http.MethodPost && w.RequestFormat == "json" &&
		!slices.ContainsFunc(ticketEventTypes, func(kind string) bool { return !slices.Contains(w.Subscriptions, kind) })
}

// SetTopicSubscription keeps one active webhook of the ticket events at the address and returns the
// secret Zendesk signs it with, or removes every webhook of the address.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	answer := func(issue v1.CheckIssue) (*v1.TopicSubscriptionResponse, error) {
		return &v1.TopicSubscriptionResponse{Issue: issue}, nil
	}
	if req.GetTopicId() != ticketsTopic {
		return answer(v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED)
	}
	s, issue, err := a.authorize(ctx, req.GetCredentials(), webhookScope)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	hooks, issue, err := a.webhooksAt(ctx, s, req.GetUrl())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	var kept string
	if req.GetActive() {
		// An active one is kept before a deactivated one.
		index := slices.IndexFunc(hooks, func(hook webhook) bool { return hook.delivers() && hook.Status == active })
		if index < 0 {
			index = slices.IndexFunc(hooks, webhook.delivers)
		}
		if index >= 0 {
			kept = hooks[index].ID
			if hooks[index].Status != active {
				status, err := a.send(ctx, s, http.MethodPatch, "/api/v2/webhooks/"+kept, map[string]webhook{"webhook": {Status: active}}, &struct{}{})
				if err != nil {
					return nil, err
				}
				if status != http.StatusNoContent {
					return answer(webhookIssue(status))
				}
			}
		} else {
			var created struct{ Webhook webhook }
			status, err := a.send(ctx, s, http.MethodPost, "/api/v2/webhooks", map[string]webhook{"webhook": {
				Name: webhookName, Status: active, Endpoint: req.GetUrl(), HTTPMethod: http.MethodPost,
				RequestFormat: "json", Subscriptions: ticketEventTypes,
			}}, &created)
			if err != nil {
				return nil, err
			}
			if status != http.StatusCreated {
				return answer(webhookIssue(status))
			}
			if kept = created.Webhook.ID; !webhookID.MatchString(kept) {
				return nil, errResponse
			}
		}
	}
	// The ones replaced go last, so that no event falls between the two.
	for _, hook := range hooks {
		if hook.ID == kept {
			continue
		}
		status, err := a.send(ctx, s, http.MethodDelete, "/api/v2/webhooks/"+hook.ID, nil, &struct{}{})
		if err != nil {
			return nil, err
		}
		if status != http.StatusNoContent && status != http.StatusNotFound {
			return answer(webhookIssue(status))
		}
	}
	if kept == "" {
		return answer(v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED)
	}
	// Read on every call, so that an answer that was lost and a secret reset in Zendesk are both made up for.
	var shown struct {
		Secret struct{ Secret string } `json:"signing_secret"`
	}
	status, err := a.send(ctx, s, http.MethodGet, "/api/v2/webhooks/"+kept+"/signing_secret", nil, &shown)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return answer(webhookIssue(status))
	}
	if shown.Secret.Secret == "" {
		return nil, errResponse
	}
	return &v1.TopicSubscriptionResponse{VerificationSettings: map[string]string{signingSetting: shown.Secret.Secret}}, nil
}

// webhooksAt lists the webhooks whose endpoint is the address. The API filters by name alone, which
// anyone may change.
func (a *Adapter) webhooksAt(ctx context.Context, s session, address string) ([]webhook, v1.CheckIssue, error) {
	query := url.Values{"page[size]": {webhookPages}}
	var found []webhook
	for {
		var page struct {
			Webhooks []webhook
			Meta     struct {
				HasMore     bool   `json:"has_more"`
				AfterCursor string `json:"after_cursor"`
			}
		}
		status, err := a.send(ctx, s, http.MethodGet, "/api/v2/webhooks?"+query.Encode(), nil, &page)
		if err != nil {
			return nil, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, err
		}
		if status != http.StatusOK {
			return nil, webhookIssue(status), nil
		}
		for _, hook := range page.Webhooks {
			if hook.Endpoint != address {
				continue
			}
			if !webhookID.MatchString(hook.ID) {
				return nil, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, errResponse
			}
			found = append(found, hook)
		}
		if !page.Meta.HasMore {
			return found, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
		if page.Meta.AfterCursor == "" || page.Meta.AfterCursor == query.Get("page[after]") {
			return nil, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, errResponse
		}
		query.Set("page[after]", page.Meta.AfterCursor)
	}
}

// webhookIssue reads a refusal of the Webhooks API: a request it takes for wrong names something of
// the account to set right, such as an address it does not accept.
func webhookIssue(status int) v1.CheckIssue {
	if status == http.StatusBadRequest {
		return v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	}
	// Any other answer of success than the documented one is not understood.
	if status == http.StatusOK || status == http.StatusCreated {
		return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	}
	return statusIssue(status)
}
