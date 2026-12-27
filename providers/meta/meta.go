// Package meta implements WhatsApp marketing sending and webhooks through
// Meta's WhatsApp Business Cloud API.
package meta

import (
	_ "embed"
	"net/http"
	"regexp"
	"strings"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/sphericon/libs/whatsapp"
)

//go:embed meta.png
var logo string

//go:embed schema/account.json
var accountSchema string

//go:embed schema/whatsapp_send.json
var whatsAppSendSchema string

const ID = "meta"

// settingsVersion 2 moved the number out of the account and into the sender's settings.
const settingsVersion = 2

// objectID matches the ids Meta gives apps, WhatsApp Business accounts and phone numbers.
var objectID = regexp.MustCompile(`^[0-9]{1,32}$`)

type Adapter struct {
	client *whatsapp.Client
	// service and graphURL serve the one request the client library has no call for.
	service  *exchange.Service
	graphURL string
}

// New uses Meta's production Graph API unless a fixture endpoint, without the API version, is
// supplied.
func New(client *http.Client, baseURL string) integrations.Provider {
	if client == nil {
		client = http.DefaultClient
	}
	if baseURL == "" {
		baseURL = whatsapp.DefaultBaseURL
	}
	adapter := &Adapter{
		client:   whatsapp.New(client, baseURL),
		service:  exchange.New(client),
		graphURL: strings.TrimRight(baseURL, "/") + "/" + whatsapp.APIVersion,
	}
	return integrations.Provider{Manifest: adapter.Manifest(), WhatsApp: adapter, WhatsAppTemplates: adapter, Callbacks: adapter, Hooks: adapter, Connection: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "WhatsApp (Meta Cloud API)",
		SettingsVersion: settingsVersion, SettingsVersionsRead: []uint32{settingsVersion},
		Description:      "Send approved WhatsApp marketing templates and receive delivery reports, replies and marketing preference changes through Meta's Cloud API.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/whatsapp",
		Maturity:         v1.Maturity_MATURITY_BETA,
		Categories:       []*v1.Category{integrations.CategoryMessaging(), integrations.CategoryChat()},
		RequestHeaders:   []string{signatureHeader},
		Capabilities: []v1.Capability{
			v1.Capability_CAPABILITY_WHATSAPP_SEND, v1.Capability_CAPABILITY_WHATSAPP_TEMPLATES,
			v1.Capability_CAPABILITY_DELIVERY_CALLBACK, v1.Capability_CAPABILITY_HOOK_SETUP,
		},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_WHATSAPP_SEND},
		PeriodicSendQuota:    true,
		AccountSchemaJson:    accountSchema,
		UseSchemasJson:       map[string]string{v1.Capability_CAPABILITY_WHATSAPP_SEND.String(): whatsAppSendSchema},
	}
}

// sender is the business phone number of one use of an account.
type sender struct {
	phoneNumberID, messagingAccountID string
}

func senderOf(settings map[string]string) (sender, bool) {
	s := sender{phoneNumberID: settings["phoneNumberId"], messagingAccountID: settings["messagingAccountId"]}
	return s, objectID.MatchString(s.phoneNumberID) && objectID.MatchString(s.messagingAccountID)
}
