package plivo_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/plivo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An account saved in each settings version the adapter reads passes its check, and its sender sends.
func TestSavedSettingsVersions(t *testing.T) {
	var calls, users, bodies []string
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, _ := r.BasicAuth()
		body, _ := io.ReadAll(r.Body)
		calls, users, bodies = append(calls, r.Method+" "+r.URL.Path), append(users, user+":"+password), append(bodies, string(body))
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, jsontest.Of(object{"auth_id": user}))
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, jsontest.Of(object{"message_uuid": list{messageID}}))
	}))
	t.Cleanup(fixture.Close)
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(plivo.New(fixture.Client(), fixture.URL)))
	integrationstest.SettingsVersions(t, registry, plivo.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			calls, users, bodies = nil, nil, nil
			account := &v1.Account{ProviderId: plivo.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)}
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: account})
			require.NoError(t, err)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
				Account: account, Settings: example.Sender, To: "+12025550101", Body: "Example",
			})
			require.NoError(t, err)
			assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, response.GetResult().GetOutcome())
			path, user := "/v1/Account/"+example.Account["authId"]+"/", example.Account["authId"]+":"+example.Account["authToken"]
			assert.Equal(t, []string{"GET " + path, "POST " + path + "Message/"}, calls)
			assert.Equal(t, []string{user, user}, users)
			require.Len(t, bodies, 2)
			jsontest.Same(t, []byte(bodies[1]), jsontest.Of(object{"src": example.Sender["from"], "dst": "+12025550101", "text": "Example"}))
		})
}
