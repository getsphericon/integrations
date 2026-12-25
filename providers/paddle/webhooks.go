package paddle

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"slices"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/billing"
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
		return &v1.TopicSubscriptionResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	key := req.GetCredentials()[keySetting]
	found, issue, err := a.destinationsAt(ctx, key, req.GetUrl())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	response := &v1.TopicSubscriptionResponse{}
	var kept destination
	if req.GetActive() {
		// An active one is kept before a deactivated one.
		index := slices.IndexFunc(found, func(d destination) bool { return d.delivers() && d.Active })
		if index < 0 {
			index = slices.IndexFunc(found, destination.delivers)
		}
		if index >= 0 {
			kept = found[index]
		} else {
			var created struct{ Data destination }
			status, err := a.call(ctx, key, http.MethodPost, "/notification-settings", newDestination{
				Description: destinationName, Type: destinationType, URL: req.GetUrl(), Events: eventTypes, Traffic: "platform",
			}, &created)
			if err != nil {
				return nil, err
			}
			if status != http.StatusCreated {
				return &v1.TopicSubscriptionResponse{Issue: destinationIssue(status)}, nil
			}
			kept = created.Data
		}
		if !destinationID.MatchString(kept.ID) || kept.Secret == "" {
			return nil, errResponse
		}
		// The secret goes with every answer from here on: the destination it signs for may be in use.
		response.VerificationSettings = map[string]string{secretSetting: kept.Secret}
		if !kept.Active {
			status, err := a.call(ctx, key, http.MethodPatch, "/notification-settings/"+kept.ID, map[string]bool{"active": true}, nil)
			if err != nil {
				response.Issue = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
				return response, nil
			}
			if status != http.StatusOK {
				response.Issue = destinationIssue(status)
				return response, nil
			}
		}
	}
	// The ones replaced go last, so that no event falls between the two.
	for _, old := range found {
		if old.ID == kept.ID {
			continue
		}
		status, err := a.call(ctx, key, http.MethodDelete, "/notification-settings/"+old.ID, nil, nil)
		switch {
		case err != nil:
			response.Issue = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
		case status != http.StatusNoContent && status != http.StatusNotFound:
			response.Issue = destinationIssue(status)
		}
		if response.Issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			break
		}
	}
	return response, nil
}

// destinationsAt lists the webhook destinations of the address. The API filters by neither.
func (a *Adapter) destinationsAt(ctx context.Context, key, address string) ([]destination, v1.CheckIssue, error) {
	query := url.Values{"per_page": {"200"}, "order_by": {"id[ASC]"}}
	var found []destination
	for {
		var page struct {
			Data []destination
			Meta struct{ Pagination pagination }
		}
		status, err := a.get(ctx, key, "/notification-settings?"+query.Encode(), &page)
		if err != nil {
			return nil, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, err
		}
		if status != http.StatusOK {
			return nil, destinationIssue(status), nil
		}
		for _, entry := range page.Data {
			if entry.Type != destinationType || entry.URL != address {
				continue
			}
			if !destinationID.MatchString(entry.ID) {
				return nil, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, errResponse
			}
			found = append(found, entry)
		}
		if !page.Meta.Pagination.HasMore {
			return found, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
		if len(page.Data) == 0 || page.Data[len(page.Data)-1].ID == query.Get("after") {
			return nil, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, errResponse
		}
		query.Set("after", page.Data[len(page.Data)-1].ID)
	}
}

// destinationIssue reads a refusal of the notification settings: a request Paddle takes for wrong
// names something of the account to set right, such as too many active destinations.
func destinationIssue(status int) v1.CheckIssue {
	switch status {
	case http.StatusBadRequest:
		return v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	// Any other answer of success than the documented one is not understood.
	case http.StatusOK, http.StatusCreated:
		return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	}
	return billing.StatusIssue(status)
}
