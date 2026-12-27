package integrations_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/awssms"
	"github.com/getsphericon/integrations/providers/bird"
	"github.com/getsphericon/integrations/providers/dialog360"
	"github.com/getsphericon/integrations/providers/hubspot"
	"github.com/getsphericon/integrations/providers/infobip"
	"github.com/getsphericon/integrations/providers/intercom"
	"github.com/getsphericon/integrations/providers/meta"
	"github.com/getsphericon/integrations/providers/metaleads"
	"github.com/getsphericon/integrations/providers/onesignal"
	"github.com/getsphericon/integrations/providers/pipedrive"
	"github.com/getsphericon/integrations/providers/plivo"
	"github.com/getsphericon/integrations/providers/salesforce"
	"github.com/getsphericon/integrations/providers/ses"
	"github.com/getsphericon/integrations/providers/shopify"
	"github.com/getsphericon/integrations/providers/sinch"
	"github.com/getsphericon/integrations/providers/stripe"
	"github.com/getsphericon/integrations/providers/telegram"
	"github.com/getsphericon/integrations/providers/telnyx"
	"github.com/getsphericon/integrations/providers/twilio"
	"github.com/getsphericon/integrations/providers/typeform"
	"github.com/getsphericon/integrations/providers/vonage"
	"github.com/getsphericon/integrations/providers/woocommerce"
	"github.com/getsphericon/integrations/providers/zendesk"
)

// answering is a service that answers every request with one status and body.
type answering struct {
	status int
	body   string
}

func (a answering) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: a.status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(a.body)), Request: req,
	}, nil
}

