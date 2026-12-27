// Package tilda receives the form submissions of a Tilda site, which Tilda posts to a webhook. There
// is no account and no API to read a submission back: a key of the Member's choice, sent in each
// submission, tells that Tilda sent it.
package tilda

import (
	_ "embed"
	"errors"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

//go:embed tilda.png
var logo string

const (
	ID              = "tilda"
	SettingsVersion = 1

	keySetting = "webhookKey"
)

var errResponse = errors.New("invalid Tilda submission")

type Adapter struct{}

func New() integrations.Provider {
	adapter := &Adapter{}
	return integrations.Provider{Manifest: adapter.Manifest(), Callbacks: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Tilda", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryForms()},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:               v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				SettingsSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["webhookKey"],"properties":{"webhookKey":{"type":"string","title":"Webhook key","description":"A long random value of your own. Enter it in Tilda's webhook settings as the value of an API key named webhookKey, sent by POST.","minLength":16,"maxLength":128,"writeOnly":true}}}`,
			},
		},
		Description:      "Receive the submissions of the forms of your Tilda site as they come in.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/tilda",
		SetupSections: []*v1.SetupSection{
			{Title: "Ask for the email address", Body: "A form needs an email field with the variable name Email: a submission without an email address is ignored. The fields named Name and Phone are read too."},
			{Title: "Connect the webhook", Body: "Set a webhook key here and save. In Tilda, open Site Settings, Forms, Webhook, enter the address shown for this source, add an API key named webhookKey with the same value, sent by POST. Leave Send JSON off, and save."},
			{Title: "Turn it on for the forms", Body: "Tick Webhook in the content settings of each form block and publish the page."},
			{Title: "What a submission tells", Body: "Only who sent it and which form it was: other fields, orders and payments are not read. Tilda tells no consent answer, so a person receives no marketing email until you record their consent."},
		},
	}
}
