package awssms_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/awssms"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
)

const (
	topic   = "arn:aws:sns:eu-west-1:123456789012:sms"
	certURL = "https://sns.eu-west-1.amazonaws.com/SimpleNotificationService-example.pem"

	messageID = "862a8790-60c0-4430-9b2b-658bdexample"
	// eventID is the MessageId of SNS.
	eventID = "22b80b92-fdea-4c2c-8f9d-bdfb0c7bf324"
)

// The calls of the adapter, as api keeps them.
const (
	sendMessage     = "POST sms-voice.eu-west-1.amazonaws.com/ PinpointSMSVoiceV2.SendTextMessage"
	describeAccount = "POST sms-voice.eu-west-1.amazonaws.com/ PinpointSMSVoiceV2.DescribeAccountAttributes"
	identify        = "POST sts.eu-west-1.amazonaws.com/ GetCallerIdentity"
)

// object is a JSON object.
type object = map[string]any

func account() map[string]string {
	return map[string]string{"region": "eu-west-1", "accessKeyId": "fixture", "secretAccessKey": "fixture-secret", "topic": topic}
}

func sender() map[string]string {
	return map[string]string{"originationIdentity": "+12025550102", "configurationSet": "example-set"}
}

func sendRequest() *v1.SendSMSRequest {
	return &v1.SendSMSRequest{
		Account: &v1.Account{ProviderId: awssms.ID, SettingsVersion: 1, Access: integrations.ByCredentials(account())}, Settings: sender(),
		To: "+12025550101", Body: "Example", DeliveryCallbackUrl: "https://example.com/hooks/fixture",
	}
}

type reply struct {
	status int
	body   string
}

// api answers in place of AWS and keeps what it was asked: each call as "METHOD host/path operation", and its body.
// A call it has no answer for finds nothing.
type api struct {
	answers       map[string]reply
	calls, bodies []string
}

func (s *api) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || !strings.HasPrefix(req.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=fixture/") {
		s.calls = append(s.calls, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	operation := req.Header.Get("X-Amz-Target")
	if operation == "" {
		// STS names it in its form.
		form, _ := url.ParseQuery(string(body))
		operation = form.Get("Action")
	}
	call := req.Method + " " + req.URL.Host + req.URL.Path + " " + operation
	s.calls, s.bodies = append(s.calls, call), append(s.bodies, string(body))
	r, known := s.answers[call]
	if !known {
		r.status = http.StatusNotFound
	}
	return &http.Response{
		StatusCode: r.status, Header: http.Header{"Location": {"https://example.com/"}},
		Body: io.NopCloser(strings.NewReader(r.body)), Request: req,
	}, nil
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

// each is both with an AWS that gives the answers, one for each run.
func each(t *testing.T, answers map[string]reply, run func(t *testing.T, executor integrations.Executor, s *api)) {
	t.Helper()
	var s *api
	both(t, func() integrations.Provider {
		s = &api{answers: answers}
		return awssms.New(&http.Client{Transport: s})
	}, func(t *testing.T, executor integrations.Executor) { run(t, executor, s) })
}

// same fails the test unless the messages are equal.
func same(t *testing.T, want, got proto.Message) {
	t.Helper()
	assert.Empty(t, cmp.Diff(want, got, protocmp.Transform()))
}

func send(t *testing.T, executor integrations.Executor, request *v1.SendSMSRequest) *v1.SendSMSResponse {
	t.Helper()
	response, err := executor.SendSMS(t.Context(), request)
	require.NoError(t, err)
	return response
}

func TestSendNamesTheSenderAndTheConfigurationSet(t *testing.T) {
	for name, test := range map[string]struct{ typed, sent string }{
		"no message type": {"", "PROMOTIONAL"}, "transactional": {"TRANSACTIONAL", "TRANSACTIONAL"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{sendMessage: {http.StatusOK, jsontest.Of(object{"MessageId": messageID})}},
				func(t *testing.T, executor integrations.Executor, s *api) {
					request := sendRequest()
					request.Settings["messageType"] = test.typed
					same(t, &v1.SendSMSResponse{
						Result: &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}, MessageId: messageID,
					}, send(t, executor, request))
					assert.Equal(t, []string{sendMessage}, s.calls)
					require.Len(t, s.bodies, 1)
					jsontest.Same(t, []byte(s.bodies[0]), jsontest.Of(object{
						"DestinationPhoneNumber": "+12025550101", "OriginationIdentity": "+12025550102", "MessageBody": "Example",
						"MessageType": test.sent, "ConfigurationSetName": "example-set",
					}))
				})
		})
	}
}

