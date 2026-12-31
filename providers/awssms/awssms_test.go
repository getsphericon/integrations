package awssms_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/awssms"
)

const (
	topic   = "arn:aws:sns:eu-west-1:123456789012:sms"
	certURL = "https://sns.eu-west-1.amazonaws.com/SimpleNotificationService-example.pem"
)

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

// redirect sends every request to the fixture and keeps the host it was meant for.
type redirect struct{ fixture *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Host = req.URL.Host
	clone.URL.Scheme, clone.URL.Host = r.fixture.Scheme, r.fixture.Host
	return http.DefaultTransport.RoundTrip(clone)
}

func both(t *testing.T, adapter integrations.Provider) map[string]integrations.Executor {
	t.Helper()
	registry := executor.NewRegistry()
	if err := registry.Register(adapter); err != nil {
		t.Fatal(err)
	}
	return map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)}
}

// executors are the adapter embedded and over gRPC, calling the handler in AWS's place.
func executors(t *testing.T, handler http.HandlerFunc) map[string]integrations.Executor {
	t.Helper()
	fixture := httptest.NewServer(handler)
	t.Cleanup(fixture.Close)
	address, err := url.Parse(fixture.URL)
	if err != nil {
		t.Fatal(err)
	}
	return both(t, awssms.New(&http.Client{Transport: redirect{address}}))
}

func TestSendNamesTheSenderAndTheConfigurationSet(t *testing.T) {
	for _, messageType := range []string{"", "TRANSACTIONAL"} {
		want := map[string]any{
			"DestinationPhoneNumber": "+12025550101", "OriginationIdentity": "+12025550102", "MessageBody": "Example",
			"MessageType": "PROMOTIONAL", "ConfigurationSetName": "example-set",
		}
		if messageType != "" {
			want["MessageType"] = messageType
		}
		for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
			var got map[string]any
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil || r.Method != http.MethodPost ||
				r.Host != "sms-voice.eu-west-1.amazonaws.com" || r.URL.Path != "/" ||
				r.Header.Get("X-Amz-Target") != "PinpointSMSVoiceV2.SendTextMessage" ||
				!strings.Contains(r.Header.Get("Authorization"), "Credential=fixture/") || !reflect.DeepEqual(got, want) {
				t.Errorf("unexpected send: %s %s%s %v %v", r.Method, r.Host, r.URL.Path, r.Header, got)
			}
			_, _ = io.WriteString(w, `{"MessageId":"862a8790-60c0-4430-9b2b-658bdexample"}`)
		}) {
			t.Run(messageType+" "+mode, func(t *testing.T) {
				request := sendRequest()
				request.Settings["messageType"] = messageType
				response, err := executor.SendSMS(t.Context(), request)
				if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED ||
					response.GetMessageId() != "862a8790-60c0-4430-9b2b-658bdexample" {
					t.Fatalf("unexpected result: %v, %v", response, err)
				}
			})
		}
	}
}

