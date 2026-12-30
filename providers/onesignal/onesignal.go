// Package onesignal implements OneSignal mobile push sending and delivery events.
package onesignal

import (
	"context"
	_ "embed"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
)

//go:embed onesignal.png
var logo []byte

//go:embed schema/account.json
var accountSchema string

const (
	ID       = "onesignal"
	endpoint = "https://api.onesignal.com/"
)

var (
	apiKey = regexp.MustCompile(`^[\x21-\x7e]+$`)
	uuid   = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
)

// validAccount tells whether the App ID names an app and the API key can be sent in a header.
func validAccount(credentials map[string]string) bool {
	key := credentials["apiKey"]
	return uuid.MatchString(credentials["appId"]) && len(key) <= 4096 && apiKey.MatchString(key)
}

type Adapter struct {
	service *exchange.Service
}

// New creates an adapter for OneSignal's API.
func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client)}
	return integrations.Provider{Manifest: adapter.Manifest(), MobilePush: adapter, Callbacks: adapter, Connection: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    logo,
		ProviderId: ID, DisplayName: "OneSignal", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Description:          "Send mobile push notifications through your OneSignal app and receive delivery and click events.",
		DocumentationUrl:     "https://getsphericon.com/docs/integrations/onesignal",
		Maturity:             v1.Maturity_MATURITY_BETA,
		Categories:           []*v1.Category{integrations.CategoryMessaging(), integrations.CategoryPush()},
		RequestHeaders:       []string{authorizationHeader},
		Capabilities:         []v1.Capability{v1.Capability_CAPABILITY_MOBILE_PUSH_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_MOBILE_PUSH_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		AccountSchemaJson:    accountSchema,
		SetupSections: []*v1.SetupSection{
			{Title: "Identify people in your app", Body: "Add the OneSignal SDK to your app and log each person in with your own ID of them as the External ID."},
			{Title: "Copy the keys", Body: "In the OneSignal dashboard, under Settings, API keys and IDs, copy the App ID and create an app API key. An organization key cannot send."},
			{Title: "Add an event stream", Body: "Under Data, Event streams, add a stream with the method POST and the callback URL of the sender. Add the header Authorization with the value Bearer, a space and your webhook token. Select the push events Received, Clicked, Failed and Unsubscribed. Received needs a paid OneSignal plan, and each plan limits the events of a month."},
			{Title: "Set the event body", Body: "Choose the custom body and paste it as it is:\n" + eventTemplate},
		},
	}
}

// call sends one request with the app's key and decodes a successful answer into output.
func (a *Adapter) call(ctx context.Context, key, method, path string, input, output any) (exchange.Answer, error) {
	request := a.service.Request(ctx).SetAuthScheme("Key").SetAuthToken(key)
	if input != nil {
		request.SetBody(input)
	}
	return a.service.Do(request, method, endpoint+path, output)
}

// literal makes Liquid, which OneSignal renders in the title, the text and the URLs, print s as it
// is. Every opening brace becomes an output of that brace, since a raw block would end at an
// endraw tag inside s.
// https://documentation.onesignal.com/docs/en/message-personalization#supported-fields-by-message-type
func literal(s string) string {
	return strings.ReplaceAll(s, "{", `{{ "{" }}`)
}

// literalURL percent-encodes the braces of an address, which Liquid then leaves alone.
func literalURL(raw string) string {
	return strings.NewReplacer("{", "%7B", "}", "%7D").Replace(raw)
}

func (a *Adapter) SendMobilePush(ctx context.Context, req *v1.SendMobilePushRequest) (*v1.SendMobilePushResponse, error) {
	credentials := req.GetAccount().GetCredentials().GetValues()
	if !validAccount(credentials) || req.GetAccount().GetSettingsVersion() != 1 || req.GetTo() == "" || req.GetTitle() == "" || req.GetText() == "" {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	// OneSignal requires an English entry, which it shows to every language it has no other entry for.
	notification := map[string]any{
		"app_id":          credentials["appId"],
		"target_channel":  "push",
		"include_aliases": map[string]any{"external_id": []string{req.GetTo()}},
		// Naming the app platforms leaves out the person's browsers, which OneSignal counts as push too.
		// https://documentation.onesignal.com/reference/push-notification
		"isIos": true, "isAndroid": true, "isHuawei": true, "isAdm": true,
		"headings": map[string]string{"en": literal(req.GetTitle())},
		"contents": map[string]string{"en": literal(req.GetText())},
	}
	if link := req.GetLink(); strings.HasPrefix(strings.ToLower(link), "https:") {
		notification["url"] = literalURL(link)
	} else if link != "" {
		notification["app_url"] = literalURL(link)
	}
	if image := req.GetImageUrl(); image != "" {
		notification["ios_attachments"] = map[string]string{"id": literalURL(image)}
		notification["big_picture"] = literalURL(image)
	}
	var reply struct {
		ID     *string         `json:"id"`
		Errors json.RawMessage `json:"errors"`
	}
	answer, err := a.call(ctx, credentials["apiKey"], http.MethodPost, "notifications?c=push", notification, &reply)
	if err != nil {
		return nil, err
	}
	if answer.Issue != nil || reply.ID == nil {
		failure := answer.Failure()
		if answer.Status == http.StatusNotFound {
			failure = failure.As(v1.FailureKind_FAILURE_KIND_VALIDATION)
		}
		return &v1.SendMobilePushResponse{
			Outcome: failure.Outcome, Diagnostic: failure.Diagnostic, FailureKind: failure.Kind, RetryAfter: failure.RetryAfter,
		}, nil
	}
	// An empty id says that nothing was sent, whatever the status.
	// https://documentation.onesignal.com/reference/create-message
	if *reply.ID == "" {
		if unreachable(reply.Errors) {
			return refused(v1.Diagnostic_DIAGNOSTIC_RECIPIENT_UNREACHABLE, v1.FailureKind_FAILURE_KIND_DESTINATION), nil
		}
		return refused(v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.FailureKind_FAILURE_KIND_UNSPECIFIED), nil
	}
	return &v1.SendMobilePushResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, MessageId: *reply.ID}, nil
}

// unreachable tells whether the errors of an unsent message name the person: nobody subscribed, or
// the External ID among the invalid aliases. OneSignal answers either a list or an object.
func unreachable(raw json.RawMessage) bool {
	var messages []string
	if json.Unmarshal(raw, &messages) == nil {
		return slices.Contains(messages, "All included players are not subscribed")
	}
	var named struct {
		InvalidAliases struct {
			ExternalID []string `json:"external_id"`
		} `json:"invalid_aliases"`
	}
	return json.Unmarshal(raw, &named) == nil && len(named.InvalidAliases.ExternalID) > 0
}

func refused(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendMobilePushResponse {
	return &v1.SendMobilePushResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
}
