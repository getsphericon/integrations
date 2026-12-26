package integrations_test

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/amocrm"
	"github.com/getsphericon/integrations/providers/awssms"
	"github.com/getsphericon/integrations/providers/bird"
	"github.com/getsphericon/integrations/providers/bitrix24"
	"github.com/getsphericon/integrations/providers/cloudpayments"
	"github.com/getsphericon/integrations/providers/dialog360"
	"github.com/getsphericon/integrations/providers/getcourse"
	"github.com/getsphericon/integrations/providers/googleads"
	"github.com/getsphericon/integrations/providers/hubspot"
	"github.com/getsphericon/integrations/providers/infobip"
	"github.com/getsphericon/integrations/providers/insales"
	"github.com/getsphericon/integrations/providers/intercom"
	"github.com/getsphericon/integrations/providers/meta"
	"github.com/getsphericon/integrations/providers/metaads"
	"github.com/getsphericon/integrations/providers/metaleads"
	"github.com/getsphericon/integrations/providers/onesignal"
	"github.com/getsphericon/integrations/providers/pipedrive"
	"github.com/getsphericon/integrations/providers/plivo"
	"github.com/getsphericon/integrations/providers/pusherbeams"
	"github.com/getsphericon/integrations/providers/retailcrm"
	"github.com/getsphericon/integrations/providers/salesforce"
	"github.com/getsphericon/integrations/providers/ses"
	"github.com/getsphericon/integrations/providers/shopify"
	"github.com/getsphericon/integrations/providers/sinch"
	"github.com/getsphericon/integrations/providers/smsc"
	"github.com/getsphericon/integrations/providers/smsru"
	"github.com/getsphericon/integrations/providers/smtp"
	"github.com/getsphericon/integrations/providers/stripe"
	"github.com/getsphericon/integrations/providers/telegram"
	"github.com/getsphericon/integrations/providers/telegramads"
	"github.com/getsphericon/integrations/providers/telnyx"
	"github.com/getsphericon/integrations/providers/twilio"
	"github.com/getsphericon/integrations/providers/typeform"
	"github.com/getsphericon/integrations/providers/vkads"
	"github.com/getsphericon/integrations/providers/vonage"
	"github.com/getsphericon/integrations/providers/woocommerce"
	"github.com/getsphericon/integrations/providers/yandexaudience"
	"github.com/getsphericon/integrations/providers/zendesk"
)

type setupSchema struct {
	Schema     string `json:"$schema"`
	Required   []string
	Properties map[string]struct {
		Description string
		Default     string
		Enum        []string
		OneOf       []struct{ Const, Title string }
		Examples    []string
		Labels      map[string]string `json:"x-labels"`
	}
}

const draft202012 = "https://json-schema.org/draft/2020-12/schema"

