// Package pusherbeams implements mobile push through Pusher Beams and reads its webhooks.
package pusherbeams

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

//go:embed pusherbeams.png
var logo []byte

//go:embed schema/account.json
var accountSchema string

const ID = "pusher-beams"

// The keys of a notification's custom data, which the customer's app reads. Beams has no field of its
// own for either, and apps in the field depend on these names.
const (
	linkKey  = "link"
	imageKey = "image_url"
)

// maxUserID is the longest user id Beams takes, in bytes.
// https://pusher.com/docs/beams/reference/publish-api/
const maxUserID = 164

var (
	// The instance id is part of the host name, so nothing but its exact form is accepted.
	instanceID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	secretKey  = regexp.MustCompile(`^[\x21-\x7e]+$`)
	publishID  = regexp.MustCompile(`^[\x21-\x7e]{1,256}$`)
)

type Adapter struct {
	client http.Client
}

// New creates an adapter for Pusher Beams.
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
		ProviderId: ID, DisplayName: "Pusher Beams", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Description:          "Send mobile push notifications through your Pusher Beams instance and receive delivery and open reports.",
		DocumentationUrl:     "https://getsphericon.com/docs/integrations/pusher-beams",
		Maturity:             v1.Maturity_MATURITY_BETA,
		Categories:           []*v1.Category{integrations.CategoryMessaging(), integrations.CategoryPush()},
		RequestHeaders:       []string{signatureHeader},
		Capabilities:         []v1.Capability{v1.Capability_CAPABILITY_MOBILE_PUSH_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_MOBILE_PUSH_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		AccountSchemaJson:    accountSchema,
		SetupSections: []*v1.SetupSection{
			{Title: "Connect your app", Body: "Add the Beams SDK to your iOS and Android apps. Sign each person in as an authenticated user, with the same user ID you send to, using a Beams Token made by your server. Delivery and open reports need iOS SDK 1.3.0 or Android SDK 1.4.0 and newer."},
			{Title: "Handle links and images", Body: "Your app must act on the custom data of a notification: open the address under the key " + linkKey + " when it is tapped, and show the picture at the key " + imageKey + ". On iOS the picture needs a notification service extension."},
			{Title: "Copy the keys", Body: "On the Keys tab of your instance, copy the instance ID and the secret key."},
			{Title: "Add the webhook (required)", Body: "Under Settings, choose Add a webhook. Enter the callback URL and your webhook secret, and select v1.PublishToUsersAttempt, v1.UserNotificationAcknowledgement and v1.UserNotificationOpen. Beams accepts a notification for a person with no device, and only the first of these events reports that it reached nobody."},
		},
	}
}

type alert struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

// publication is one notification in Apple's and Firebase's own payload formats, which Beams passes on.
// https://pusher.com/docs/beams/reference/publish-payloads/
type publication struct {
	Users []string `json:"users"`
	APNs  struct {
		APS struct {
			Alert alert `json:"alert"`
			// Lets the app's service extension change the notification, as to attach a picture.
			// https://developer.apple.com/documentation/usernotifications/modifying-content-in-newly-delivered-notifications
			MutableContent int `json:"mutable-content,omitempty"`
		} `json:"aps"`
		Data map[string]string `json:"data,omitempty"`
	} `json:"apns"`
	FCM struct {
		Notification struct {
			alert
			// https://firebase.google.com/docs/reference/fcm/rest/v1/projects.messages#Notification
			Image string `json:"image,omitempty"`
		} `json:"notification"`
		Data map[string]string `json:"data,omitempty"`
	} `json:"fcm"`
}

func newPublication(req *v1.SendMobilePushRequest) publication {
	out := publication{Users: []string{req.GetTo()}}
	shown := alert{Title: req.GetTitle(), Body: req.GetText()}
	out.APNs.APS.Alert, out.FCM.Notification.alert = shown, shown
	data := map[string]string{}
	if link := req.GetLink(); link != "" {
		data[linkKey] = link
	}
	if image := req.GetImageUrl(); image != "" {
		data[imageKey] = image
		out.APNs.APS.MutableContent = 1
		out.FCM.Notification.Image = image
	}
	out.APNs.Data, out.FCM.Data = data, data
	return out
}

