package catalog_test

import (
	"maps"
	"slices"
	"testing"

	"github.com/getsphericon/integrations/catalog"
)

// The headers each bundled adapter reads of a callback. An executor hands an adapter no other, so
// one that is missing here fails that adapter's callback tests too.
func TestBundledAdaptersDeclareTheHeadersTheyRead(t *testing.T) {
	sendgrid := []string{"X-Twilio-Email-Event-Webhook-Timestamp", "X-Twilio-Email-Event-Webhook-Signature"}
	resend := []string{"svix-signature", "svix-id", "svix-timestamp"}
	want := map[string][]string{
		"360dialog": {"x-360dialog-signature"}, "bird": {"webhook-signature", "webhook-id", "webhook-timestamp"},
		"mailjet": {"Authorization"}, "smtp2go": {"Authorization"},
		"onesignal": {"Authorization"}, "pusher-beams": {"Webhook-Signature"},
		"sinch": {"X-Sinch-Webhook-Signature", "X-Sinch-Webhook-Signature-Nonce", "X-Sinch-Webhook-Signature-Timestamp"},
		"brevo": {"Authorization"}, "infobip": {"X-Hub-Signature"}, "intercom": {"X-Hub-Signature"}, "acuity": {"X-Acuity-Signature"}, "jotform": {"Content-Type"}, "judge-me": {"JUDGEME-HMAC-SHA256"},
		"webflow": {"x-webflow-signature", "x-webflow-timestamp"}, "square": {"X-Square-Hmacsha256-Signature"},
		"meta": {"X-Hub-Signature-256"}, "meta-lead-ads": {"X-Hub-Signature-256"}, "pipedrive": {"Authorization"},
		"plivo":    {"X-Plivo-Signature-V2", "X-Plivo-Signature-V2-Nonce"},
		"postmark": {"Authorization"}, "resend": resend, "sendgrid": sendgrid, "ses": {"Authorization"},
		"shopify": {"X-Shopify-Hmac-Sha256", "X-Shopify-Shop-Domain", "X-Shopify-Topic"},
		"smtp":    slices.Concat([]string{"Authorization"}, sendgrid, resend),
		"stripe":  {"Stripe-Signature"}, "telegram": {"X-Telegram-Bot-Api-Secret-Token"},
		"telnyx": {"Telnyx-Signature-Ed25519", "Telnyx-Timestamp"}, "twilio": {"X-Twilio-Signature"},
		"typeform": {"Typeform-Signature"}, "vonage": {"Authorization"},
		"woocommerce":   {"X-WC-Webhook-Signature", "X-WC-Webhook-Topic"},
		"bigcommerce":   {"X-Webhook-Secret"},
		"calcom":        {"X-Cal-Signature-256"},
		"calendly":      {"Calendly-Webhook-Signature"},
		"chargebee":     {"Authorization"},
		"cloudpayments": {"Content-HMAC"},
		"help-scout":    {"X-HelpScout-Signature", "X-HelpScout-Event"},
		"paddle":        {"Paddle-Signature"},
		"recurly":       {"recurly-signature"},
		"tally":         {"Tally-Signature"},
		"zendesk":       {"X-Zendesk-Webhook-Signature", "X-Zendesk-Webhook-Signature-Timestamp"},
	}
	registry, err := catalog.New(catalog.Options{})
	if err != nil {
		t.Fatal(err)
	}
	manifests, err := registry.ListProviders(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string][]string)
	for _, manifest := range manifests {
		if headers := manifest.GetRequestHeaders(); len(headers) != 0 {
			got[manifest.GetProviderId()] = slices.Sorted(slices.Values(headers))
		}
	}
	for id, headers := range want {
		want[id] = slices.Sorted(slices.Values(headers))
	}
	if !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("request headers = %v\n   want %v", got, want)
	}
}
