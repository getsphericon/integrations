// Package catalog assembles the external providers shipped with integrations.
package catalog

import (
	"fmt"
	"net/http"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/acuity"
	"github.com/getsphericon/integrations/providers/amocrm"
	"github.com/getsphericon/integrations/providers/awssms"
	"github.com/getsphericon/integrations/providers/bigcommerce"
	"github.com/getsphericon/integrations/providers/bird"
	"github.com/getsphericon/integrations/providers/bitrix24"
	"github.com/getsphericon/integrations/providers/calcom"
	"github.com/getsphericon/integrations/providers/calendly"
	"github.com/getsphericon/integrations/providers/chargebee"
	"github.com/getsphericon/integrations/providers/cloudpayments"
	"github.com/getsphericon/integrations/providers/dialog360"
	"github.com/getsphericon/integrations/providers/eventbrite"
	"github.com/getsphericon/integrations/providers/getcourse"
	"github.com/getsphericon/integrations/providers/googleads"
	"github.com/getsphericon/integrations/providers/googleleads"
	"github.com/getsphericon/integrations/providers/helpscout"
	"github.com/getsphericon/integrations/providers/hubspot"
	"github.com/getsphericon/integrations/providers/infobip"
	"github.com/getsphericon/integrations/providers/insales"
	"github.com/getsphericon/integrations/providers/intercom"
	"github.com/getsphericon/integrations/providers/jotform"
	"github.com/getsphericon/integrations/providers/judgeme"
	"github.com/getsphericon/integrations/providers/kajabi"
	"github.com/getsphericon/integrations/providers/magento"
	"github.com/getsphericon/integrations/providers/meta"
	"github.com/getsphericon/integrations/providers/metaads"
	"github.com/getsphericon/integrations/providers/metaleads"
	"github.com/getsphericon/integrations/providers/onesignal"
	"github.com/getsphericon/integrations/providers/paddle"
	"github.com/getsphericon/integrations/providers/pipedrive"
	"github.com/getsphericon/integrations/providers/plivo"
	"github.com/getsphericon/integrations/providers/postgres"
	"github.com/getsphericon/integrations/providers/pusherbeams"
	"github.com/getsphericon/integrations/providers/recurly"
	"github.com/getsphericon/integrations/providers/retailcrm"
	"github.com/getsphericon/integrations/providers/rudderstack"
	"github.com/getsphericon/integrations/providers/salesforce"
	"github.com/getsphericon/integrations/providers/segment"
	"github.com/getsphericon/integrations/providers/ses"
	"github.com/getsphericon/integrations/providers/shopify"
	"github.com/getsphericon/integrations/providers/sinch"
	"github.com/getsphericon/integrations/providers/smsc"
	"github.com/getsphericon/integrations/providers/smsru"
	"github.com/getsphericon/integrations/providers/smtp"
	"github.com/getsphericon/integrations/providers/square"
	"github.com/getsphericon/integrations/providers/squarespace"
	"github.com/getsphericon/integrations/providers/stripe"
	"github.com/getsphericon/integrations/providers/tally"
	"github.com/getsphericon/integrations/providers/teachable"
	"github.com/getsphericon/integrations/providers/telegram"
	"github.com/getsphericon/integrations/providers/telegramads"
	"github.com/getsphericon/integrations/providers/telnyx"
	"github.com/getsphericon/integrations/providers/tilda"
	"github.com/getsphericon/integrations/providers/twilio"
	"github.com/getsphericon/integrations/providers/typeform"
	"github.com/getsphericon/integrations/providers/vkads"
	"github.com/getsphericon/integrations/providers/vonage"
	"github.com/getsphericon/integrations/providers/webflow"
	"github.com/getsphericon/integrations/providers/wix"
	"github.com/getsphericon/integrations/providers/woocommerce"
	"github.com/getsphericon/integrations/providers/workflows"
	"github.com/getsphericon/integrations/providers/yandexaudience"
	"github.com/getsphericon/integrations/providers/zendesk"
)

// Options supplies deployment overrides. The zero value uses each adapter's defaults.
type Options struct {
	// HTTPClient supplies transport for operator-selected and bundled endpoints.
	// Instrumented clients must redact URLs and omit destination attributes.
	HTTPClient *http.Client

	// AccountHTTPClient overrides the guarded default for adapters whose
	// endpoints can come from account settings. A supplied client must enforce
	// the caller's private-destination policy and redact destination telemetry.
	AccountHTTPClient *http.Client

	// ProviderOptions is a JSON object keyed by Provider ID. Its nested options
	// are validated before the catalog is built. An empty string uses defaults.
	ProviderOptions string
}

