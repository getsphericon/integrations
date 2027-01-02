package twilio_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/twilio"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An account and sender saved in each settings version the adapter reads sends.
func TestSavedSettingsVersions(t *testing.T) {
	var calls, users []string
	var forms []url.Values
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		user, password, _ := r.BasicAuth()
		calls, users, forms = append(calls, r.Method+" "+r.URL.Path), append(users, user+":"+password), append(forms, r.PostForm)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"sid":"SM00000000000000000000000000000000"}`)
	}))
	t.Cleanup(fixture.Close)
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(twilio.New(fixture.Client(), fixture.URL)))
	integrationstest.SettingsVersions(t, registry, twilio.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			calls, users, forms = nil, nil, nil
			response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
				Account: &v1.Account{ProviderId: twilio.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)}, Settings: example.Sender,
				To: "+12025550101", Body: "Example",
			})
			require.NoError(t, err)
			assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, response.GetResult().GetOutcome())
			assert.Equal(t, []string{"POST /2010-04-01/Accounts/" + example.Account["accountSid"] + "/Messages.json"}, calls)
			assert.Equal(t, []string{example.Account["accountSid"] + ":" + example.Account["authToken"]}, users)
			assert.Equal(t, []url.Values{{"From": {example.Sender["from"]}, "To": {"+12025550101"}, "Body": {"Example"}}}, forms)
		})
}
