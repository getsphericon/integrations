package helpscout

import (
	"cmp"
	"context"
	"crypto/rand"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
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
// webhook of the address. The secret is the one an earlier answer returned, or a new one, and the
// webhook is written with it on every call, so that a lost answer is made up for. It comes beside an
// issue too, for the webhook may have been written.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	if req.GetTopicId() != conversationsTopic {
		return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	token, issue, err := a.authorize(ctx, req.GetCredentials())
	if err != nil || issue != nil {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	hooks, issue, err := a.webhooksAt(ctx, token, req.GetUrl())
	if err != nil || issue != nil {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	// A webhook Help Scout deactivated is replaced: an update cannot set its state.
	kept := -1
	if req.GetActive() {
		kept = slices.IndexFunc(hooks, func(hook webhook) bool { return hook.State == enabled })
	}
	for index, hook := range hooks {
		if index == kept {
			continue
		}
		answer, err := a.call(ctx, token, http.MethodDelete, "/v2/webhooks/"+strconv.FormatInt(hook.ID, 10), nil, nil, nil)
		if err != nil {
			return nil, err
		}
		if answer.Status != http.StatusNoContent && answer.Status != http.StatusNotFound {
			return &v1.TopicSubscriptionResponse{Issue: webhookIssue(answer)}, nil
		}
	}
	if !req.GetActive() {
		return &v1.TopicSubscriptionResponse{}, nil
	}
	secret := req.GetVerificationSettings()[signingSetting]
	if secret == "" {
		secret = rand.Text()
	}
	method, path, done := http.MethodPost, "/v2/webhooks", http.StatusCreated
	if kept >= 0 {
		method, path, done = http.MethodPut, path+"/"+strconv.FormatInt(hooks[kept].ID, 10), http.StatusNoContent
	}
	response := &v1.TopicSubscriptionResponse{VerificationSettings: map[string]string{signingSetting: secret}}
	answer, err := a.call(ctx, token, method, path, nil, definition{
		URL: req.GetUrl(), Events: []string{createdEvent, statusEvent}, Secret: secret, PayloadVersion: "V3", Label: webhookLabel,
	}, nil)
	switch {
	case err != nil:
		response.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	case answer.Status != done:
		response.Issue = webhookIssue(answer)
	}
	return response, nil
}

// webhookPage requires its number in place of its list, which Help Scout leaves out when it is empty.
type webhookPage struct {
	Embedded struct{ Webhooks []webhook } `json:"_embedded"`
	Page     *struct {
		TotalPages int `json:"totalPages"`
	} `exchange:"required"`
}

// webhooksAt lists the webhooks whose address is the given one.
func (a *Adapter) webhooksAt(ctx context.Context, token, address string) ([]webhook, *v1.Issue, error) {
	var found []webhook
	for number := 1; ; number++ {
		var page webhookPage
		answer, err := a.call(ctx, token, http.MethodGet, "/v2/webhooks", url.Values{"page": {strconv.Itoa(number)}}, nil, &page)
		if err != nil {
			return nil, nil, err
		}
		if answer.Issue != nil || answer.Status != http.StatusOK {
			return nil, webhookIssue(answer), nil
		}
		for _, hook := range page.Embedded.Webhooks {
			if hook.URL != address {
				continue
			}
			if hook.ID <= 0 {
				return nil, nil, errResponse
			}
			found = append(found, hook)
		}
		if number >= page.Page.TotalPages || len(page.Embedded.Webhooks) == 0 {
			return found, nil, nil
		}
	}
}

// webhookIssue reads a refusal of the Webhooks API: a request it takes for wrong or conflicting names
// something of the account to set right. Any other answer of success than the documented one is not
// understood.
func webhookIssue(answer exchange.Answer) *v1.Issue {
	switch answer.Status {
	case http.StatusBadRequest, http.StatusConflict:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	}
	return cmp.Or(answer.Issue, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE})
}
