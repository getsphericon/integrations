package zendesk

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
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
// secret Zendesk signs it with, or removes every webhook of the address. The secret comes beside an
// issue too once it is read, for the webhook it signs for may be in use.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	if req.GetTopicId() != ticketsTopic {
		return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	s, issue, err := a.authorize(ctx, req.GetCredentials(), webhookScope)
	if err != nil || issue != nil {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	hooks, issue, err := a.webhooksAt(ctx, s, req.GetUrl())
	if err != nil || issue != nil {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	var kept, inactive string
	if req.GetActive() {
		// An active one is kept before a deactivated one.
		index := slices.IndexFunc(hooks, func(hook webhook) bool { return hook.delivers() && hook.Status == active })
		if index < 0 {
			index = slices.IndexFunc(hooks, webhook.delivers)
		}
		if index >= 0 {
			kept = hooks[index].ID
			if hooks[index].Status != active {
				inactive = kept
			}
		} else if kept, issue, err = a.createWebhook(ctx, s, req.GetUrl()); err != nil || issue != nil {
			return &v1.TopicSubscriptionResponse{Issue: issue}, err
		}
	}
	response := &v1.TopicSubscriptionResponse{}
	if kept != "" {
		// Read on every call, so that an answer that was lost and a secret reset in Zendesk are both made up
		// for, and before any change that can fail: the secret goes with every answer from here on.
		secret, issue, err := a.signingSecret(ctx, s, kept)
		if err != nil || issue != nil {
			return &v1.TopicSubscriptionResponse{Issue: issue}, err
		}
		response.VerificationSettings = map[string]string{signingSetting: secret}
	}
	part, cancel := partOf(ctx)
	defer cancel()
	response.Issue = a.settle(part, s, hooks, kept, inactive)
	return response, nil
}

// settle activates the webhook named inactive and removes every one of hooks but the kept one. The
// ones replaced go last, so that no event falls between the two.
func (a *Adapter) settle(ctx context.Context, s session, hooks []webhook, kept, inactive string) *v1.Issue {
	if inactive != "" {
		answer, err := a.send(ctx, s, http.MethodPatch, "/api/v2/webhooks/"+inactive, nil, map[string]webhook{"webhook": {Status: active}}, nil)
		if err != nil {
			return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
		}
		if answer.Status != http.StatusNoContent {
			return webhookIssue(answer)
		}
	}
	for _, hook := range hooks {
		if hook.ID == kept {
			continue
		}
		answer, err := a.send(ctx, s, http.MethodDelete, "/api/v2/webhooks/"+hook.ID, nil, nil, nil)
		if err != nil {
			return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
		}
		if answer.Status != http.StatusNoContent && answer.Status != http.StatusNotFound {
			return webhookIssue(answer)
		}
	}
	return nil
}

func (a *Adapter) createWebhook(ctx context.Context, s session, address string) (string, *v1.Issue, error) {
	var made struct{ Webhook webhook }
	answer, err := a.send(ctx, s, http.MethodPost, "/api/v2/webhooks", nil, map[string]webhook{"webhook": {
		Name: webhookName, Status: active, Endpoint: address, HTTPMethod: http.MethodPost,
		RequestFormat: "json", Subscriptions: ticketEventTypes,
	}}, &made)
	if err != nil {
		return "", nil, err
	}
	var refused struct{ Errors []struct{ Code string } }
	// A body that cannot be read names no error.
	_ = json.Unmarshal(answer.Body, &refused)
	switch {
	// The account has as many webhooks as it may: one has to be removed, and no permission helps.
	case answer.Status == http.StatusForbidden && len(refused.Errors) > 0 && refused.Errors[0].Code == "WebhookLimitExceeded":
		return "", &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}, nil
	case answer.Status != http.StatusCreated || answer.Issue != nil:
		return "", webhookIssue(answer), nil
	case !webhookID.MatchString(made.Webhook.ID):
		return "", nil, errResponse
	}
	return made.Webhook.ID, nil, nil
}

// signingSecret reads the secret Zendesk signs the webhook with. One it does not show yet, as of a
// webhook just made and answers 404 for, is an issue: asked again, the subscription finds it and reads it.
func (a *Adapter) signingSecret(ctx context.Context, s session, id string) (string, *v1.Issue, error) {
	var shown struct {
		Secret struct{ Secret string } `json:"signing_secret"`
	}
	answer, err := a.send(ctx, s, http.MethodGet, "/api/v2/webhooks/"+id+"/signing_secret", nil, nil, &shown)
	switch {
	case err != nil:
		return "", nil, err
	case answer.Status != http.StatusNotFound && (answer.Status != http.StatusOK || answer.Issue != nil):
		return "", webhookIssue(answer), nil
	case shown.Secret.Secret == "":
		return "", &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, nil
	}
	return shown.Secret.Secret, nil, nil
}

// webhooksAt lists the webhooks whose endpoint is the address. The API filters by name alone, which
// anyone may change.
func (a *Adapter) webhooksAt(ctx context.Context, s session, address string) ([]webhook, *v1.Issue, error) {
	query := url.Values{"page[size]": {webhookPages}}
	var found []webhook
	for {
		var page struct {
			Webhooks []webhook
			// Required in place of the list, whose empty form the documentation does not give.
			Meta *struct {
				HasMore     bool   `json:"has_more"`
				AfterCursor string `json:"after_cursor"`
			} `exchange:"required"`
		}
		answer, err := a.send(ctx, s, http.MethodGet, "/api/v2/webhooks", query, nil, &page)
		if err != nil {
			return nil, nil, err
		}
		if answer.Status != http.StatusOK || answer.Issue != nil {
			return nil, webhookIssue(answer), nil
		}
		for _, hook := range page.Webhooks {
			if hook.Endpoint != address {
				continue
			}
			if !webhookID.MatchString(hook.ID) {
				return nil, nil, errResponse
			}
			found = append(found, hook)
		}
		if !page.Meta.HasMore {
			return found, nil, nil
		}
		if page.Meta.AfterCursor == "" || page.Meta.AfterCursor == query.Get("page[after]") {
			return nil, nil, errResponse
		}
		query.Set("page[after]", page.Meta.AfterCursor)
	}
}

// webhookIssue reads a refusal of the Webhooks API: a request it takes for wrong names something of
// the account to set right, such as an address it does not accept.
func webhookIssue(answer exchange.Answer) *v1.Issue {
	switch {
	case answer.Status == http.StatusBadRequest:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	// Any other answer of success than the documented one is not understood.
	case answer.Issue == nil:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
	return answer.Issue
}