func TestSendRefusalsAndUnknownAcceptance(t *testing.T) {
	exception := func(name, reason string) string {
		return jsontest.Of(object{"__type": name, "Message": "refused", "Reason": reason})
	}
	refused := func(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendResult {
		return &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
	}
	unconfirmed := &v1.SendResult{
		Outcome:    v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED,
		Diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
	}
	// FORBIDDEN makes the caller hold the whole sender, so what one recipient causes is never that.
	const rejected, forbidden, unauthorized = v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED
	for name, test := range map[string]struct {
		status int
		body   string
		want   *v1.SendResult
	}{
		"opted out":              {400, exception("ConflictException", "DESTINATION_PHONE_NUMBER_OPTED_OUT"), refused(rejected, v1.FailureKind_FAILURE_KIND_OPTED_OUT)},
		"sandbox":                {400, exception("ConflictException", "DESTINATION_PHONE_NUMBER_NOT_VERIFIED"), refused(rejected, v1.FailureKind_FAILURE_KIND_DESTINATION)},
		"inactive":               {400, exception("ConflictException", "RESOURCE_NOT_ACTIVE"), refused(forbidden, v1.FailureKind_FAILURE_KIND_PERMISSION)},
		"other conflict":         {400, exception("ConflictException", "MESSAGE_TYPE_MISMATCH"), refused(rejected, v1.FailureKind_FAILURE_KIND_UNSPECIFIED)},
		"country":                {400, exception("ValidationException", "DESTINATION_COUNTRY_BLOCKED"), refused(rejected, v1.FailureKind_FAILURE_KIND_DESTINATION)},
		"sender ID registration": {400, exception("ValidationException", "SENDER_ID_REQUIRES_REGISTRATION"), refused(rejected, v1.FailureKind_FAILURE_KIND_DESTINATION)},
		"invalid":                {400, exception("ValidationException", "FIELD_VALIDATION_FAILED"), refused(rejected, v1.FailureKind_FAILURE_KIND_VALIDATION)},
		"account disabled":       {400, exception("AccessDeniedException", "ACCOUNT_DISABLED"), refused(forbidden, v1.FailureKind_FAILURE_KIND_PERMISSION)},
		"no configuration set":   {400, exception("ResourceNotFoundException", ""), refused(forbidden, v1.FailureKind_FAILURE_KIND_PERMISSION)},
		"spend limit": {
			400, exception("ServiceQuotaExceededException", "MONTHLY_SPEND_LIMIT_REACHED_FOR_TEXT"),
			refused(v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, v1.FailureKind_FAILURE_KIND_QUOTA),
		},
		"throttled": {
			400, exception("ThrottlingException", ""),
			refused(v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED),
		},
		"bad key":              {403, exception("UnrecognizedClientException", ""), refused(unauthorized, v1.FailureKind_FAILURE_KIND_AUTHENTICATION)},
		"bad signature":        {403, exception("InvalidSignatureException", ""), refused(unauthorized, v1.FailureKind_FAILURE_KIND_AUTHENTICATION)},
		"unknown exception":    {400, exception("ExampleException", ""), refused(rejected, v1.FailureKind_FAILURE_KIND_UNSPECIFIED)},
		"unreadable refusal":   {404, `<html>`, refused(rejected, v1.FailureKind_FAILURE_KIND_UNSPECIFIED)},
		"server failure":       {500, exception("InternalServerException", ""), unconfirmed},
		"timeout":              {408, `{}`, unconfirmed},
		"malformed acceptance": {200, `{"MessageId":`, unconfirmed},
		"empty acceptance":     {200, `{}`, unconfirmed},
		"oversized acceptance": {200, jsontest.Of(object{"MessageId": strings.Repeat("a", 600<<10)}), unconfirmed},
		"redirect":             {307, ``, unconfirmed},
		// The body of a send cannot be read again, so this is the redirect that a client would follow.
		"redirect to a page": {302, ``, unconfirmed},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{sendMessage: {test.status, test.body}}, func(t *testing.T, executor integrations.Executor, s *api) {
				same(t, &v1.SendSMSResponse{Result: test.want}, send(t, executor, sendRequest()))
				assert.Equal(t, []string{sendMessage}, s.calls)
			})
		})
	}
}

