package executor_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/vonage"
)

func TestCheckConnectionReadsAccountWithoutSendingOrChangingSettings(t *testing.T) {
	var reads atomic.Int32
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		key, secret, ok := r.BasicAuth()
		if r.Method != http.MethodGet || r.URL.Path != "/account/get-balance" || r.URL.RawQuery != "" ||
			!ok || key != "example-key" || secret != "example-secret" {
			t.Error("expected a read-only authenticated balance request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, err := fmt.Fprint(w, `{"value":12.34,"autoReload":false}`); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	t.Cleanup(fixture.Close)
	fixtureURL, err := url.Parse(fixture.URL)
	if err != nil {
		t.Fatal(err)
	}
	registry := executor.NewRegistry()
	client := &http.Client{Transport: healthTransport{target: fixtureURL}}
	if err := registry.Register(vonage.New(client, "")); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			var executor integrations.ConnectionChecker = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			result, err := executor.CheckConnection(t.Context(), &integrationv1.CheckConnectionRequest{
				Account: &integrationv1.Account{
					ProviderId: vonage.ID, SettingsVersion: 1,
					Access: integrations.ByCredentials(map[string]string{"apiKey": "example-key", "apiSecret": "example-secret"}),
				},
			})
			if err != nil || result.GetAccess() != integrationv1.CheckState_CHECK_STATE_AVAILABLE ||
				result.GetAccountBalance().GetAmount() != 12.34 || result.GetAccountBalance().GetCurrency() != "EUR" {
				t.Fatalf("expected verified access and balance, got %v, %v", result, err)
			}
		})
	}
	if reads.Load() != 2 {
		t.Fatalf("expected one account read per mode, got %d", reads.Load())
	}
}

func TestConnectionCheckSeparatesRevokedCredentialsFromDeniedPermission(t *testing.T) {
	for _, tc := range []struct {
		code   int
		access integrationv1.CheckState
		issue  integrationv1.IssueKind
	}{
		{http.StatusUnauthorized, integrationv1.CheckState_CHECK_STATE_UNAVAILABLE, integrationv1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		{http.StatusForbidden, integrationv1.CheckState_CHECK_STATE_UNKNOWN, integrationv1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
	} {
		t.Run(http.StatusText(tc.code), func(t *testing.T) {
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "sensitive upstream diagnostic", tc.code)
			}))
			t.Cleanup(fixture.Close)
			fixtureURL, err := url.Parse(fixture.URL)
			if err != nil {
				t.Fatal(err)
			}
			registry := executor.NewRegistry()
			if err := registry.Register(vonage.New(&http.Client{Transport: healthTransport{target: fixtureURL}}, "")); err != nil {
				t.Fatal(err)
			}
			checker := integrationstest.Remote(t, registry)
			report, err := checker.CheckConnection(t.Context(), &integrationv1.CheckConnectionRequest{
				Account: &integrationv1.Account{
					ProviderId: vonage.ID, SettingsVersion: 1,
					Access: integrations.ByCredentials(map[string]string{"apiKey": "example-key", "apiSecret": "example-secret"}),
				},
			})
			if err != nil || report.GetAccess() != tc.access || report.GetIssue().GetKind() != tc.issue {
				t.Fatalf("expected classified safe account check, got %v, %v", report, err)
			}
		})
	}
}

type healthTransport struct {
	target *url.URL
}

func (h healthTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	req := r.Clone(r.Context())
	req.URL.Scheme = h.target.Scheme
	req.URL.Host = h.target.Host
	return http.DefaultTransport.RoundTrip(req)
}