func TestSendRefusalsAndUnknownAcceptance(t *testing.T) {
	refused, unconfirmed := v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED
	refusal := func(exception, reason string) string {
		return `{"__type":"` + exception + `","Message":"refused","Reason":"` + reason + `"}`
	}
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		outcome v1.SendOutcome
		kind    v1.FailureKind
	}{
		{"opted out", 400, refusal("ConflictException", "DESTINATION_PHONE_NUMBER_OPTED_OUT"), refused, v1.FailureKind_FAILURE_KIND_OPTED_OUT},
		{"sandbox", 400, refusal("ConflictException", "DESTINATION_PHONE_NUMBER_NOT_VERIFIED"), refused, v1.FailureKind_FAILURE_KIND_DESTINATION},
		{"inactive", 400, refusal("ConflictException", "RESOURCE_NOT_ACTIVE"), refused, v1.FailureKind_FAILURE_KIND_PERMISSION},
		{"other conflict", 400, refusal("ConflictException", "MESSAGE_TYPE_MISMATCH"), refused, v1.FailureKind_FAILURE_KIND_UNSPECIFIED},
		{"country", 400, refusal("ValidationException", "DESTINATION_COUNTRY_BLOCKED"), refused, v1.FailureKind_FAILURE_KIND_DESTINATION},
		{"sender ID registration", 400, refusal("ValidationException", "SENDER_ID_REQUIRES_REGISTRATION"), refused, v1.FailureKind_FAILURE_KIND_DESTINATION},
		{"invalid", 400, refusal("ValidationException", "FIELD_VALIDATION_FAILED"), refused, v1.FailureKind_FAILURE_KIND_VALIDATION},
		{"account disabled", 400, refusal("AccessDeniedException", "ACCOUNT_DISABLED"), refused, v1.FailureKind_FAILURE_KIND_PERMISSION},
		{"no configuration set", 400, refusal("ResourceNotFoundException", ""), refused, v1.FailureKind_FAILURE_KIND_PERMISSION},
		{"spend limit", 400, refusal("ServiceQuotaExceededException", "MONTHLY_SPEND_LIMIT_REACHED_FOR_TEXT"), refused, v1.FailureKind_FAILURE_KIND_QUOTA},
		{"throttled", 400, refusal("ThrottlingException", ""), refused, v1.FailureKind_FAILURE_KIND_THROTTLED},
		{"bad key", 403, refusal("UnrecognizedClientException", ""), refused, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
		{"bad signature", 403, refusal("InvalidSignatureException", ""), refused, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
		{"unknown exception", 400, refusal("ExampleException", ""), refused, v1.FailureKind_FAILURE_KIND_UNSPECIFIED},
		{"unreadable refusal", 404, `<html>`, refused, v1.FailureKind_FAILURE_KIND_UNSPECIFIED},
		{"server failure", 500, refusal("InternalServerException", ""), unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		{"timeout", 408, `{}`, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		{"malformed acceptance", 200, `{"MessageId":`, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		{"empty acceptance", 200, `{}`, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		{"oversized acceptance", 200, `{"MessageId":"` + strings.Repeat("a", 600<<10) + `"}`, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		{"redirect", 307, ``, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
	} {
		calls := 0
		for mode, executor := range executors(t, func(w http.ResponseWriter, _ *http.Request) {
			calls++
			w.Header().Set("Location", "https://example.com/")
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}) {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				calls = 0
				response, err := executor.SendSMS(t.Context(), sendRequest())
				if err != nil || response.GetResult().GetOutcome() != tc.outcome || response.GetResult().GetFailureKind() != tc.kind || calls != 1 {
					t.Fatalf("unexpected result after %d calls: %v, %v", calls, response, err)
				}
				// FORBIDDEN makes the caller hold the whole sender.
				if tc.kind == v1.FailureKind_FAILURE_KIND_DESTINATION && response.GetResult().GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED {
					t.Fatalf("diagnostic = %v", response.GetResult().GetDiagnostic())
				}
			})
		}
	}
}

// A message that found no connection was not taken, so the caller may send it later.
func TestASendThatFoundNoConnectionIsRefused(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	address, err := url.Parse(closed.URL)
	if err != nil {
		t.Fatal(err)
	}
	for mode, executor := range both(t, awssms.New(&http.Client{Transport: redirect{address}})) {
		response, err := executor.SendSMS(t.Context(), sendRequest())
		if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED ||
			response.GetResult().GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE {
			t.Errorf("%s: unexpected result: %v, %v", mode, response, err)
		}
	}
}

func TestBadSettingsMakeNoRequest(t *testing.T) {
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) { t.Error("a request was made") }) {
		for name, change := range map[string]func(*v1.SendSMSRequest){
			"region":            func(r *v1.SendSMSRequest) { r.Account.GetCredentials().GetValues()["region"] = "example.com/x" },
			"key":               func(r *v1.SendSMSRequest) { delete(r.Account.GetCredentials().GetValues(), "secretAccessKey") },
			"sender":            func(r *v1.SendSMSRequest) { delete(r.Settings, "originationIdentity") },
			"configuration set": func(r *v1.SendSMSRequest) { delete(r.Settings, "configurationSet") },
			"message type":      func(r *v1.SendSMSRequest) { r.Settings["messageType"] = "OTHER" },
			"recipient":         func(r *v1.SendSMSRequest) { r.To = "12025550101" },
			"body":              func(r *v1.SendSMSRequest) { r.Body = "" },
			"version":           func(r *v1.SendSMSRequest) { r.Account.SettingsVersion = 2 },
		} {
			t.Run(name+" "+mode, func(t *testing.T) {
				request := sendRequest()
				change(request)
				response, err := executor.SendSMS(t.Context(), request)
				// The registry refuses an unknown settings version itself.
				if name != "version" && (err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED ||
					response.GetResult().GetFailureKind() != v1.FailureKind_FAILURE_KIND_VALIDATION) {
					t.Fatalf("unexpected result: %v, %v", response, err)
				}
			})
		}
	}
}

func TestCheckConnection(t *testing.T) {
	const identity = `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Arn>arn:aws:iam::123456789012:user/example</Arn><UserId>AIDAEXAMPLE</UserId><Account>123456789012</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`
	available, unavailable, unknown := v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	for _, tc := range []struct {
		name         string
		stsStatus    int
		stsBody      string
		status       int
		body         string
		access       v1.CheckState
		issue        v1.IssueKind
		quota        bool
		sandbox      bool
		identifiedBy string
	}{
		{name: "sandbox", stsStatus: 200, stsBody: identity, status: 200, body: `{"AccountAttributes":[{"Name":"ACCOUNT_TIER","Value":"SANDBOX"}]}`, access: available, quota: true, sandbox: true, identifiedBy: "123456789012"},
		{name: "production", stsStatus: 200, stsBody: identity, status: 200, body: `{"AccountAttributes":[{"Name":"ACCOUNT_TIER","Value":"PRODUCTION"}]}`, access: available, quota: true, identifiedBy: "123456789012"},
		{name: "no permission", stsStatus: 200, stsBody: identity, status: 400, body: `{"__type":"AccessDeniedException"}`, access: available, identifiedBy: "123456789012"},
		{name: "throttled", stsStatus: 200, stsBody: identity, status: 400, body: `{"__type":"ThrottlingException"}`, access: unknown, issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
		{name: "server failure", stsStatus: 200, stsBody: identity, status: 500, body: `{}`, access: unknown, issue: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		{name: "bad key", stsStatus: 403, stsBody: `<ErrorResponse><Error><Code>InvalidClientTokenId</Code><Message>no</Message></Error></ErrorResponse>`, access: unavailable, issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
	} {
		for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Host == "sts.eu-west-1.amazonaws.com" {
				w.WriteHeader(tc.stsStatus)
				_, _ = io.WriteString(w, tc.stsBody)
				return
			}
			if r.Header.Get("X-Amz-Target") != "PinpointSMSVoiceV2.DescribeAccountAttributes" {
				t.Errorf("unexpected call: %s %s", r.Host, r.Header.Get("X-Amz-Target"))
			}
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}) {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					Account: &v1.Account{ProviderId: awssms.ID, SettingsVersion: 1, Access: integrations.ByCredentials(account())},
				})
				if err != nil || report.GetAccess() != tc.access || report.GetIssue().GetKind() != tc.issue || report.GetAccountId() != tc.identifiedBy ||
					(report.GetSendQuota() != nil) != tc.quota || report.GetSendQuota().GetSandbox() != tc.sandbox {
					t.Fatalf("unexpected report: %v, %v", report, err)
				}
			})
		}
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
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return key, certificates{certificate: certificate}
}

// envelope is the JSON SNS posts, signed as AWS signs it with signature version 2.
func envelope(t *testing.T, key *rsa.PrivateKey, fields map[string]string) []byte {
	t.Helper()
	message := map[string]string{
		"Type": "Notification", "MessageId": "22b80b92-fdea-4c2c-8f9d-bdfb0c7bf324", "TopicArn": topic,
		"Timestamp": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), "SignatureVersion": "2", "SigningCertURL": certURL,
	}
	for name, value := range fields {
		message[name] = value
	}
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
	if err != nil {
		t.Fatal(err)
	}
	message["Signature"] = base64.StdEncoding.EncodeToString(signature)
	body, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func callbackRequest(body []byte) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: awssms.ID, SettingsVersion: 1, Access: integrations.ByCredentials(account())}, Method: http.MethodPost, Body: body,
	}
}