// redirect sends every request to the fixture and keeps the host it was meant for.
type redirect struct{ fixture *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Host = req.URL.Host
	clone.URL.Scheme, clone.URL.Host = r.fixture.Scheme, r.fixture.Host
	return http.DefaultTransport.RoundTrip(clone)
}

// A message that found no connection was not taken, so the caller may send it later.
func TestASendThatFoundNoConnectionIsRefused(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	address, err := url.Parse(closed.URL)
	require.NoError(t, err)
	both(t, func() integrations.Provider { return awssms.New(&http.Client{Transport: redirect{address}}) },
		func(t *testing.T, executor integrations.Executor) {
			same(t, &v1.SendSMSResponse{Result: &v1.SendResult{
				Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE,
			}}, send(t, executor, sendRequest()))
		})
}

func TestBadSettingsMakeNoRequest(t *testing.T) {
	invalid := &v1.SendResult{
		Outcome:    v1.SendOutcome_SEND_OUTCOME_REFUSED,
		Diagnostic: v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, FailureKind: v1.FailureKind_FAILURE_KIND_VALIDATION,
	}
	// The registry refuses an unknown settings version itself.
	unsupported := &v1.SendResult{
		Outcome:    v1.SendOutcome_SEND_OUTCOME_REFUSED,
		Diagnostic: v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER, FailureKind: v1.FailureKind_FAILURE_KIND_UNSUPPORTED,
	}
	for name, test := range map[string]struct {
		change func(*v1.SendSMSRequest)
		want   *v1.SendResult
	}{
		"region":            {func(r *v1.SendSMSRequest) { r.Account.GetCredentials().GetValues()["region"] = "example.com/x" }, invalid},
		"key":               {func(r *v1.SendSMSRequest) { delete(r.Account.GetCredentials().GetValues(), "secretAccessKey") }, invalid},
		"sender":            {func(r *v1.SendSMSRequest) { delete(r.Settings, "originationIdentity") }, invalid},
		"configuration set": {func(r *v1.SendSMSRequest) { delete(r.Settings, "configurationSet") }, invalid},
		"message type":      {func(r *v1.SendSMSRequest) { r.Settings["messageType"] = "OTHER" }, invalid},
		"recipient":         {func(r *v1.SendSMSRequest) { r.To = "12025550101" }, invalid},
		"body":              {func(r *v1.SendSMSRequest) { r.Body = "" }, invalid},
		"version":           {func(r *v1.SendSMSRequest) { r.Account.SettingsVersion = 2 }, unsupported},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, s *api) {
				request := sendRequest()
				test.change(request)
				same(t, &v1.SendSMSResponse{Result: test.want}, send(t, executor, request))
				assert.Empty(t, s.calls)
			})
		})
	}
}

