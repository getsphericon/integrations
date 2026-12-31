package twilio_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/twilio"
)

// An account and sender saved in each settings version the adapter reads sends.
func TestSavedSettingsVersions(t *testing.T) {
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"sid":"SM00000000000000000000000000000000"}`)
	}))
	t.Cleanup(fixture.Close)
	registry := executor.NewRegistry()
	if err := registry.Register(twilio.New(fixture.Client(), fixture.URL)); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, "twilio",
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
				Account: &v1.Account{ProviderId: "twilio", SettingsVersion: version, Access: integrations.ByCredentials(example.Account)}, Settings: example.Sender,
				To: "+12025550101", Body: "Example",
			})
			if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
				t.Fatalf("send returned %v, %v", response, err)
			}
		})
}