func (a *Adapter) SendMobilePush(ctx context.Context, req *v1.SendMobilePushRequest) (*v1.SendMobilePushResponse, error) {
	instance, key := req.GetCredentials()["instanceId"], req.GetCredentials()["secretKey"]
	if req.GetSettingsVersion() != 1 || !instanceID.MatchString(instance) || len(key) > 4096 || !secretKey.MatchString(key) {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	if req.GetTo() == "" || len(req.GetTo()) > maxUserID {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, v1.FailureKind_FAILURE_KIND_DESTINATION), nil
	}
	payload, err := json.Marshal(newPublication(req))
	if err != nil {
		return nil, err
	}
	status, body, err := a.publish(ctx, instance, key, payload)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if status >= 400 && status < 500 && status != http.StatusRequestTimeout {
		kind := refusalKind(status, body)
		return refused(diagnostic(kind), kind), nil
	}
	var accepted struct {
		PublishID string `json:"publishId"`
	}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &accepted) != nil || !publishID.MatchString(accepted.PublishID) {
		return &v1.SendMobilePushResponse{
			Outcome:    v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED,
			Diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
		}, nil
	}
	return &v1.SendMobilePushResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, MessageId: accepted.PublishID}, nil
}

// publish posts to the users endpoint of the instance's own host. A status is returned even when
// the body cannot be read.
func (a *Adapter) publish(ctx context.Context, instance, key string, payload []byte) (int, []byte, error) {
	address := "https://" + instance + ".pushnotifications.pusher.com/publish_api/v1/instances/" + instance + "/publishes/users"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() {
		// The body is read-only; a failed Close loses nothing.
		_ = resp.Body.Close()
	}()
	// A longer body is cut off and then does not parse.
	const maxResponse = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	return resp.StatusCode, body, err
}

// refusalKind classifies a refused publish by its status, the only code Beams gives. None of them
// speaks of the recipient. https://pusher.com/docs/beams/reference/publish-api/
func refusalKind(status int, body []byte) v1.FailureKind {
	switch status {
	case http.StatusBadRequest:
		var refusal struct {
			Description string `json:"description"`
		}
		if json.Unmarshal(body, &refusal) == nil && strings.Contains(refusal.Description, "too large") {
			return v1.FailureKind_FAILURE_KIND_CONTENT
		}
		return v1.FailureKind_FAILURE_KIND_VALIDATION
	case http.StatusUnprocessableEntity:
		return v1.FailureKind_FAILURE_KIND_VALIDATION
	// 404 is an instance that does not exist: no send of the account can succeed.
	case http.StatusUnauthorized, http.StatusNotFound:
		return v1.FailureKind_FAILURE_KIND_AUTHENTICATION
	case http.StatusPaymentRequired:
		return v1.FailureKind_FAILURE_KIND_QUOTA
	case http.StatusTooManyRequests:
		return v1.FailureKind_FAILURE_KIND_THROTTLED
	default:
		return v1.FailureKind_FAILURE_KIND_UNSPECIFIED
	}
}

func diagnostic(kind v1.FailureKind) v1.Diagnostic {
	switch kind {
	case v1.FailureKind_FAILURE_KIND_AUTHENTICATION:
		return v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED
	case v1.FailureKind_FAILURE_KIND_QUOTA:
		return v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED
	case v1.FailureKind_FAILURE_KIND_THROTTLED:
		return v1.Diagnostic_DIAGNOSTIC_THROTTLED
	default:
		return v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED
	}
}

func refused(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendMobilePushResponse {
	return &v1.SendMobilePushResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
}