func TestCheckConnection(t *testing.T) {
	identity := reply{http.StatusOK, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Arn>arn:aws:iam::123456789012:user/example</Arn><UserId>AIDAEXAMPLE</UserId><Account>123456789012</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`}
	badKey := reply{http.StatusForbidden, `<ErrorResponse><Error><Code>InvalidClientTokenId</Code><Message>no</Message></Error></ErrorResponse>`}
	available := func(quota *v1.SendQuota) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{
			Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: "123456789012", SendQuota: quota,
			Features: []*v1.FeatureCheck{{Capability: v1.Capability_CAPABILITY_SMS_SEND, Availability: v1.CheckState_CHECK_STATE_UNKNOWN}},
		}
	}
	failed := func(access v1.CheckState, issue v1.IssueKind) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: access, Issue: &v1.Issue{Kind: issue}}
	}
	for name, test := range map[string]struct {
		identity, attributes reply
		want                 *v1.CheckConnectionResponse
		calls                []string
	}{
		"sandbox": {
			identity, reply{http.StatusOK, `{"AccountAttributes":[{"Name":"ACCOUNT_TIER","Value":"SANDBOX"}]}`},
			available(&v1.SendQuota{Sandbox: true}), []string{identify, describeAccount},
		},
		"production": {
			identity, reply{http.StatusOK, `{"AccountAttributes":[{"Name":"ACCOUNT_TIER","Value":"PRODUCTION"}]}`},
			available(&v1.SendQuota{}), []string{identify, describeAccount},
		},
		"no permission": {
			identity, reply{http.StatusBadRequest, `{"__type":"AccessDeniedException"}`},
			available(nil), []string{identify, describeAccount},
		},
		"throttled": {
			identity, reply{http.StatusBadRequest, `{"__type":"ThrottlingException"}`},
			failed(v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_THROTTLED), []string{identify, describeAccount},
		},
		"server failure": {
			identity, reply{http.StatusInternalServerError, `{}`},
			failed(v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE), []string{identify, describeAccount},
		},
		"bad key": {
			badKey, reply{},
			failed(v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS), []string{identify},
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{identify: test.identity, describeAccount: test.attributes},
				func(t *testing.T, executor integrations.Executor, s *api) {
					report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
						Account: &v1.Account{ProviderId: awssms.ID, SettingsVersion: 1, Access: integrations.ByCredentials(account())},
					})
					require.NoError(t, err)
					same(t, test.want, report)
					assert.Equal(t, test.calls, s.calls)
				})
		})
	}
}

type certificates struct {
	certificate *x509.Certificate
	err         error
}

func (c certificates) Certificate(context.Context, string) (*x509.Certificate, error) {
	return c.certificate, c.err
}

func signingKey(t *testing.T) (*rsa.PrivateKey, certificates) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	certificate, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return key, certificates{certificate: certificate}
}

// envelope is the JSON SNS posts, signed as AWS signs it with signature version 2.
func envelope(t *testing.T, key *rsa.PrivateKey, fields map[string]string) string {
	t.Helper()
	message := map[string]string{
		"Type": "Notification", "MessageId": eventID, "TopicArn": topic,
		"Timestamp": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), "SignatureVersion": "2", "SigningCertURL": certURL,
	}
	maps.Copy(message, fields)
	names := []string{"Message", "MessageId", "Timestamp", "TopicArn", "Type"}
	if message["Type"] != "Notification" {
		names = []string{"Message", "MessageId", "SubscribeURL", "Timestamp", "Token", "TopicArn", "Type"}
	}
	var signed strings.Builder
	for _, name := range names {
		signed.WriteString(name + "\n" + message[name] + "\n")
	}
	digest := sha256.Sum256([]byte(signed.String()))
	signature, err := rsa.SignPKCS1v15(nil, key, crypto.SHA256, digest[:])
	require.NoError(t, err)
	message["Signature"] = base64.StdEncoding.EncodeToString(signature)
	return jsontest.Of(message)
}

func callbackRequest(credentials map[string]string, body string) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: awssms.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)},
		Method:  http.MethodPost, Body: []byte(body),
	}
}

// verified posts the request to the adapter embedded and over gRPC, and compares each answer with want.
func verified(t *testing.T, certs awssms.Certificates, request *v1.VerifyCallbackRequest, want *v1.VerifyCallbackResponse) {
	t.Helper()
	both(t, func() integrations.Provider { return awssms.NewWithCertificates(certs) }, func(t *testing.T, executor integrations.Executor) {
		response, err := executor.VerifyCallback(t.Context(), request)
		require.NoError(t, err)
		same(t, want, response)
	})
}

// event is the example of a delivery event in the AWS End User Messaging SMS user guide.
func event(status string, final bool) string {
	return jsontest.Of(object{
		"eventType": "TEXT_" + status, "eventVersion": "1.0", "eventTimestamp": 1686975103470, "isFinal": final,
		"originationPhoneNumber": "+12065550152", "destinationPhoneNumber": "+14255550156",
		"messageId": messageID, "messageStatus": status,
	})
}

// answer is a reply to a message, the example of the user guide.
const answer = `{"originationNumber":"+14255550182","destinationNumber":"+12125550101","messageKeyword":"JOIN","messageBody":"EXAMPLE","inboundMessageId":"cae173d2-66b9-564c-8309-21f858e9fb84","previousPublishedMessageId":"wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}`

func TestDeliveryEvents(t *testing.T) {
	key, certs := signingKey(t)
	const delivered, undelivered = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
	for name, test := range map[string]struct {
		status string
		final  bool
		want   *v1.DeliveryNotice
	}{
		"SUCCESSFUL":           {"SUCCESSFUL", true, &v1.DeliveryNotice{Status: delivered}},
		"DELIVERED":            {"DELIVERED", true, &v1.DeliveryNotice{Status: delivered}},
		"INVALID":              {"INVALID", true, &v1.DeliveryNotice{Status: undelivered, FailureKind: v1.FailureKind_FAILURE_KIND_DESTINATION, Code: "INVALID"}},
		"CARRIER_BLOCKED":      {"CARRIER_BLOCKED", true, &v1.DeliveryNotice{Status: undelivered, FailureKind: v1.FailureKind_FAILURE_KIND_CONTENT, Code: "CARRIER_BLOCKED"}},
		"UNROUTABLE":           {"UNROUTABLE", true, &v1.DeliveryNotice{Status: undelivered, FailureKind: v1.FailureKind_FAILURE_KIND_PERMISSION, Code: "UNROUTABLE"}},
		"TTL_EXPIRED":          {"TTL_EXPIRED", true, &v1.DeliveryNotice{Status: undelivered, Code: "TTL_EXPIRED"}},
		"UNKNOWN":              {"UNKNOWN", true, nil},
		"SUCCESSFUL, not last": {"SUCCESSFUL", false, nil},
	} {
		t.Run(name, func(t *testing.T) {
			want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
			if test.want != nil {
				test.want.EventId, test.want.MessageId, test.want.Destination = eventID, messageID, "+14255550156"
				want.Result = &v1.VerifyCallbackResponse_Sms{Sms: &v1.SMSEvents{Notices: []*v1.DeliveryNotice{test.want}}}
			}
			verified(t, certs, callbackRequest(account(), envelope(t, key, map[string]string{"Message": event(test.status, test.final)})), want)
		})
	}
}

func TestRepliesAndConfirmations(t *testing.T) {
	key, certs := signingKey(t)
	t.Run("reply", func(t *testing.T) {
		verified(t, certs, callbackRequest(account(), envelope(t, key, map[string]string{"Message": answer})), &v1.VerifyCallbackResponse{
			Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
			Result: &v1.VerifyCallbackResponse_Sms{Sms: &v1.SMSEvents{Updates: []*v1.SMSUpdate{{
				EventId: eventID, MessageId: "cae173d2-66b9-564c-8309-21f858e9fb84", Destination: "+14255550182", Text: "EXAMPLE",
			}}}},
		})
	})
	t.Run("subscription", func(t *testing.T) {
		const subscribe = "https://sns.eu-west-1.amazonaws.com/?Action=ConfirmSubscription&Token=example"
		verified(t, certs, callbackRequest(account(), envelope(t, key, map[string]string{
			"Type": "SubscriptionConfirmation", "Message": "You have chosen to subscribe", "SubscribeURL": subscribe, "Token": "example",
		})), &v1.VerifyCallbackResponse{
			Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
			Result:  &v1.VerifyCallbackResponse_ConfirmationUrl{ConfirmationUrl: subscribe},
		})
	})
}

func TestCallbacksWithoutFacts(t *testing.T) {
	key, certs := signingKey(t)
	other, _ := signingKey(t)
	// posted is a message of SNS as it is signed, sent to the account of the tests.
	posted := func(key *rsa.PrivateKey, fields map[string]string) *v1.VerifyCallbackRequest {
		return callbackRequest(account(), envelope(t, key, fields))
	}
	stale := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	tampered := strings.Replace(envelope(t, key, map[string]string{"Message": answer}), "EXAMPLE", "CHANGED", 1)
	noTopic := account()
	delete(noTopic, "topic")
	get := posted(key, map[string]string{"Message": answer})
	get.Method = http.MethodGet
	const (
		unauthentic = v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
		malformed   = v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
		unreadable  = v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE
		taken       = v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
	)
	for name, test := range map[string]struct {
		request *v1.VerifyCallbackRequest
		want    v1.CallbackOutcome
	}{
		"forged":              {posted(other, map[string]string{"Message": answer}), unauthentic},
		"tampered":            {callbackRequest(account(), tampered), unauthentic},
		"another topic":       {posted(key, map[string]string{"Message": answer, "TopicArn": topic + "-other"}), unauthentic},
		"no topic entered":    {callbackRequest(noTopic, envelope(t, key, map[string]string{"Message": answer})), unauthentic},
		"foreign certificate": {posted(key, map[string]string{"Message": answer, "SigningCertURL": "https://example.com/c.pem"}), unauthentic},
		"stale":               {posted(key, map[string]string{"Message": answer, "Timestamp": stale}), unauthentic},
		"not JSON":            {callbackRequest(account(), `{`), malformed},
		"not a POST":          {get, malformed},
		"event without a recipient": {
			posted(key, map[string]string{"Message": jsontest.Edit(t, event("DELIVERED", true), jsontest.Remove("/destinationPhoneNumber"))}), unreadable,
		},
		"event without a message": {
			posted(key, map[string]string{"Message": jsontest.Edit(t, event("DELIVERED", true), jsontest.Remove("/messageId"))}), unreadable,
		},
		"plain text":      {posted(key, map[string]string{"Message": "test"}), taken},
		"unknown payload": {posted(key, map[string]string{"Message": `{"example":true}`}), taken},
	} {
		t.Run(name, func(t *testing.T) {
			verified(t, certs, test.request, &v1.VerifyCallbackResponse{Outcome: test.want})
		})
	}
}

// AWS signs for every topic with the same keys, so the topic is what binds a callback to its account.
func TestASourceWithoutATopicTakesNoCallback(t *testing.T) {
	key, certs := signingKey(t)
	empty := account()
	empty["topic"] = ""
	for name, credentials := range map[string]map[string]string{"no settings": nil, "an empty topic": empty} {
		t.Run(name, func(t *testing.T) {
			verified(t, certs, callbackRequest(credentials, envelope(t, key, map[string]string{"Message": answer, "TopicArn": ""})),
				&v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC})
		})
	}
}

func TestAnUnreadableCertificateIsAnError(t *testing.T) {
	key, _ := signingKey(t)
	request := callbackRequest(account(), envelope(t, key, map[string]string{"Message": "test"}))
	unreachable := certificates{err: errors.New("unreachable")}
	both(t, func() integrations.Provider { return awssms.NewWithCertificates(unreachable) }, func(t *testing.T, executor integrations.Executor) {
		response, err := executor.VerifyCallback(t.Context(), request)
		require.ErrorContains(t, err, "failed")
		assert.Nil(t, response)
	})
}

// withCertificate answers the address of the signing certificate itself and leaves the rest to api.
type withCertificate struct {
	api         *api
	certificate []byte
}

func (s withCertificate) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || req.URL.String() != certURL {
		return s.api.RoundTrip(req)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(s.certificate))), Request: req}, nil
}

