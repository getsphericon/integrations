package cloudpayments

import (
	"context"
	"encoding/json"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/billing"
)

// notificationTypes are the notifications VerifyCallback reads. Check decides whether a payment is
// taken, so it is left to the shop, and Cancel releases an authorization, which was never counted.
var notificationTypes = []string{"pay", "fail", "confirm", "refund", "recurrent"}

type notification struct {
	IsEnabled  bool
	Address    string `json:",omitempty"`
	HTTPMethod string `json:"HttpMethod,omitempty"`
	Encoding   string `json:",omitempty"`
	Format     string `json:",omitempty"`
}

func (a *Adapter) notification(ctx context.Context, s site, kind string) (notification, *v1.Issue, error) {
	var out notification
	reply, status, err := a.call(ctx, s, "/site/notifications/"+kind+"/get", nil)
	if err != nil {
		return out, nil, err
	}
	if issue := billing.StatusIssue(status); issue != nil {
		return out, issue, nil
	}
	if !reply.Success {
		return out, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, nil
	}
	if json.Unmarshal(reply.Model, &out) != nil {
		return out, nil, errResponse
	}
	return out, nil, nil
}

func (a *Adapter) setNotification(ctx context.Context, s site, kind string, wanted notification) (*v1.Issue, error) {
	reply, status, err := a.call(ctx, s, "/site/notifications/"+kind+"/update", wanted)
	if err != nil {
		return nil, err
	}
	if issue := billing.StatusIssue(status); issue != nil {
		return issue, nil
	}
	if !reply.Success {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}, nil
	}
	return nil, nil
}

// SetTopicSubscription points the site's notifications at the address, or turns off those that point
// there. A site holds one address for each notification, so none is changed while any of them sends
// to another address.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	answered := func(issue *v1.Issue) (*v1.TopicSubscriptionResponse, error) {
		return &v1.TopicSubscriptionResponse{Issue: issue}, nil
	}
	if req.GetTopicId() != paymentsTopic {
		return answered(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED})
	}
	s, ok := siteOf(req.GetCredentials())
	if !ok {
		return answered(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
	}
	present := make([]notification, len(notificationTypes))
	for i, kind := range notificationTypes {
		found, issue, err := a.notification(ctx, s, kind)
		if err != nil || issue != nil {
			return &v1.TopicSubscriptionResponse{Issue: issue}, err
		}
		if req.GetActive() && found.IsEnabled && found.Address != req.GetUrl() {
			return answered(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED})
		}
		present[i] = found
	}
	wanted := notification{IsEnabled: true, Address: req.GetUrl(), HTTPMethod: "POST", Encoding: "UTF8", Format: "CloudPayments"}
	response := &v1.TopicSubscriptionResponse{}
	if req.GetActive() {
		// The secret goes with every answer from here on: an address it signs for may be in use.
		response.VerificationSettings = map[string]string{secretSetting: s.secret}
	}
	for i, kind := range notificationTypes {
		change := wanted
		if !req.GetActive() {
			if !present[i].IsEnabled || present[i].Address != req.GetUrl() {
				continue
			}
			change = notification{}
		} else if present[i] == wanted {
			continue
		}
		issue, err := a.setNotification(ctx, s, kind, change)
		if err != nil {
			return nil, err
		}
		if issue != nil {
			response.Issue = issue
			break
		}
	}
	return response, nil
}