// compileSetupSchema fails the test unless a JSON Schema 2020-12 validator accepts the schema, so a
// caller can compile it with any standard implementation.
func compileSetupSchema(t *testing.T, raw string) {
	t.Helper()
	document, err := jsonschema.UnmarshalJSON(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("setup.json", document); err != nil {
		t.Fatal(err)
	}
	if _, err := compiler.Compile("setup.json"); err != nil {
		t.Errorf("the schema does not compile as JSON Schema 2020-12: %v", err)
	}
}

func readSetupSchema(t *testing.T, raw string) setupSchema {
	t.Helper()
	var schema setupSchema
	if err := json.Unmarshal([]byte(raw), &schema); err != nil {
		t.Fatal(err)
	}
	return schema
}

// A person fills these fields from another service's dashboard, so each says what it is and
// where to find it, and each listed choice has a name.
func TestSetupFieldsExplainThemselves(t *testing.T) {
	for name, manifest := range map[string]*integrationv1.ProviderManifest{
		"salesforce":   salesforce.New(nil).Manifest(),
		"pipedrive":    pipedrive.New(nil).Manifest(),
		"typeform":     typeform.New(nil).Manifest(),
		"meta ads":     metaads.New(nil).Manifest(),
		"meta leads":   metaleads.New(nil).Manifest(),
		"hubspot":      hubspot.New(nil).Manifest(),
		"infobip":      infobip.New(nil).Manifest(),
		"360dialog":    dialog360.New(nil).Manifest(),
		"aws sms":      awssms.New(nil).Manifest(),
		"bird":         bird.New(nil).Manifest(),
		"onesignal":    onesignal.New(nil).Manifest(),
		"pusher beams": pusherbeams.New(nil).Manifest(),
		"sinch":        sinch.New(nil).Manifest(),
		"intercom":     intercom.New(nil).Manifest(),
		"telnyx":       telnyx.New(nil).Manifest(),
		"google ads":   googleads.New(nil).Manifest(),
		"meta":         meta.New(nil, "").Manifest(), "plivo": plivo.New(nil, "").Manifest(), "ses": ses.New(nil).Manifest(), "shopify": shopify.New(nil).Manifest(),
		"smtp":         smtp.New(smtp.Connection{}, false).Manifest(),
		"private smtp": smtp.New(smtp.Connection{}, true).Manifest(),
		"mailgun":      smtp.NewMailgun(smtp.Connection{}, false).Manifest(),
		"postmark":     smtp.NewPostmark(smtp.Connection{}, false).Manifest(),
		"brevo":        smtp.NewBrevo(smtp.Connection{}, false).Manifest(),
		"resend":       smtp.NewResend(smtp.Connection{}, false).Manifest(),
		"sendgrid":     smtp.NewSendGrid(smtp.Connection{}, false).Manifest(),
		"mailjet":      smtp.NewMailjet(smtp.Connection{}, false).Manifest(),
		"smtp2go":      smtp.NewSMTP2GO(smtp.Connection{}, false).Manifest(),
		"socketlabs":   smtp.NewSocketLabs(smtp.Connection{}, false).Manifest(),
		"stripe":       stripe.New(nil).Manifest(),
		"telegram":     telegram.New(nil, "").Manifest(), "twilio": twilio.New(nil, "").Manifest(), "vonage": vonage.New(nil, "").Manifest(),
		"woocommerce":   woocommerce.New(nil).Manifest(),
		"zendesk":       zendesk.New(nil).Manifest(),
		"unisender-go":  smtp.NewUnisenderGo(smtp.Connection{}, false).Manifest(),
		"amocrm":        amocrm.New(nil).Manifest(),
		"bitrix24":      bitrix24.New(nil).Manifest(),
		"cloudpayments": cloudpayments.New(nil).Manifest(),
		"getcourse":     getcourse.New(nil).Manifest(),
		"insales":       insales.New(nil).Manifest(),
		"retailcrm":     retailcrm.New(nil).Manifest(),
		"smsc":          smsc.New(nil).Manifest(),
		"smsru":         smsru.New(nil).Manifest(),
		"vk ads":        vkads.New(nil).Manifest(),
		"telegram ads":  telegramads.New(nil).Manifest(),
		"yandex":        yandexaudience.New(nil).Manifest(),
	} {
		t.Run(name, func(t *testing.T) {
			if manifest.GetDocumentationUrl() == "" {
				t.Error("the manifest links to no setup guide")
			}
			for field, definition := range readSetupSchema(t, manifest.GetAccountSchemaJson()).Properties {
				if definition.Description == "" {
					t.Errorf("account field %s has no description", field)
				}
			}
			for _, raw := range append(slices.Collect(maps.Values(manifest.GetUseSchemasJson())), manifest.GetAccountSchemaJson()) {
				schema := readSetupSchema(t, raw)
				if schema.Schema != draft202012 {
					t.Errorf("the schema declares %q, not JSON Schema 2020-12", schema.Schema)
				}
				compileSetupSchema(t, raw)
				for field, definition := range schema.Properties {
					if len(definition.Enum) != 0 {
						t.Errorf("%s: a closed list names its values with oneOf, not enum", field)
					}
					choices := slices.Clone(definition.Examples)
					for _, choice := range definition.OneOf {
						if choice.Const == "" || choice.Title == "" {
							t.Errorf("%s: choice %q has no const or title", field, choice.Const)
						}
						choices = append(choices, choice.Const)
					}
					for _, example := range definition.Examples {
						if definition.Labels[example] == "" {
							t.Errorf("%s: example %q has no label", field, example)
						}
					}
					if len(definition.Labels) != len(definition.Examples) {
						t.Errorf("%s: labels name values that are not examples", field)
					}
					if definition.Default != "" && !slices.Contains(choices, definition.Default) {
						t.Errorf("%s: default %q is not offered", field, definition.Default)
					}
				}
			}
		})
	}
}
