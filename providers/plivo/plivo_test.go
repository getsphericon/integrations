package plivo_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/plivo"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
)

const (
	authID    = "MA2025RK4E639VJFZAGV"
	authToken = "fixture-token"
	messageID = "150892a0-922a-11e7-b6f4-061564b78b75"
	hook      = "https://example.com/hooks/fixture-key"
	nonce     = "05429567804466091622"
)

var credentials = map[string]string{"authId": authID, "authToken": authToken}

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

type reply struct {
	status int
	body   string
}

// api gives one answer in place of Plivo and keeps what it was asked.
type api struct {
	answer        reply
	calls, bodies []string
}

func (s *api) RoundTrip(req *http.Request) (*http.Response, error) {
	user, password, _ := req.BasicAuth()
	if req.URL.Scheme != "https" || req.URL.Host != "api.plivo.com" || user != authID || password != authToken {
		s.calls = append(s.calls, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	s.calls = append(s.calls, req.Method+" "+req.URL.Path)
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		s.bodies = append(s.bodies, string(body))
	}
	return &http.Response{StatusCode: s.answer.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(s.answer.body)), Request: req}, nil
}

// both runs a test against the adapter embedded and over gRPC.
func both(t *testing.T, fresh func() integrations.Provider, run func(t *testing.T, executor integrations.Executor)) {
	t.Helper()
	for _, mode := range []string{"embedded", "remote"} {
		t.Run(mode, func(t *testing.T) {
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(fresh()))
			var executor integrations.Executor = registry
			if mode == "remote" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor)
		})
	}
}

// each is both with a Plivo that gives the answer, one for each run.
func each(t *testing.T, answer reply, run func(t *testing.T, executor integrations.Executor, s *api)) {
	t.Helper()
	var s *api
	both(t, func() integrations.Provider {
		s = &api{answer: answer}
		return plivo.New(&http.Client{Transport: s}, "")
	}, func(t *testing.T, executor integrations.Executor) { run(t, executor, s) })
}

// same fails the test unless the messages are equal.
func same(t *testing.T, want, got proto.Message) {
	t.Helper()
	assert.Empty(t, cmp.Diff(want, got, protocmp.Transform()))
}

func accountOf(credentials map[string]string) *v1.Account {
	return &v1.Account{ProviderId: plivo.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}
}

func send(t *testing.T, executor integrations.Executor) *v1.SendSMSResponse {
	t.Helper()
	response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
		Account: accountOf(credentials), Settings: map[string]string{"from": "+12025550102"},
		To: "+12025550101", Body: "Example", DeliveryCallbackUrl: hook,
	})
	require.NoError(t, err)
	return response
}

func TestPlivoSendContract(t *testing.T) {
	const ambiguous = v1.FailureKind_FAILURE_KIND_AMBIGUOUS
	for name, test := range map[string]struct {
		answer reply
		want   *v1.SendSMSResponse
	}{
		"accepted": {
			reply{http.StatusAccepted, jsontest.Of(object{"message_uuid": list{messageID}})},
			&v1.SendSMSResponse{Result: &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}, MessageId: messageID},
		},
		"refused": {
			reply{http.StatusUnauthorized, `{"error":"sensitive provider response"}`},
			&v1.SendSMSResponse{Result: &v1.SendResult{
				Outcome:    v1.SendOutcome_SEND_OUTCOME_REFUSED,
				Diagnostic: v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, FailureKind: v1.FailureKind_FAILURE_KIND_AUTHENTICATION,
			}},
		},
		"gateway failure": {
			reply{http.StatusBadGateway, `{"error":"sensitive provider response"}`},
			&v1.SendSMSResponse{Result: &v1.SendResult{
				Outcome:    v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED,
				Diagnostic: v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS, FailureKind: ambiguous,
			}},
		},
		"missing acceptance ID": {
			reply{http.StatusAccepted, `{"message_uuid":[]}`},
			&v1.SendSMSResponse{Result: &v1.SendResult{
				Outcome:    v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED,
				Diagnostic: v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE, FailureKind: ambiguous,
			}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.answer, func(t *testing.T, executor integrations.Executor, s *api) {
				same(t, test.want, send(t, executor))
				assert.Equal(t, []string{"POST /v1/Account/" + authID + "/Message/"}, s.calls)
				require.Len(t, s.bodies, 1)
				jsontest.Same(t, []byte(s.bodies[0]), jsontest.Of(object{
					"src": "+12025550102", "dst": "+12025550101", "text": "Example", "url": hook, "method": "POST",
				}))
			})
		})
	}
}