// New builds a registry of the bundled providers and any additional external
// adapters. Callers apply their availability policy at the executor boundary.
func New(options Options, additional ...integrations.Provider) (*integrations.Registry, error) {
	deployment, err := parseDeploymentOptions(options.ProviderOptions)
	if err != nil {
		return nil, err
	}
	registry := integrations.NewRegistry()
	providers := []integrations.Provider{
		acuity.New(options.HTTPClient),
		amocrm.New(options.HTTPClient),
		awssms.New(options.HTTPClient),
		bigcommerce.New(options.HTTPClient),
		bird.New(options.HTTPClient),
		bitrix24.New(options.HTTPClient),
		calcom.New(options.HTTPClient),
		calendly.New(options.HTTPClient),
		chargebee.New(options.HTTPClient),
		cloudpayments.New(options.HTTPClient),
		dialog360.New(options.HTTPClient),
		eventbrite.New(options.HTTPClient),
		getcourse.New(options.HTTPClient),
		googleads.New(options.HTTPClient),
		googleleads.New(),
		helpscout.New(options.HTTPClient),
		hubspot.New(options.HTTPClient),
		infobip.New(options.HTTPClient),
		insales.New(options.HTTPClient),
		intercom.New(options.HTTPClient),
		jotform.New(options.HTTPClient),
		judgeme.New(options.HTTPClient),
		kajabi.New(options.HTTPClient),
		magento.New(options.AccountHTTPClient),
		meta.New(options.HTTPClient, deployment.metaEndpoint),
		metaads.New(options.HTTPClient),
		metaleads.New(options.HTTPClient),
		onesignal.New(options.HTTPClient),
		paddle.New(options.HTTPClient),
		pipedrive.New(options.HTTPClient),
		plivo.New(options.HTTPClient, deployment.plivoEndpoint),
		postgres.New(deployment.postgresAllowPrivateHosts),
		pusherbeams.New(options.HTTPClient),
		recurly.New(options.HTTPClient),
		retailcrm.New(options.HTTPClient),
		rudderstack.New(),
		salesforce.New(options.HTTPClient),
		segment.New(),
		ses.New(options.AccountHTTPClient),
		shopify.New(options.HTTPClient),
		sinch.New(options.HTTPClient),
		smsc.New(options.HTTPClient),
		smsru.New(options.HTTPClient),
		smtp.New(smtp.Connection{}, deployment.smtpAllowPrivateHosts),
		smtp.NewBrevo(smtp.Connection{}, deployment.smtpAllowPrivateHosts),
		smtp.NewMailgun(smtp.Connection{}, deployment.smtpAllowPrivateHosts),
		smtp.NewMailjet(smtp.Connection{}, deployment.smtpAllowPrivateHosts),
		smtp.NewPostmark(smtp.Connection{}, deployment.smtpAllowPrivateHosts),
		smtp.NewResend(smtp.Connection{}, deployment.smtpAllowPrivateHosts),
		smtp.NewSendGrid(smtp.Connection{}, deployment.smtpAllowPrivateHosts),
		smtp.NewSMTP2GO(smtp.Connection{}, deployment.smtpAllowPrivateHosts),
		smtp.NewSocketLabs(smtp.Connection{}, deployment.smtpAllowPrivateHosts),
		smtp.NewUnisenderGo(smtp.Connection{}, deployment.smtpAllowPrivateHosts),
		square.New(options.HTTPClient),
		squarespace.New(options.HTTPClient),
		stripe.New(options.HTTPClient),
		tally.New(options.HTTPClient),
		teachable.New(options.HTTPClient),
		telegram.New(options.HTTPClient, deployment.telegramAPIURL),
		telegramads.New(options.HTTPClient),
		telnyx.New(options.HTTPClient),
		tilda.New(),
		twilio.New(options.HTTPClient, deployment.twilioEndpoint),
		typeform.New(options.HTTPClient),
		vkads.New(options.HTTPClient),
		vonage.New(options.HTTPClient, deployment.vonageEndpoint),
		webflow.New(options.HTTPClient),
		wix.New(options.HTTPClient),
		woocommerce.New(options.AccountHTTPClient),
		yandexaudience.New(options.HTTPClient),
		zendesk.New(options.HTTPClient),
	}
	providers = append(providers, workflows.Providers()...)
	providers = append(providers, additional...)
	for _, provider := range providers {
		manifest := provider.Manifest()
		for _, capability := range manifest.GetCapabilities() {
			if !implementsCapability(provider, capability) {
				return nil, fmt.Errorf("provider %q lacks the operations for %s", manifest.GetProviderId(), capability)
			}
		}
		if err := registry.Register(provider); err != nil {
			return nil, err
		}
	}
	return registry, nil
}

func implementsCapability(provider integrations.Provider, capability v1.Capability) bool {
	switch capability {
	case v1.Capability_CAPABILITY_SMS_SEND:
		_, ok := provider.(integrations.SMSProvider)
		return ok
	case v1.Capability_CAPABILITY_DELIVERY_CALLBACK:
		_, ok := provider.(integrations.CallbackExecutor)
		return ok
	case v1.Capability_CAPABILITY_TELEGRAM_BOT:
		_, ok := provider.(interface {
			integrations.TelegramExecutor
			integrations.ConnectionChecker
			integrations.CallbackExecutor
		})
		return ok
	case v1.Capability_CAPABILITY_EMAIL_SEND:
		_, ok := provider.(integrations.EmailExecutor)
		return ok
	case v1.Capability_CAPABILITY_WHATSAPP_SEND:
		_, ok := provider.(integrations.WhatsAppExecutor)
		return ok
	case v1.Capability_CAPABILITY_WHATSAPP_TEMPLATES:
		_, ok := provider.(integrations.WhatsAppTemplateLister)
		return ok
	case v1.Capability_CAPABILITY_MOBILE_PUSH_SEND:
		_, ok := provider.(integrations.MobilePushExecutor)
		return ok
	case v1.Capability_CAPABILITY_HOOK_SETUP:
		// Registry.Register enforces that these operations and declarations are paired.
		return true
	default:
		return false
	}
}
