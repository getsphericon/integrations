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
	"github.com/getsphericon/integrations/internal/webhooks"
)

const (
	ticketsTopic = "tickets"
	// webhookScope is what the Webhooks API is managed with, and its signing secrets are shown with.
	webhookScope = "webhooks:read webhooks:write"
	webhookName  = "Sphericon"
	webhookPages = "100"
	active       = "active"
	inactive     = "inactive"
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
	if req.GetTopicId() != ticketsTopic {
		return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	s, issue, err := a.authorize(ctx, req.GetAccount().GetCredentials().GetValues(), webhookScope)
	if err != nil || issue != nil {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	return webhooks.Reconcile(ctx, webhooks.Subscription{Address: req.GetUrl(), Active: req.GetActive()}, webhooks.Service{
		// The API filters by name alone, which anyone may change.
		List: func(ctx context.Context, cursor string) ([]webhooks.Hook, string, exchange.Answer, error) {
			query := url.Values{"page[size]": {webhookPages}}
			if cursor != "" {
				query.Set("page[after]", cursor)
			}
			var page struct {
				Webhooks []webhook
				// Required in place of the list, whose empty form the documentation does not give.
				Meta *struct {
					HasMore     bool   `json:"has_more"`
					AfterCursor string `json:"after_cursor"`
				} `exchange:"required"`
			}
			answer, err := a.send(ctx, s, http.MethodGet, "/api/v2/webhooks", query, nil, &page)
			if err != nil || answer.Issue != nil {
				return nil, "", answer, err
			}
			hooks := make([]webhooks.Hook, len(page.Webhooks))
			for i, row := range page.Webhooks {
				state := webhooks.Unfit
				switch {
				case !row.delivers():
				case row.Status == active:
					state = webhooks.Right
				case row.Status == inactive:
					state = webhooks.Outdated
				}
				hooks[i] = webhooks.Hook{ID: webhookID.FindString(row.ID), Address: row.Endpoint, State: state}
			}
			next := ""
			if page.Meta.HasMore {
				if next = page.Meta.AfterCursor; next == "" {
					return nil, "", answer, errResponse
				}
			}
			return hooks, next, answer, nil
		},
		Create: func(ctx context.Context, hook webhooks.Hook) (webhooks.Hook, exchange.Answer, error) {
			var made struct{ Webhook webhook }
			answer, err := a.send(ctx, s, http.MethodPost, "/api/v2/webhooks", nil, map[string]webhook{"webhook": {
				Name: webhookName, Status: active, Endpoint: hook.Address, HTTPMethod: http.MethodPost,
				RequestFormat: "json", Subscriptions: ticketEventTypes,
			}}, &made)
			var refused struct{ Errors []struct{ Code string } }
			// A body that cannot be read names no error.
			_ = json.Unmarshal(answer.Body, &refused)
			switch {
			// The account has as many webhooks as it may: one has to be removed, and no permission helps.
			case answer.Status == http.StatusForbidden && len(refused.Errors) > 0 && refused.Errors[0].Code == "WebhookLimitExceeded":
				answer.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
			case err == nil && answer.Issue == nil && !webhookID.MatchString(made.Webhook.ID):
				err = errResponse
			}
			hook.ID = made.Webhook.ID
			return hook, answer, err
		},
		Update: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			return a.send(ctx, s, http.MethodPatch, "/api/v2/webhooks/"+hook.ID, nil, map[string]webhook{"webhook": {Status: active}}, nil)
		},
		Delete: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			return a.send(ctx, s, http.MethodDelete, "/api/v2/webhooks/"+hook.ID, nil, nil, nil)
		},
		// Read on every call, so that an answer that was lost and a secret reset in Zendesk are both made up
		// for.
		Settings: func(ctx context.Context, id string) (map[string]string, exchange.Answer, error) {
			var shown struct {
				Secret struct{ Secret string } `json:"signing_secret"`
			}
			answer, err := a.send(ctx, s, http.MethodGet, "/api/v2/webhooks/"+id+"/signing_secret", nil, nil, &shown)
			// Zendesk answers 404 for the secret of a webhook just made: it is not shown yet, and the webhook
			// is not gone.
			if err == nil && (answer.Status == http.StatusNotFound || (answer.Issue == nil && shown.Secret.Secret == "")) {
				answer.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
			}
			return map[string]string{signingSetting: shown.Secret.Secret}, answer, err
		},
	})
}