// An account saved in each settings version the adapter reads sends and takes the callbacks of its topic.
func TestSettingsVersions(t *testing.T) {
	key, certs := signingKey(t)
	s := &api{answers: map[string]reply{sendMessage: {http.StatusOK, `{"MessageId":"example"}`}}}
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(awssms.New(&http.Client{Transport: withCertificate{
		s, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certs.certificate.Raw}),
	}})))
	integrationstest.SettingsVersions(t, registry, awssms.ID, func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
		s.calls, s.bodies = nil, nil
		saved := &v1.Account{ProviderId: awssms.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)}
		response := send(t, executor, &v1.SendSMSRequest{Account: saved, Settings: example.Sender, To: "+12025550101", Body: "Example"})
		assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, response.GetResult().GetOutcome())
		assert.Equal(t, []string{sendMessage}, s.calls)
		require.Len(t, s.bodies, 1)
		jsontest.Same(t, []byte(s.bodies[0]), jsontest.Of(object{
			"DestinationPhoneNumber": "+12025550101", "OriginationIdentity": example.Sender["originationIdentity"], "MessageBody": "Example",
			"MessageType": example.Sender["messageType"], "ConfigurationSetName": example.Sender["configurationSet"],
		}))
		callback, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
			Account: saved, Method: http.MethodPost, Body: []byte(envelope(t, key, map[string]string{"Message": answer})),
		})
		require.NoError(t, err)
		assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, callback.GetOutcome())
	})
}
