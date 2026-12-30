package paddle

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"slices"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/webhooks"
)

const (
	destinationName = "Sphericon"
	destinationType = "url"
)

var destinationID = regexp.MustCompile(`^ntfset_[a-z0-9]{26}$`)

type destination struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	URL    string `json:"destination"`
	Active bool   `json:"active"`
	Events []struct {
		Name string
	} `json:"subscribed_events"`
	Secret  string `json:"endpoint_secret_key"`
	Traffic string `json:"traffic_source"`
}

type newDestination struct {
	Description string   `json:"description"`
	Type        string   `json:"type"`
	URL         string   `json:"destination"`
	Events      []string `json:"subscribed_events"`
	Traffic     string   `json:"traffic_source"`
}

// delivers says whether the destination sends every event the adapter reads, and no simulated one,
// which would be taken for a real one.
func (d destination) delivers() bool {
	return d.Traffic == "platform" && !slices.ContainsFunc(eventTypes, func(kind string) bool {
		return !slices.ContainsFunc(d.Events, func(event struct{ Name string }) bool { return event.Name == kind })
	})
}

// SetTopicSubscription keeps one active notification destination of the events at the address and
// returns the secret Paddle signs it with, or removes every destination of the address.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	if req.GetTopicId() != billingTopic {
		return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	key := req.GetAccount().GetCredentials().GetValues()[keySetting]
	return webhooks.Reconcile(ctx, webhooks.Subscription{Address: req.GetUrl(), Active: req.GetActive()}, webhooks.Service{
		// The API filters by neither the type nor the address.
		List: func(ctx context.Context, cursor string) ([]webhooks.Hook, string, exchange.Answer, error) {
			query := url.Values{"per_page": {"200"}, "order_by": {"id[ASC]"}}
			if cursor != "" {
				query.Set("after", cursor)
			}
			var page struct {
				Data []destination `exchange:"required"`
				Meta struct{ Pagination pagination }
			}
			answer, err := a.get(ctx, key, "/notification-settings?"+query.Encode(), &page)
			if err != nil || answer.Issue != nil {
				return nil, "", answer, err
			}
			var hooks []webhooks.Hook
			for _, row := range page.Data {
				if row.Type != destinationType {
					continue
				}
				state := webhooks.Unfit
				switch {
				case !row.delivers():
				case row.Active:
					state = webhooks.Right
				default:
					state = webhooks.Outdated
				}
				if row.URL == req.GetUrl() && (!destinationID.MatchString(row.ID) || (req.GetActive() && state != webhooks.Unfit && row.Secret == "")) {
					return nil, "", answer, errResponse
				}
				hooks = append(hooks, webhooks.Hook{ID: row.ID, Address: row.URL, State: state, Settings: map[string]string{secretSetting: row.Secret}})
			}
			next := ""
			if page.Meta.Pagination.HasMore {
				if len(page.Data) == 0 || page.Data[len(page.Data)-1].ID == "" {
					return nil, "", answer, errResponse
				}
				next = page.Data[len(page.Data)-1].ID
			}
			return hooks, next, answer, nil
		},
		Create: func(ctx context.Context, hook webhooks.Hook) (webhooks.Hook, exchange.Answer, error) {
			var created struct{ Data destination }
			answer, err := a.call(ctx, key, http.MethodPost, "/notification-settings", newDestination{
				Description: destinationName, Type: destinationType, URL: hook.Address, Events: eventTypes, Traffic: "platform",
			}, &created)
			if err == nil && answer.Issue == nil && (!destinationID.MatchString(created.Data.ID) || created.Data.Secret == "") {
				err = errResponse
			}
			hook.ID, hook.Settings = created.Data.ID, map[string]string{secretSetting: created.Data.Secret}
			return hook, answer, err
		},
		Update: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			return a.call(ctx, key, http.MethodPatch, "/notification-settings/"+hook.ID, map[string]bool{"active": true}, nil)
		},
		Delete: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			return a.call(ctx, key, http.MethodDelete, "/notification-settings/"+hook.ID, nil, nil)
		},
	})
}
