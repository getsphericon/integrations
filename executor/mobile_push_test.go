package executor_test

import (
	"context"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/vonage"
	"google.golang.org/protobuf/proto"
)

// pushService accepts every notification and keeps the last one.
type pushService struct{ got *v1.SendMobilePushRequest }

func (p *pushService) provider() integrations.Provider {
	return integrations.Provider{Manifest: p.manifest(), MobilePush: p}
}

func (*pushService) manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId: "push", DisplayName: "Push", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Capabilities: []v1.Capability{v1.Capability_CAPABILITY_MOBILE_PUSH_SEND},
	}
}

func (p *pushService) SendMobilePush(_ context.Context, req *v1.SendMobilePushRequest) (*v1.SendMobilePushResponse, error) {
	p.got = req
	return &v1.SendMobilePushResponse{Result: &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}, MessageId: "message"}, nil
}

func TestSendMobilePush(t *testing.T) {
	service := &pushService{}
	registry := executor.NewRegistry()
	for _, provider := range []integrations.Provider{service.provider(), vonage.New(nil, "")} {
		if err := registry.Register(provider); err != nil {
			t.Fatal(err)
		}
	}
	valid := &v1.SendMobilePushRequest{Account: &v1.Account{ProviderId: "push", SettingsVersion: 1, Access: integrations.ByCredentials(nil)}, To: "customer-1", Title: "Title", Text: "Text"}
	changed := func(change func(*v1.SendMobilePushRequest)) *v1.SendMobilePushRequest {
		req := proto.CloneOf(valid)
		change(req)
		return req
	}
	accepted, invalid := v1.Diagnostic_DIAGNOSTIC_UNSPECIFIED, v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST
	for _, tc := range []struct {
		name string
		req  *v1.SendMobilePushRequest
		want v1.Diagnostic
	}{
		{"plain", valid, accepted},
		{"https link and image", changed(func(r *v1.SendMobilePushRequest) {
			r.Link, r.ImageUrl = "https://example.com/orders/1", "https://example.com/a.png"
		}), accepted},
		{"deep link", changed(func(r *v1.SendMobilePushRequest) { r.Link = "exampleapp://orders/1" }), accepted},
		{"script link", changed(func(r *v1.SendMobilePushRequest) { r.Link = "javascript:alert(1)" }), invalid},
		{"relative link", changed(func(r *v1.SendMobilePushRequest) { r.Link = "/orders/1" }), invalid},
		{"http image", changed(func(r *v1.SendMobilePushRequest) { r.ImageUrl = "http://example.com/a.png" }), invalid},
		{"no person", changed(func(r *v1.SendMobilePushRequest) { r.To = "" }), invalid},
		{"no text", changed(func(r *v1.SendMobilePushRequest) { r.Text = "" }), invalid},
		{"not UTF-8", changed(func(r *v1.SendMobilePushRequest) { r.Text = "\xff" }), v1.Diagnostic_DIAGNOSTIC_INVALID_UTF8},
		{"another version", changed(func(r *v1.SendMobilePushRequest) { r.Account.SettingsVersion = 2 }), v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER},
		{"a provider without push", changed(func(r *v1.SendMobilePushRequest) { r.Account.ProviderId = "vonage" }), v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER},
	} {
		for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				service.got = nil
				response, err := executor.SendMobilePush(t.Context(), tc.req)
				if err != nil || response.GetResult().GetDiagnostic() != tc.want {
					t.Fatalf("unexpected result: %v, %v", response, err)
				}
				if sent := tc.want == accepted; sent != (response.GetResult().GetOutcome() == v1.SendOutcome_SEND_OUTCOME_ACCEPTED) || sent != (service.got != nil) {
					t.Fatalf("outcome = %v, reached the provider: %v", response.GetResult().GetOutcome(), service.got != nil)
				}
				if service.got != nil && !proto.Equal(service.got, tc.req) {
					t.Fatalf("the provider got %v", service.got)
				}
			})
		}
	}
}
