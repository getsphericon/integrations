package helpscout

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/webhooks"
)

const (
	conversationsTopic = "conversations"
	webhookLabel       = "Sphericon"
	enabled            = "enabled"
)

type webhook struct {
	ID    int64
	URL   string
	State string
}

// definition is what a webhook is created and updated with. Help Scout never shows the secret.
type definition struct {
	URL            string   `json:"url"`
	Events         []string `json:"events"`
	Secret         string   `json:"secret"`
	PayloadVersion string   `json:"payloadVersion"`
	Label          string   `json:"label"`
}

// SetTopicSubscription keeps one webhook of the conversation events at the address, or removes every
// webhook of the address. The webhook is written with the secret of the address on every call.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	if req.GetTopicId() != conversationsTopic {
		return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	token, issue, err := a.authorize(ctx, req.GetAccount().GetCredentials().GetValues())
	if err != nil || issue != nil {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	write := func(ctx context.Context, method, path string) (exchange.Answer, error) {
		return a.call(ctx, token, method, path, nil, definition{
			URL: req.GetUrl(), Events: []string{createdEvent, statusEvent}, Secret: req.GetVerificationSettings()[signingSetting],
			PayloadVersion: "V3", Label: webhookLabel,
		}, nil)
	}
	return webhooks.Reconcile(ctx, webhooks.Subscription{Address: req.GetUrl(), Active: req.GetActive()}, webhooks.Service{
		List: webhooks.Pages(func(ctx context.Context, number int) ([]webhooks.Hook, bool, exchange.Answer, error) {
			var page webhookPage
			answer, err := a.call(ctx, token, http.MethodGet, "/v2/webhooks", url.Values{"page": {strconv.Itoa(number)}}, nil, &page)
			if err != nil || answer.Issue != nil {
				return nil, false, answer, err
			}
			hooks := make([]webhooks.Hook, len(page.Embedded.Webhooks))
			for i, row := range page.Embedded.Webhooks {
				if row.URL == req.GetUrl() && row.ID <= 0 {
					return nil, false, answer, errResponse
				}
				// A webhook Help Scout deactivated is replaced: an update cannot set its state.
				state := webhooks.Unfit
				if row.State == enabled {
					state = webhooks.Outdated
				}
				hooks[i] = webhooks.Hook{ID: strconv.FormatInt(row.ID, 10), Address: row.URL, State: state}
			}
			return hooks, number < page.Page.TotalPages && len(hooks) > 0, answer, nil
		}),
		Create: func(ctx context.Context, hook webhooks.Hook) (webhooks.Hook, exchange.Answer, error) {
			answer, err := write(ctx, http.MethodPost, "/v2/webhooks")
			return hook, answer, err
		},
		Update: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			return write(ctx, http.MethodPut, "/v2/webhooks/"+hook.ID)
		},
		Delete: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			return a.call(ctx, token, http.MethodDelete, "/v2/webhooks/"+hook.ID, nil, nil, nil)
		},
	})
}

// webhookPage requires its number in place of its list, which Help Scout leaves out when it is empty.
type webhookPage struct {
	Embedded struct{ Webhooks []webhook } `json:"_embedded"`
	Page     *struct {
		TotalPages int `json:"totalPages"`
	} `exchange:"required"`
}
