// Package onesignal implements OneSignal mobile push sending and delivery events.
package onesignal

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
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
	client http.Client
}

// New creates an adapter for OneSignal's API.
func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: c}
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
			{Title: "Copy the keys", Body: "In the OneSignal dashboard, under Settings, Keys & IDs, copy the App ID and create an app API key. An organization key cannot send."},
			{Title: "Add an event stream", Body: "Under Data, Event streams, add a stream with the method POST and the callback URL of the sender. Add the header Authorization with the value Bearer, a space and your webhook token. Select the push events Received, Clicked, Failed and Unsubscribed. Received needs a paid OneSignal plan, and each plan limits the events of a month."},
			{Title: "Set the event body", Body: "Choose the custom body and paste it as it is:\n" + eventTemplate},
		},
	}
}

// request calls OneSignal. A refusal keeps the body and the headers.
func (a *Adapter) request(ctx context.Context, key, method, path string, payload []byte) (int, http.Header, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint+path, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Authorization", "Key "+key)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() {
		// The body is read-only; a failed Close loses nothing.
		_ = resp.Body.Close()
	}()
	const maxResponse = 512 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(body) > maxResponse {
		return resp.StatusCode, resp.Header, nil, errors.New("cannot read provider response")
	}
	return resp.StatusCode, resp.Header, body, nil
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
	credentials := req.GetCredentials()
	if !validAccount(credentials) || req.GetSettingsVersion() != 1 || req.GetTo() == "" || req.GetTitle() == "" || req.GetText() == "" {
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
	payload, _ := json.Marshal(notification)
	status, header, body, err := a.request(ctx, credentials["apiKey"], http.MethodPost, "notifications?c=push", payload)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// A conflict is a request OneSignal may already have taken.
	if status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusConflict {
		return refusal(status, header), nil
	}
	var answer struct {
		ID     *string         `json:"id"`
		Errors json.RawMessage `json:"errors"`
	}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &answer) != nil || answer.ID == nil {
		return &v1.SendMobilePushResponse{
			Outcome:    v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED,
			Diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
		}, nil
	}
	// An empty id says that nothing was sent, whatever the status.
	// https://documentation.onesignal.com/reference/create-message
	if *answer.ID == "" {
		if unreachable(answer.Errors) {
			return refused(v1.Diagnostic_DIAGNOSTIC_RECIPIENT_UNREACHABLE, v1.FailureKind_FAILURE_KIND_DESTINATION), nil
		}
		return refused(v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.FailureKind_FAILURE_KIND_UNSPECIFIED), nil
	}
	return &v1.SendMobilePushResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, MessageId: *answer.ID}, nil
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

// refusal classifies a refused send by its status; OneSignal gives no error codes.
func refusal(status int, header http.Header) *v1.SendMobilePushResponse {
	switch status {
	case http.StatusBadRequest, http.StatusNotFound:
		return refused(v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.FailureKind_FAILURE_KIND_VALIDATION)
	case http.StatusUnauthorized:
		return refused(v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION)
	case http.StatusForbidden:
		return refused(v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, v1.FailureKind_FAILURE_KIND_PERMISSION)
	case http.StatusTooManyRequests:
		out := refused(v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED)
		if seconds, err := strconv.ParseInt(header.Get("Retry-After"), 10, 32); err == nil && seconds > 0 {
			out.RetryAfterSeconds = int32(seconds)
		}
		return out
	default:
		return refused(v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.FailureKind_FAILURE_KIND_UNSPECIFIED)
	}
}