// A request that found no connection has sent nothing.
func TestPlivoRefusesASendThatFoundNoConnection(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	both(t, func() integrations.Provider { return plivo.New(nil, closed.URL) }, func(t *testing.T, executor integrations.Executor) {
		same(t, &v1.SendSMSResponse{Result: &v1.SendResult{
			Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE,
		}}, send(t, executor))
	})
}

// callback is a delivery report of Plivo posted to address. Plivo signs the address and the nonce, not the body.
func callback(credentials map[string]string, address, signature string, form url.Values) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: accountOf(credentials), Url: address, Method: http.MethodPost,
		Headers: []*v1.CallbackHeader{
			{Name: "x-plivo-signature-v2", Values: [][]byte{[]byte(signature)}},
			{Name: "X-Plivo-Signature-V2-Nonce", Values: [][]byte{[]byte(nonce)}},
		},
		Body: []byte(form.Encode()),
	}
}

func verify(t *testing.T, executor integrations.Executor, request *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), request)
	require.NoError(t, err)
	return response
}

func TestPlivoDeliveryCallbackContract(t *testing.T) {
	const signature = "FY/coB3O7MVWam/gVlE4gpk8EHPzjS9prhiiiu/D66U="
	delivered := url.Values{"MessageUUID": {messageID}, "Status": {"delivered"}, "Type": {"sms"}, "To": {"12025550101"}}
	failed := url.Values{"MessageUUID": {messageID}, "Status": {"failed"}, "Type": {"sms"}, "To": {"12025550101"}, "ErrorCode": {"200"}}
	noticed := func(notice *v1.DeliveryNotice) *v1.VerifyCallbackResponse {
		return &v1.VerifyCallbackResponse{
			Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
			Result:  &v1.VerifyCallbackResponse_Sms{Sms: &v1.SMSEvents{Notices: []*v1.DeliveryNotice{notice}}},
		}
	}
	for name, test := range map[string]struct {
		address string
		form    url.Values
		want    *v1.VerifyCallbackResponse
	}{
		"delivered": {hook, delivered, noticed(&v1.DeliveryNotice{
			EventId: messageID + "/delivered", MessageId: messageID, Destination: "+12025550101", Status: v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED,
		})},
		"failed": {hook, failed, noticed(&v1.DeliveryNotice{
			EventId: messageID + "/failed", MessageId: messageID, Destination: "+12025550101",
			Status: v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, FailureKind: v1.FailureKind_FAILURE_KIND_OPTED_OUT,
		})},
		"another address": {
			"https://example.com/hooks/another-key", failed,
			&v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, reply{}, func(t *testing.T, executor integrations.Executor, _ *api) {
				same(t, test.want, verify(t, executor, callback(map[string]string{"authToken": authToken}, test.address, signature, test.form)))
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	// Anyone can sign with an empty key.
	mac := hmac.New(sha256.New, nil)
	_, _ = mac.Write([]byte(hook + nonce))
	signature := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	form := url.Values{"MessageUUID": {messageID}, "Status": {"delivered"}, "Type": {"sms"}, "To": {"12025550101"}}
	for name, credentials := range map[string]map[string]string{
		"no settings": nil, "an empty token": {"authId": authID, "authToken": ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, reply{}, func(t *testing.T, executor integrations.Executor, _ *api) {
				same(t, &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
					verify(t, executor, callback(credentials, hook, signature, form)))
			})
		})
	}
}

func TestPlivoChecksAccountWithoutSending(t *testing.T) {
	each(t, reply{http.StatusOK, jsontest.Of(object{"auth_id": authID})}, func(t *testing.T, executor integrations.Executor, s *api) {
		report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: accountOf(credentials)})
		require.NoError(t, err)
		same(t, &v1.CheckConnectionResponse{
			Access: v1.CheckState_CHECK_STATE_AVAILABLE,
			Features: []*v1.FeatureCheck{{
				Capability: v1.Capability_CAPABILITY_SMS_SEND, Availability: v1.CheckState_CHECK_STATE_UNKNOWN,
			}},
		}, report)
		assert.Equal(t, []string{"GET /v1/Account/" + authID + "/"}, s.calls)
	})
}