// The payloads are the examples of the AWS End User Messaging SMS user guide.
func event(status string, final bool) string {
	finalValue := "false"
	if final {
		finalValue = "true"
	}
	return `{"eventType":"TEXT_` + status + `","eventVersion":"1.0","eventTimestamp":1686975103470,"isFinal":` + finalValue +
		`,"originationPhoneNumber":"+12065550152","destinationPhoneNumber":"+14255550156","messageId":"862a8790-60c0-4430-9b2b-658bdexample","messageStatus":"` + status + `"}`
}

func TestDeliveryEvents(t *testing.T) {
	key, certs := signingKey(t)
	delivered, undelivered := v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
	for mode, executor := range both(t, awssms.NewWithCertificates(certs)) {
		for _, tc := range []struct {
			status string
			final  bool
			want   v1.DeliveryStatus
			kind   v1.FailureKind
		}{
			{"SUCCESSFUL", true, delivered, v1.FailureKind_FAILURE_KIND_UNSPECIFIED},
			{"DELIVERED", true, delivered, v1.FailureKind_FAILURE_KIND_UNSPECIFIED},
			{"INVALID", true, undelivered, v1.FailureKind_FAILURE_KIND_DESTINATION},
			{"CARRIER_BLOCKED", true, undelivered, v1.FailureKind_FAILURE_KIND_CONTENT},
			{"UNROUTABLE", true, undelivered, v1.FailureKind_FAILURE_KIND_PERMISSION},
			{"TTL_EXPIRED", true, undelivered, v1.FailureKind_FAILURE_KIND_UNSPECIFIED},
			{"UNKNOWN", true, v1.DeliveryStatus_DELIVERY_STATUS_UNSPECIFIED, v1.FailureKind_FAILURE_KIND_UNSPECIFIED},
			{"SUCCESSFUL", false, v1.DeliveryStatus_DELIVERY_STATUS_UNSPECIFIED, v1.FailureKind_FAILURE_KIND_UNSPECIFIED},
		} {
			t.Run(tc.status+" "+mode, func(t *testing.T) {
				response, err := executor.VerifyCallback(t.Context(),
					callbackRequest(envelope(t, key, map[string]string{"Message": event(tc.status, tc.final)})))
				if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED {
					t.Fatalf("unexpected result: %v, %v", response, err)
				}
				notices := response.GetSms().GetNotices()
				if tc.want == v1.DeliveryStatus_DELIVERY_STATUS_UNSPECIFIED {
					if response.GetResult() != nil {
						t.Fatalf("unexpected facts: %v", response)
					}
					return
				}
				if len(notices) != 1 || notices[0].GetStatus() != tc.want || notices[0].GetFailureKind() != tc.kind ||
					notices[0].GetEventId() != "22b80b92-fdea-4c2c-8f9d-bdfb0c7bf324" ||
					notices[0].GetMessageId() != "862a8790-60c0-4430-9b2b-658bdexample" || notices[0].GetDestination() != "+14255550156" {
					t.Fatalf("unexpected notices: %v", notices)
				}
			})
		}
	}
}