// A service that throttles a request has not said it is unavailable (ADR 0351 of the app).
func TestAThrottledRequestIsAnsweredAsThrottled(t *testing.T) {
	throttled := &http.Client{Transport: answering{http.StatusTooManyRequests,
		`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":3},"message":"Too Many Requests"}`}}
	shop := &v1.OAuthConnection{Account: "example-store.myshopify.com", AccessToken: "example-token"}
	graphql := &http.Client{Transport: answering{http.StatusOK, `{"errors":[{"message":"Throttled","extensions":{"code":"THROTTLED"}}]}`}}
	checks := map[string]struct {
		provider integrations.Provider
		request  *v1.CheckConnectionRequest
	}{
		"shopify":         {shopify.New(throttled), &v1.CheckConnectionRequest{ProviderId: shopify.ID, SettingsVersion: 1, Oauth: shop}},
		"shopify graphql": {shopify.New(graphql), &v1.CheckConnectionRequest{ProviderId: shopify.ID, SettingsVersion: 1, Oauth: shop}},
		"hubspot": {hubspot.New(throttled), &v1.CheckConnectionRequest{ProviderId: hubspot.ID, SettingsVersion: 1,
			Credentials: map[string]string{"serviceKey": "example-key"}}},
		"intercom": {intercom.New(throttled), &v1.CheckConnectionRequest{ProviderId: intercom.ID, SettingsVersion: 1,
			Credentials: map[string]string{"region": "us", "accessToken": "example-token"}}},
		"infobip": {infobip.New(throttled), &v1.CheckConnectionRequest{ProviderId: infobip.ID, SettingsVersion: 1,
			Credentials: map[string]string{"baseUrl": "example.api.infobip.com", "apiKey": "example-key"}}},
		"360dialog": {dialog360.New(throttled), &v1.CheckConnectionRequest{ProviderId: dialog360.ID, SettingsVersion: 1,
			Credentials: map[string]string{"phoneNumber": "+12025550100", "apiKey": "example-key"}}},
		"aws sms": {awssms.New(throttled), &v1.CheckConnectionRequest{ProviderId: awssms.ID, SettingsVersion: 1,
			Credentials: map[string]string{"region": "eu-west-1", "accessKeyId": "AKIAEXAMPLE", "secretAccessKey": "example-secret"}}},
		"bird": {bird.New(throttled), &v1.CheckConnectionRequest{ProviderId: bird.ID, SettingsVersion: 1,
			Credentials: map[string]string{"region": "eu1", "apiKey": "example-key"}}},
		"onesignal": {onesignal.New(throttled), &v1.CheckConnectionRequest{ProviderId: onesignal.ID, SettingsVersion: 1,
			Credentials: map[string]string{"appId": "00000000-0000-4000-8000-000000000000", "apiKey": "example-key"}}},
		"sinch": {sinch.New(throttled), &v1.CheckConnectionRequest{ProviderId: sinch.ID, SettingsVersion: 1,
			Credentials: map[string]string{"region": "eu", "projectId": "example-project", "appId": "example-app", "keyId": "example-key", "keySecret": "example-secret"}}},
		"meta leads": {metaleads.New(throttled), &v1.CheckConnectionRequest{ProviderId: metaleads.ID, SettingsVersion: 1,
			Credentials: map[string]string{"pageId": "1001", "accessToken": "example-token"}}},
		"pipedrive": {pipedrive.New(throttled), &v1.CheckConnectionRequest{ProviderId: pipedrive.ID, SettingsVersion: 1,
			Credentials: map[string]string{"apiToken": "example-token"}}},
		"vonage": {vonage.New(throttled, ""), &v1.CheckConnectionRequest{ProviderId: vonage.ID, SettingsVersion: 1,
			Credentials: map[string]string{"apiKey": "example-key", "apiSecret": "example-secret"}}},
		"meta": {meta.New(throttled, ""), &v1.CheckConnectionRequest{ProviderId: meta.ID, SettingsVersion: 2,
			Credentials: map[string]string{"accessToken": "example-token"}}},
		"meta sender": {meta.New(throttled, ""), &v1.CheckConnectionRequest{ProviderId: meta.ID, SettingsVersion: 2,
			Credentials: map[string]string{"accessToken": "example-token"},
			UseSettings: map[string]string{"phoneNumberId": "104000000000001", "messagingAccountId": "102000000000001"}}},
		"plivo": {plivo.New(throttled, ""), &v1.CheckConnectionRequest{ProviderId: plivo.ID, SettingsVersion: 1,
			Credentials: map[string]string{"authId": "MAEXAMPLEEXAMPLE1234", "authToken": "example-token"}}},
		"telnyx": {telnyx.New(throttled), &v1.CheckConnectionRequest{ProviderId: telnyx.ID, SettingsVersion: 1,
			Credentials: map[string]string{"apiKey": "example-key"}}},
		"twilio": {twilio.New(throttled, ""), &v1.CheckConnectionRequest{ProviderId: twilio.ID, SettingsVersion: 1,
			Credentials: map[string]string{"accountSid": "AC" + strings.Repeat("01234567", 4), "authToken": "example-token"}}},
		"typeform": {typeform.New(throttled), &v1.CheckConnectionRequest{ProviderId: typeform.ID, SettingsVersion: 1,
			Credentials: map[string]string{"accessToken": "example-token"}}},
		"salesforce": {salesforce.New(throttled), &v1.CheckConnectionRequest{ProviderId: salesforce.ID, SettingsVersion: 1,
			Credentials: map[string]string{"domain": "example.my.salesforce.com", "consumerKey": "example-key", "consumerSecret": "example-secret"}}},
		"ses": {ses.New(throttled), &v1.CheckConnectionRequest{ProviderId: ses.ID, SettingsVersion: 1,
			Credentials: map[string]string{"region": "eu-west-1", "accessKeyId": "AKIAEXAMPLE", "secretAccessKey": "example-secret"}}},
		"stripe": {stripe.New(throttled), &v1.CheckConnectionRequest{ProviderId: stripe.ID, SettingsVersion: 1,
			Credentials: map[string]string{"apiKey": "rk_live_example"}}},
		"telegram": {telegram.New(throttled, ""), &v1.CheckConnectionRequest{ProviderId: telegram.ID, SettingsVersion: 1,
			Credentials: map[string]string{"token": "123456789:" + strings.Repeat("a", 35)}}},
		"zendesk": {zendesk.New(throttled), &v1.CheckConnectionRequest{ProviderId: zendesk.ID, SettingsVersion: 1,
			Credentials: map[string]string{"subdomain": "example", "clientId": "example-client", "clientSecret": "example-secret"}}},
		"woocommerce": {woocommerce.New(throttled), &v1.CheckConnectionRequest{ProviderId: woocommerce.ID, SettingsVersion: 1,
			Credentials: map[string]string{"storeUrl": "https://example.com", "consumerKey": "ck_example", "consumerSecret": "cs_example"}}},
	}
	for name, check := range checks {
		registry := integrations.NewRegistry()
		if err := registry.Register(check.provider); err != nil {
			t.Fatal(err)
		}
		for mode, executor := range map[string]integrations.Executor{"embedded": registry, "grpc": integrationstest.Remote(t, registry)} {
			t.Run(name+" "+mode, func(t *testing.T) {
				checker, ok := executor.(integrations.ConnectionChecker)
				if !ok {
					t.Fatal("the executor checks no connections")
				}
				report, err := checker.CheckConnection(t.Context(), check.request)
				if err != nil {
					t.Fatal(err)
				}
				if issue := report.GetIssue().GetKind(); issue != v1.IssueKind_ISSUE_KIND_THROTTLED {
					t.Errorf("issue = %v", issue)
				}
			})
		}
	}
}
