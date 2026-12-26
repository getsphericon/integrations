package meta

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/hookownership"
	"github.com/getsphericon/sphericon/libs/whatsapp"
)

// Meta keeps two callback addresses for a sender: the number's alternate callback, which takes the
// messages field, and the app's, which takes everything else. A request with a sender's settings is
// about the number's, one without them about the app's.

// ConfigureHook registers or releases one of the two addresses, and writes only over an address that
// is free or the caller's.
func (a *Adapter) ConfigureHook(ctx context.Context, req *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error) {
	if req.GetProviderId() != ID || req.GetSettingsVersion() != settingsVersion {
		return &v1.ConfigureHookResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	var reply *v1.ConfigureHookResponse
	if len(req.GetSettings()) == 0 {
		reply = a.configureApp(ctx, req)
	} else {
		reply = a.configureNumber(ctx, req)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return reply, nil
}

// InspectHook reads one of the two addresses.
func (a *Adapter) InspectHook(ctx context.Context, req *v1.InspectHookRequest) (*v1.InspectHookResponse, error) {
	if req.GetProviderId() != ID || req.GetSettingsVersion() != settingsVersion {
		return &v1.InspectHookResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	reply := a.inspect(ctx, req.GetCredentials(), req.GetSettings())
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return reply, nil
}

func (a *Adapter) inspect(ctx context.Context, credentials, settings map[string]string) *v1.InspectHookResponse {
	if len(settings) == 0 {
		current, issue, code := a.appSubscription(ctx, credentials)
		return &v1.InspectHookResponse{Url: current.CallbackURL, Issue: issue, ErrorCode: code}
	}
	_, current, issue, code := a.numberWebhook(ctx, credentials, settings)
	return &v1.InspectHookResponse{
		Url: current.PhoneNumber, Issue: issue, ErrorCode: code,
		// The number's own address comes before the Messaging account's.
		HeldElsewhere: current.PhoneNumber == "" && current.BusinessAccount != "",
	}
}

func (a *Adapter) numberWebhook(ctx context.Context, credentials, settings map[string]string) (sender, whatsapp.NumberWebhook, v1.CheckIssue, int32) {
	var none whatsapp.NumberWebhook
	token := credentials["accessToken"]
	if token == "" {
		return sender{}, none, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, 0
	}
	from, ok := senderOf(settings)
	if !ok {
		return sender{}, none, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, 0
	}
	current, err := a.client.NumberWebhook(ctx, token, from.phoneNumberID)
	if err != nil {
		issue, code := hookIssue(err)
		return from, none, issue, code
	}
	return from, current, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, 0
}

func (a *Adapter) configureNumber(ctx context.Context, req *v1.ConfigureHookRequest) *v1.ConfigureHookResponse {
	from, current, issue, code := a.numberWebhook(ctx, req.GetCredentials(), req.GetSettings())
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ConfigureHookResponse{Issue: issue, ErrorCode: code}
	}
	// Subscribing the app removes the Messaging account's address, so it must be free or the caller's.
	account := current.BusinessAccount
	accountForeign := account != "" && account != req.GetUrl() && account != req.GetPreviousUrl()
	if result := hookownership.WithoutWrite(req, current.PhoneNumber, current.PhoneNumber == "" && accountForeign); result != nil {
		return result
	}
	token := req.GetCredentials()["accessToken"]
	if req.GetAction() == v1.HookAction_HOOK_ACTION_RELEASE {
		return released(a.client.SetNumberWebhook(ctx, token, from.phoneNumberID, whatsapp.Callback{}))
	}
	if req.GetSecret() == "" {
		return &v1.ConfigureHookResponse{Issue: v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED}
	}
	// A number that has its own address already is subscribed: it moves without removing the other.
	if !accountForeign {
		if err := a.client.SubscribeApp(ctx, token, from.messagingAccountID); err != nil {
			return registration(err)
		}
	}
	return registration(a.client.SetNumberWebhook(ctx, token, from.phoneNumberID,
		whatsapp.Callback{URL: req.GetUrl(), VerifyToken: req.GetSecret()}))
}

// appSubscription reads the app's subscription to WhatsApp, the zero value when it has none.
func (a *Adapter) appSubscription(ctx context.Context, credentials map[string]string) (whatsapp.AppSubscription, v1.CheckIssue, int32) {
	var none whatsapp.AppSubscription
	appID, secret := credentials["appId"], credentials["appSecret"]
	if !objectID.MatchString(appID) || secret == "" {
		return none, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, 0
	}
	subscriptions, err := a.client.AppSubscriptions(ctx, whatsapp.AppToken(appID, secret), appID)
	if err != nil {
		issue, code := hookIssue(err)
		return none, issue, code
	}
	for _, subscription := range subscriptions {
		if subscription.Object == whatsapp.ObjectBusinessAccount {
			return subscription, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, 0
		}
	}
	return none, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, 0
}

func (a *Adapter) configureApp(ctx context.Context, req *v1.ConfigureHookRequest) *v1.ConfigureHookResponse {
	credentials := req.GetCredentials()
	current, issue, code := a.appSubscription(ctx, credentials)
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ConfigureHookResponse{Issue: issue, ErrorCode: code}
	}
	// The subscription is replaced as a whole, so it keeps the fields it has.
	fields := slices.Clone(current.Fields)
	for _, field := range []string{whatsapp.FieldMessages, whatsapp.FieldUserPreferences} {
		if !slices.Contains(fields, field) {
			fields = append(fields, field)
		}
	}
	// The caller's address is written again when it would not deliver what is needed.
	incomplete := req.GetAction() == v1.HookAction_HOOK_ACTION_REGISTER && current.CallbackURL == req.GetUrl() &&
		(!current.Active || len(fields) != len(current.Fields))
	if !incomplete {
		if result := hookownership.WithoutWrite(req, current.CallbackURL, false); result != nil {
			return result
		}
	}
	appID := credentials["appId"]
	token := whatsapp.AppToken(appID, credentials["appSecret"])
	if req.GetAction() == v1.HookAction_HOOK_ACTION_RELEASE {
		return released(a.unsubscribeApp(ctx, token, appID))
	}
	verifyToken := credentials["verifyToken"]
	if verifyToken == "" {
		return &v1.ConfigureHookResponse{Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS}
	}
	return registration(a.client.SubscribeAppWebhooks(ctx, token, appID,
		whatsapp.Callback{URL: req.GetUrl(), VerifyToken: verifyToken}, fields...))
}

// unsubscribeApp removes the app's subscription to WhatsApp. The client library has no call that
// does, so this one request is made here. Its failures are the library's, so they read as the
// library's calls do.
func (a *Adapter) unsubscribeApp(ctx context.Context, appToken, appID string) error {
	target := a.graphURL + "/" + appID + "/subscriptions?" + url.Values{"object": {whatsapp.ObjectBusinessAccount}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, target, nil)
	if err != nil {
		return &whatsapp.TransportError{Err: err}
	}
	req.Header.Set("Authorization", "Bearer "+appToken)
	resp, err := a.appClient.Do(req)
	if err != nil {
		return &whatsapp.TransportError{Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	var answer struct {
		Success bool `json:"success"`
		Error   struct {
			Code *int `json:"code"`
		} `json:"error"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&answer)
	switch {
	case err == nil && resp.StatusCode == http.StatusOK && answer.Success:
		return nil
	case err == nil && answer.Error.Code != nil:
		return &whatsapp.APIError{Status: resp.StatusCode, Code: *answer.Error.Code}
	default:
		return &whatsapp.ResponseError{Status: resp.StatusCode, Err: errors.New("the answer does not confirm the change")}
	}
}

// registration answers a write of an address. A refusal that is neither the credentials' nor passing
// is no issue: the caller shows the address and verify token to paste instead.
func registration(err error) *v1.ConfigureHookResponse {
	if err == nil {
		return &v1.ConfigureHookResponse{Registered: true}
	}
	issue, code := hookIssue(err)
	if issue == v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED || issue == v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED {
		issue = v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
	}
	return &v1.ConfigureHookResponse{Issue: issue, ErrorCode: code}
}

// released answers a release. No issue says it is done, so every failure is one.
func released(err error) *v1.ConfigureHookResponse {
	if err == nil {
		return &v1.ConfigureHookResponse{}
	}
	issue, code := hookIssue(err)
	return &v1.ConfigureHookResponse{Issue: issue, ErrorCode: code}
}

// hookIssue names the failure of a call about a callback address as a check of the sender does.
func hookIssue(err error) (v1.CheckIssue, int32) {
	report := checkFailure(err, true)
	issue := report.GetIssue()
	if features := report.GetFeatures(); len(features) > 0 {
		issue = features[0].GetIssue()
	}
	var refused *whatsapp.APIError
	if errors.As(err, &refused) {
		return issue, int32(refused.Code)
	}
	return issue, 0
}