func TestRepliesConfirmationsAndRefusedCallbacks(t *testing.T) {
	key, certs := signingKey(t)
	other, _ := signingKey(t)
	const reply = `{"originationNumber":"+14255550182","destinationNumber":"+12125550101","messageKeyword":"JOIN","messageBody":"EXAMPLE","inboundMessageId":"cae173d2-66b9-564c-8309-21f858e9fb84","previousPublishedMessageId":"wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}`
	for mode, executor := range both(t, awssms.NewWithCertificates(certs)) {
		verify := func(t *testing.T, request *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
			t.Helper()
			response, err := executor.VerifyCallback(t.Context(), request)
			if err != nil {
				t.Fatal(err)
			}
			return response
		}
		t.Run("reply "+mode, func(t *testing.T) {
			updates := verify(t, callbackRequest(envelope(t, key, map[string]string{"Message": reply}))).GetSms().GetUpdates()
			if len(updates) != 1 || updates[0].GetDestination() != "+14255550182" || updates[0].GetText() != "EXAMPLE" ||
				updates[0].GetMessageId() != "cae173d2-66b9-564c-8309-21f858e9fb84" ||
				updates[0].GetEventId() != "22b80b92-fdea-4c2c-8f9d-bdfb0c7bf324" || updates[0].GetOptedOut() {
				t.Fatalf("unexpected updates: %v", updates)
			}
		})
		t.Run("subscription "+mode, func(t *testing.T) {
			const subscribe = "https://sns.eu-west-1.amazonaws.com/?Action=ConfirmSubscription&Token=example"
			response := verify(t, callbackRequest(envelope(t, key, map[string]string{
				"Type": "SubscriptionConfirmation", "Message": "You have chosen to subscribe", "SubscribeURL": subscribe, "Token": "example",
			})))
			if response.GetConfirmationUrl() != subscribe {
				t.Fatalf("unexpected response: %v", response)
			}
		})
		stale := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)
		tampered := callbackRequest([]byte(strings.Replace(string(envelope(t, key, map[string]string{"Message": reply})), "EXAMPLE", "CHANGED", 1)))
		noTopic := callbackRequest(envelope(t, key, map[string]string{"Message": reply}))
		delete(noTopic.Account.GetCredentials().GetValues(), "topic")
		get := callbackRequest(envelope(t, key, map[string]string{"Message": reply}))
		get.Method = http.MethodGet
		for _, tc := range []struct {
			name    string
			request *v1.VerifyCallbackRequest
			want    v1.CallbackOutcome
		}{
			{"forged", callbackRequest(envelope(t, other, map[string]string{"Message": reply})), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			{"tampered", tampered, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			{"another topic", callbackRequest(envelope(t, key, map[string]string{"Message": reply, "TopicArn": topic + "-other"})), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			{"no topic", noTopic, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			{"foreign certificate", callbackRequest(envelope(t, key, map[string]string{"Message": reply, "SigningCertURL": "https://example.com/c.pem"})), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			{"stale", callbackRequest(envelope(t, key, map[string]string{"Message": reply, "Timestamp": stale})), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			{"not JSON", callbackRequest([]byte(`{`)), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
			{"not a POST", get, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
			{"event without a recipient", callbackRequest(envelope(t, key, map[string]string{"Message": `{"eventType":"TEXT_DELIVERED","isFinal":true,"messageStatus":"DELIVERED"}`})), v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE},
			{"plain text", callbackRequest(envelope(t, key, map[string]string{"Message": "test"})), v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED},
			{"unknown payload", callbackRequest(envelope(t, key, map[string]string{"Message": `{"example":true}`})), v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED},
		} {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				if response := verify(t, tc.request); response.GetOutcome() != tc.want || response.GetResult() != nil {
					t.Fatalf("unexpected response: %v", response)
				}
			})
		}
	}
}

func TestAnUnreadableCertificateIsAnError(t *testing.T) {
	key, _ := signingKey(t)
	for mode, executor := range both(t, awssms.NewWithCertificates(certificates{err: errors.New("unreachable")})) {
		t.Run(mode, func(t *testing.T) {
			response, err := executor.VerifyCallback(t.Context(),
				callbackRequest(envelope(t, key, map[string]string{"Message": "test"})))
			if err == nil {
				t.Fatalf("unexpected response: %v", response)
			}
		})
	}
}

func TestSettingsVersions(t *testing.T) {
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"MessageId":"example"}`)
	}))
	t.Cleanup(fixture.Close)
	address, err := url.Parse(fixture.URL)
	if err != nil {
		t.Fatal(err)
	}
	registry := executor.NewRegistry()
	if err := registry.Register(awssms.New(&http.Client{Transport: redirect{address}})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, awssms.ID, func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
		response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
			Account: &v1.Account{ProviderId: awssms.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)}, Settings: example.Sender,
			To: "+12025550101", Body: "Example",
		})
		if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
			t.Fatalf("unexpected result: %v, %v", response, err)
		}
	})
}
