package ses_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/ses"
)

type accountTransport func(*http.Request) (*http.Response, error)

func (f accountTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSESCheckUsesOnlyConfiguredAccount(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL_SESV2", "https://ambient.example.com")
	t.Setenv("AWS_ACCESS_KEY_ID", "ambient-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "ambient-secret")
	t.Setenv("AWS_SESSION_TOKEN", "ambient-token")
	t.Setenv("AWS_PROFILE", "missing-profile")
	t.Setenv("AWS_USE_FIPS_ENDPOINT", "not-a-bool")

	transport := accountTransport(func(request *http.Request) (*http.Response, error) {
		if got := request.URL.String(); got != "https://email.eu-west-1.amazonaws.com/v2/email/account" {
			t.Error("the account check did not use the configured region endpoint")
		}
		if auth := request.Header.Get("Authorization"); !strings.Contains(auth, "Credential=fixture/") ||
			!strings.Contains(auth, "/eu-west-1/ses/") || request.Header.Get("X-Amz-Security-Token") != "" {
			t.Error("the account check did not use the configured static credentials")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"SendingEnabled":true,"ProductionAccessEnabled":true,"SendQuota":{"Max24HourSend":50000,"MaxSendRate":14,"SentLast24Hours":0}}`)),
		}, nil
	})
	registry := executor.NewRegistry()
	if err := registry.Register(ses.New(&http.Client{Transport: transport})); err != nil {
		t.Fatal(err)
	}
	for mode, checker := range map[string]integrations.ConnectionChecker{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		t.Run(mode, func(t *testing.T) {
			report, err := checker.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{
					ProviderId: ses.ID, SettingsVersion: 1,
					Access: integrations.ByCredentials(map[string]string{"region": "eu-west-1", "accessKeyId": "fixture", "secretAccessKey": "fixture-secret"}),
				},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("account check returned %v, %v", report, err)
			}
		})
	}
}
