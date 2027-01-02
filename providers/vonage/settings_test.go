package vonage_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/vonage"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

// An account saved in each settings version the adapter reads passes its check, and its sender sends.
func TestSavedSettingsVersions(t *testing.T) {
	var calls, users, bodies []string
	client := &http.Client{Transport: transport(func(req *http.Request) (*http.Response, error) {
		user, password, _ := req.BasicAuth()
		calls, users = append(calls, req.Method+" "+req.URL.String()), append(users, user+":"+password)
		status, answer := http.StatusOK, `{"value":12.34}`
		if req.Method == http.MethodPost {
			body, _ := io.ReadAll(req.Body)
			bodies = append(bodies, string(body))
			status, answer = http.StatusAccepted, jsontest.Of(map[string]string{"message_uuid": messageID})
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
	})}
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(vonage.New(client, "")))
	integrationstest.SettingsVersions(t, registry, vonage.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			calls, users, bodies = nil, nil, nil
			account := &v1.Account{ProviderId: vonage.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)}
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: account})
			require.NoError(t, err)
			assert.Empty(t, cmp.Diff(&v1.CheckConnectionResponse{
				Access: v1.CheckState_CHECK_STATE_AVAILABLE,
				Features: []*v1.FeatureCheck{{
					Capability: v1.Capability_CAPABILITY_SMS_SEND, Availability: v1.CheckState_CHECK_STATE_UNKNOWN,
				}},
				Permissions: []*v1.PermissionCheck{{
					Permission: v1.Permission_PERMISSION_ACCOUNT_BALANCE_READ, Availability: v1.CheckState_CHECK_STATE_AVAILABLE,
				}},
				AccountBalance: &v1.AccountBalance{Amount: 12.34, Currency: "EUR"},
			}, report, protocmp.Transform()))
			response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
				Account: account, Settings: example.Sender, To: "+12025550101", Body: "Example",
			})
			require.NoError(t, err)
			assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, response.GetResult().GetOutcome())
			assert.Equal(t, messageID, response.GetMessageId())
			assert.Equal(t, []string{"GET https://rest.nexmo.com/account/get-balance", "POST https://api.nexmo.com/v1/messages"}, calls)
			user := example.Account["apiKey"] + ":" + example.Account["apiSecret"]
			assert.Equal(t, []string{user, user}, users)
			require.Len(t, bodies, 1)
			jsontest.Same(t, []byte(bodies[0]), jsontest.Of(map[string]string{
				"to": "12025550101", "from": example.Sender["from"], "text": "Example", "channel": "sms", "message_type": "text",
			}))
		})
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
