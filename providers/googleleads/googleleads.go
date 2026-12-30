// Package googleleads receives the leads of the lead forms of Google Ads, which Google posts to a
// webhook. There is no account and no API to call: a key of the Member's choice, repeated in each
// lead, tells that Google sent it.
package googleleads

import (
	_ "embed"
	"errors"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

//go:embed googleleads.png
var logo string

const (
	ID              = "google-lead-forms"
	SettingsVersion = 1

	keySetting = "webhookKey"
)

var errResponse = errors.New("invalid Google Ads lead")

type Adapter struct{}

func New() integrations.Provider {
	adapter := &Adapter{}
	return integrations.Provider{Manifest: adapter.Manifest(), Callbacks: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Google Ads lead forms", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryAdvertising()},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:               v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				SettingsSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["webhookKey"],"properties":{"webhookKey":{"type":"string","title":"Webhook key","description":"A long random value of your own. Enter the same one in the lead form's webhook settings in Google Ads.","minLength":16,"maxLength":128,"writeOnly":true}}}`,
			},
		},
		Description:      "Receive the leads of your Google Ads lead forms as they come in.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/google-lead-forms",
		SetupSections: []*v1.SetupSection{
			{Title: "Ask for the email address", Body: "A lead form needs the Email or Work email question: a lead without an email address is ignored. Answers to other questions are not read."},
			{Title: "Connect the webhook", Body: "Set a webhook key here and save. In Google Ads, edit the lead form asset, open Export leads from Google Ads, then Other data integration options, and under Webhook integration enter the address shown for this source and the same key."},
			{Title: "Send test data", Body: "Press the button that sends test data in the same place. Google Ads reports success; a test lead adds no person and no event."},
			{Title: "No marketing consent", Body: "Google sends no consent answer, so a lead receives no marketing email until you record their consent."},
		},
	}
}
