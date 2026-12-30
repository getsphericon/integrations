package metaleads

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
)

const leadKind = "lead"

var signature = webhookhmac.Scheme{SignatureHeader: "X-Hub-Signature-256", Prefix: "sha256="}

// verifyToken is what Meta repeats when it checks the address. It follows from the app's secret, so
// there is no other value to make up and keep.
func verifyToken(appSecret string) string {
	mac := hmac.New(sha256.New, []byte(appSecret))
	mac.Write([]byte("sphericon lead webhook"))
	return hex.EncodeToString(mac.Sum(nil))
}

type subscription struct {
	Object string
	URL    string `json:"callback_url"`
}

// SetTopicSubscription points the app's Page webhook at the address and installs the app on the Page.
// Meta keeps one address per app for all Pages, so an address that is someone else's is left alone.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	refuse := func(issue *v1.Issue) (*v1.TopicSubscriptionResponse, error) {
		return &v1.TopicSubscriptionResponse{Issue: issue}, nil
	}
	if req.GetTopicId() != leadsTopic {
		return refuse(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED})
	}
	app, secret := req.GetVerificationSettings()[appSetting], req.GetVerificationSettings()[appSecretSetting]
	if !objectID.MatchString(app) || secret == "" {
		return refuse(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED})
	}
	appToken, appPath := app+"|"+secret, "/"+app+"/subscriptions"
	var present struct {
		Data []subscription `exchange:"required"`
	}
	answer, err := a.call(ctx, appToken, http.MethodGet, appPath, nil, &present)
	if err != nil || !answer.ok() {
		return &v1.TopicSubscriptionResponse{Issue: answer.issue()}, err
	}
	address := ""
	for _, item := range present.Data {
		if item.Object == "page" {
			address = item.URL
		}
	}
	if address != "" && address != req.GetUrl() {
		if req.GetActive() {
			return refuse(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED})
		}
		return &v1.TopicSubscriptionResponse{}, nil
	}
	credentials := req.GetAccount().GetCredentials().GetValues()
	p, answer, err := a.page(ctx, credentials[pageSetting], credentials[tokenSetting])
	if err != nil || (req.GetActive() && !answer.ok()) {
		return &v1.TopicSubscriptionResponse{Issue: answer.issue()}, err
	}
	pagePath := "/" + p.ID + "/subscribed_apps"
	if !req.GetActive() {
		if address != "" {
			ended, err := a.call(ctx, appToken, http.MethodDelete, appPath, url.Values{"object": {"page"}}, nil)
			if err != nil || !ended.ok() {
				return &v1.TopicSubscriptionResponse{Issue: ended.issue()}, err
			}
		}
		// Without the address nothing is sent any more, so a Page that can no longer be read keeps no one waiting.
		if !answer.ok() {
			return &v1.TopicSubscriptionResponse{}, nil
		}
		_, err := a.call(ctx, p.Token, http.MethodDelete, pagePath, nil, nil)
		return &v1.TopicSubscriptionResponse{}, err
	}
	for _, step := range []struct {
		token, path string
		params      url.Values
	}{
		{appToken, appPath, url.Values{
			"object": {"page"}, "callback_url": {req.GetUrl()}, "fields": {"leadgen"}, "include_values": {"true"}, "verify_token": {verifyToken(secret)},
		}},
		{p.Token, pagePath, url.Values{"subscribed_fields": {"leadgen"}}},
	} {
		answer, err := a.call(ctx, step.token, http.MethodPost, step.path, step.params, nil)
		if err != nil || !answer.ok() {
			return &v1.TopicSubscriptionResponse{Issue: answer.issue()}, err
		}
	}
	return &v1.TopicSubscriptionResponse{}, nil
}

// graphID is an id Meta writes as a number in a webhook and as a string elsewhere.
type graphID string

func (g *graphID) UnmarshalJSON(data []byte) error {
	*g = graphID(strings.Trim(string(data), `"`))
	return nil
}

type notification struct {
	Object string
	Entry  []struct {
		ID      graphID
		Changes []struct {
			Field string
			Value json.RawMessage
		}
	}
}

type leadgen struct {
	Lead graphID `json:"leadgen_id"`
	Page graphID `json:"page_id"`
}

func outcome(o v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: o}
}

// VerifyCallback answers Meta's check of the address and names each lead of a signed notification,
// which carries ids alone.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	secret := req.GetSettings()[appSecretSetting]
	switch req.GetMethod() {
	case http.MethodGet:
		return challenge(req.GetUrl(), secret), nil
	case http.MethodPost:
	default:
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	if !signature.Verify(req, secret, time.Time{}) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	var sent notification
	if json.Unmarshal(req.GetBody(), &sent) != nil {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	var references []*v1.NotificationReference
	seen, unreadable := map[graphID]bool{}, false
	for _, entry := range sent.Entry {
		for _, change := range entry.Changes {
			if sent.Object != "page" || change.Field != "leadgen" {
				continue
			}
			var lead leadgen
			unread := json.Unmarshal(change.Value, &lead) != nil
			if lead.Page == "" {
				lead.Page = entry.ID
			}
			// One lead that names nothing must not hold back the others, which Meta would repeat in vain.
			if unread || !objectID.MatchString(string(lead.Lead)) || !objectID.MatchString(string(lead.Page)) {
				unreadable = true
				continue
			}
			if seen[lead.Lead] {
				continue
			}
			seen[lead.Lead] = true
			references = append(references, &v1.NotificationReference{
				Kind: leadKind, Id: string(lead.Page) + "/" + string(lead.Lead), DeliveryId: "lead:" + string(lead.Lead),
			})
		}
	}
	switch {
	case len(references) == 0 && unreadable, len(references) > integrations.MaxNotificationReferences:
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	case len(references) == 0:
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	reply := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	reply.Result = &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{NotificationReferences: references}}
	reply.Acknowledgement = &v1.CallbackChallenge{StatusCode: http.StatusOK}
	return reply, nil
}

func challenge(address, secret string) *v1.VerifyCallbackResponse {
	link, err := url.Parse(address)
	if err != nil {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	query := link.Query()
	if query.Get("hub.mode") != "subscribe" || query.Get("hub.challenge") == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	if secret == "" || subtle.ConstantTimeCompare([]byte(query.Get("hub.verify_token")), []byte(verifyToken(secret))) != 1 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	reply := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	reply.Result = &v1.VerifyCallbackResponse_Challenge{Challenge: &v1.CallbackChallenge{Body: []byte(query.Get("hub.challenge")), ContentType: "text/plain"}}
	return reply
}
