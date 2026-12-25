package helpscout

import (
	"context"
	"crypto/rand"
	"net/http"
	"slices"
	"strconv"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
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
		return &v1.TopicSubscriptionResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	token, issue, err := a.authorize(ctx, req.GetCredentials())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	hooks, issue, err := a.webhooksAt(ctx, token, req.GetUrl())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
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
		status, err := a.send(ctx, token, http.MethodDelete, "/v2/webhooks/"+strconv.FormatInt(hook.ID, 10), nil, nil)
		if err != nil {
			return nil, err
		}
		if status != http.StatusNoContent && status != http.StatusNotFound {
			return &v1.TopicSubscriptionResponse{Issue: webhookIssue(status)}, nil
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
	status, err := a.send(ctx, token, method, path, definition{
		URL: req.GetUrl(), Events: []string{createdEvent, statusEvent}, Secret: secret, PayloadVersion: "V3", Label: webhookLabel,
	}, nil)
	switch {
	case err != nil, status == 0:
		response.Issue = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	case status != done:
		response.Issue = webhookIssue(status)
	}
	return response, nil
}

// webhooksAt lists the webhooks whose address is the given one.
func (a *Adapter) webhooksAt(ctx context.Context, token, address string) ([]webhook, v1.CheckIssue, error) {
	var found []webhook
	for number := 1; ; number++ {
		var page struct {
			Embedded struct{ Webhooks []webhook } `json:"_embedded"`
			Page     struct {
				TotalPages int `json:"totalPages"`
			}
		}
		status, err := a.send(ctx, token, http.MethodGet, "/v2/webhooks?page="+strconv.Itoa(number), nil, &page)
		if err != nil {
			return nil, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, err
		}
		if status != http.StatusOK {
			return nil, webhookIssue(status), nil
		}
		for _, hook := range page.Embedded.Webhooks {
			if hook.URL != address {
				continue
			}
			if hook.ID <= 0 {
				return nil, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, errResponse
			}
			found = append(found, hook)
		}
		if number >= page.Page.TotalPages || len(page.Embedded.Webhooks) == 0 {
			return found, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
	}
}

// webhookIssue reads a refusal of the Webhooks API: a request it takes for wrong or conflicting names
// something of the account to set right.
func webhookIssue(status int) v1.CheckIssue {
	switch status {
	case http.StatusBadRequest, http.StatusConflict:
		return v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	// Any other answer of success than the documented one is not understood.
	case http.StatusOK:
		return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	default:
		return statusIssue(status)
	}
}
