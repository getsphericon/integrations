package ses_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/ses"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestSESSendSpanNamesTheCodeOfAFailedCall(t *testing.T) {
	// A message of SES can hold account data and echo the submitted message.
	const message = "Email address person@example.com of account 123456789012 is not verified"
	for _, fixture := range []struct {
		status     int
		code, want string
		diagnostic v1.Diagnostic
		kind       v1.FailureKind
	}{
		{400, "AccountSuspendedException", "AccountSuspendedException", v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION},
		{400, "SendingPausedException", "SendingPausedException", v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION},
		{403, "AccessDenied", "AccessDenied", v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION},
		{403, "AccessDeniedException", "AccessDeniedException", v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION},
		{400, "MailFromDomainNotVerifiedException", "MailFromDomainNotVerifiedException", v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION},
		{404, "NotFoundException", "NotFoundException", v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION},
		{400, "MessageRejected", "MessageRejected", v1.Diagnostic_DIAGNOSTIC_MESSAGE_REJECTED, v1.FailureKind_FAILURE_KIND_CONTENT},
		{403, "ExpiredTokenException", "ExpiredTokenException", v1.Diagnostic_DIAGNOSTIC_SENDER_CONFIGURATION, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
		{429, "TooManyRequestsException", "TooManyRequestsException", v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED},
		{400, "person@example.com", "other", v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.FailureKind_FAILURE_KIND_UNSPECIFIED},
		{504, "", "other", v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
	} {
		t.Run(fmt.Sprintf("%d %s", fixture.status, fixture.code), func(t *testing.T) {
			send := sendRecorded(t, fixture.status, fixture.code, map[string]string{"message": message})
			for mode, recorded := range send {
				t.Run(mode, func(t *testing.T) {
					response, spans := recorded()
					if response.GetResult().GetDiagnostic() != fixture.diagnostic || response.GetResult().GetFailureKind() != fixture.kind {
						t.Fatalf("unexpected response: %v", response)
					}
					span := spanNamed(t, spans, "SES.SendEmail")
					if !slices.Contains(span.Attributes(), attribute.String("error.type", fixture.want)) ||
						span.Status().Code != codes.Error || span.Status().Description != fixture.want {
						t.Fatalf("want the code %s and an error status, got %v %v", fixture.want, span.Attributes(), span.Status())
					}
					for _, span := range spans {
						captured := fmt.Sprint(span.Name(), span.Attributes(), span.Events(), span.Status())
						for _, word := range []string{"person@example.com", "123456789012", "not verified"} {
							if strings.Contains(captured, word) {
								t.Fatalf("the span %s holds a part of the message", span.Name())
							}
						}
					}
				})
			}
		})
	}
}

// The AWS SDK labels its error count with the code as the endpoint returned it, so none of its
// metrics are recorded.
func TestSESRefusedSendRecordsNoMetricOfTheSDK(t *testing.T) {
	check := integrationstest.RecordMetrics(t)
	for _, send := range sendRecorded(t, 400, "person@example.com", nil) {
		send()
	}
	check("operation=SendEmail,result=refused", 2, "person", "example.com")
}

func TestSESSendSpansOfARefusedAndAnAcceptedSend(t *testing.T) {
	for _, fixture := range []struct {
		name       string
		status     int
		errorType  string
		body       map[string]string
		diagnostic []attribute.KeyValue
		failed     bool
	}{
		{"refused", 400, "MessageRejected", map[string]string{"message": "private provider detail"},
			[]attribute.KeyValue{attribute.String("provider.diagnostic", "DIAGNOSTIC_MESSAGE_REJECTED")}, true},
		{"accepted", 200, "", map[string]string{"MessageId": "message-accepted"}, nil, false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			for mode, recorded := range sendRecorded(t, fixture.status, fixture.errorType, fixture.body) {
				t.Run(mode, func(t *testing.T) {
					_, spans := recorded()
					var diagnostic []attribute.KeyValue
					for _, value := range spanNamed(t, spans, "provider.SendEmail").Attributes() {
						if value.Key == "provider.diagnostic" {
							diagnostic = append(diagnostic, value)
						}
					}
					if !slices.Equal(diagnostic, fixture.diagnostic) {
						t.Fatalf("want the diagnostic %v, got %v", fixture.diagnostic, diagnostic)
					}
					send := spanNamed(t, spans, "SES.SendEmail")
					named := slices.ContainsFunc(send.Attributes(), func(value attribute.KeyValue) bool { return value.Key == "error.type" })
					if named != fixture.failed || (send.Status().Code == codes.Error) != fixture.failed {
						t.Fatalf("unexpected SES span: %v %v", send.Attributes(), send.Status())
					}
				})
			}
		})
	}
}

// sendRecorded sends one email, embedded and remote, to an endpoint that gives the answer, and returns
// for each mode the response and the spans of that send.
func sendRecorded(t *testing.T, status int, errorType string, body map[string]string) map[string]func() (*v1.SendEmailResponse, []sdktrace.ReadOnlySpan) {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	traces := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { _ = traces.Shutdown(t.Context()) })
	old := otel.GetTracerProvider()
	otel.SetTracerProvider(traces)
	t.Cleanup(func() { otel.SetTracerProvider(old) })

	endpoint := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Amzn-Errortype", errorType)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(endpoint.Close)
	registry := executor.NewRegistry()
	if err := registry.Register(ses.New(endpoint.Client())); err != nil {
		t.Fatal(err)
	}
	modes := map[string]func() (*v1.SendEmailResponse, []sdktrace.ReadOnlySpan){}
	for mode, executor := range map[string]integrations.EmailExecutor{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		modes[mode] = func() (*v1.SendEmailResponse, []sdktrace.ReadOnlySpan) {
			before := len(recorder.Ended())
			response, err := executor.SendEmail(t.Context(), &v1.SendEmailRequest{
				Account: &v1.Account{
					ProviderId: ses.ID, SettingsVersion: 1,
					Access: integrations.ByCredentials(map[string]string{"region": "eu-west-1", "accessKeyId": "fixture", "secretAccessKey": "fixture-secret", "endpoint": endpoint.URL}),
				},
				EnvelopeFrom: "sender@example.com", EnvelopeTo: []string{"person@example.com"},
				Mime: []byte("Subject: private message\r\n\r\nPrivate body\r\n"),
			})
			if err != nil {
				t.Fatal(err)
			}
			return response, recorder.Ended()[before:]
		}
	}
	return modes
}

func spanNamed(t *testing.T, spans []sdktrace.ReadOnlySpan, name string) sdktrace.ReadOnlySpan {
	t.Helper()
	for _, span := range spans {
		if span.Name() == name {
			return span
		}
	}
	t.Fatalf("no span %s", name)
	return nil
}
