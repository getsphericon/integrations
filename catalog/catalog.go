// Package catalog assembles the external providers shipped with integrations.
package catalog

import (
	"fmt"
	"net/http"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/meta"
	"github.com/getsphericon/integrations/providers/plivo"
	"github.com/getsphericon/integrations/providers/rudderstack"
	"github.com/getsphericon/integrations/providers/segment"
	"github.com/getsphericon/integrations/providers/ses"
	"github.com/getsphericon/integrations/providers/shopify"
	"github.com/getsphericon/integrations/providers/smtp"
	"github.com/getsphericon/integrations/providers/telegram"
	"github.com/getsphericon/integrations/providers/twilio"
	"github.com/getsphericon/integrations/providers/vonage"
	"github.com/getsphericon/integrations/providers/workflows"
)

// Options supplies deployment overrides. The zero value uses each adapter's defaults.
type Options struct {
	// HTTPClient serves Meta, Plivo, Shopify, Twilio and Vonage. An instrumented
	// client must omit full URLs from telemetry.
	HTTPClient *http.Client
	// TelegramHTTPClient serves requests whose URL paths carry bot credentials.
	// Any instrumentation must redact URLs and omit destination metric attributes.
	TelegramHTTPClient *http.Client
	// SESHTTPClient overrides the default transport that blocks private endpoints.
	// Supply a client only when it enforces the desired network policy.
	SESHTTPClient *http.Client

	VonageEndpoint        string
	TwilioEndpoint        string
	PlivoEndpoint         string
	TelegramAPIURL        string
	MetaEndpoint          string
	SMTPAllowPrivateHosts bool
}

// New builds a registry of the bundled providers and any additional external
// adapters. Callers apply their availability policy at the executor boundary.
func New(options Options, additional ...integrations.Provider) (*integrations.Registry, error) {
	registry := integrations.NewRegistry()
	providers := []integrations.Provider{
		meta.New(options.HTTPClient, options.MetaEndpoint),
		plivo.New(options.HTTPClient, options.PlivoEndpoint),
		rudderstack.New(),
		segment.New(),
		ses.New(options.SESHTTPClient),
		shopify.New(options.HTTPClient),
		smtp.New(smtp.Connection{}, options.SMTPAllowPrivateHosts),
		smtp.NewMailgun(smtp.Connection{}, options.SMTPAllowPrivateHosts),
		smtp.NewPostmark(smtp.Connection{}, options.SMTPAllowPrivateHosts),
		telegram.New(options.TelegramHTTPClient, options.TelegramAPIURL),
		twilio.New(options.HTTPClient, options.TwilioEndpoint),
		vonage.New(options.HTTPClient, options.VonageEndpoint),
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
		_, ok := provider.(integrations.TelegramExecutor)
		return ok
	case v1.Capability_CAPABILITY_EMAIL_SEND:
		_, ok := provider.(integrations.EmailExecutor)
		return ok
	case v1.Capability_CAPABILITY_COMMERCE_SYNC:
		_, ok := provider.(interface {
			integrations.CustomerReader
			integrations.OrderReader
		})
		return ok
	case v1.Capability_CAPABILITY_BUSINESS_EVENTS:
		_, ok := provider.(interface {
			integrations.CallbackExecutor
			integrations.OrderSubscriber
		})
		return ok
	case v1.Capability_CAPABILITY_EVENT_SOURCE:
		_, ok := provider.(integrations.EventSourceNormalizer)
		return ok
	case v1.Capability_CAPABILITY_WHATSAPP_SEND:
		_, ok := provider.(integrations.WhatsAppExecutor)
		return ok
	case v1.Capability_CAPABILITY_SMS_CALLBACK_SETUP, v1.Capability_CAPABILITY_HOOK_SETUP:
		// Registry.Register enforces that these operations and declarations are paired.
		return true
	case v1.Capability_CAPABILITY_HTTP_API_GUIDE:
		return true
	default:
		return false
	}
}
