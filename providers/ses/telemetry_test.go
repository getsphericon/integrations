package ses_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/protobuf/testing/protocmp"
)

func TestSESSendSpanNamesTheCodeOfAFailedCall(t *testing.T) {
	// A message of SES can hold account data and echo the submitted message.
	const text = "Email address person@example.com of account 123456789012 is not verified"
	senderRefused := refused(v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION)
	for _, tc := range []struct {
		status     int
		code, want string
		result     *v1.SendResult
	}{
		{400, "AccountSuspendedException", "AccountSuspendedException", senderRefused},
		{400, "SendingPausedException", "SendingPausedException", senderRefused},
		{403, "AccessDenied", "AccessDenied", senderRefused},
		{403, "AccessDeniedException", "AccessDeniedException", senderRefused},
		{400, "MailFromDomainNotVerifiedException", "MailFromDomainNotVerifiedException", senderRefused},
		{404, "NotFoundException", "NotFoundException", senderRefused},
		{400, "MessageRejected", "MessageRejected", refused(v1.Diagnostic_DIAGNOSTIC_MESSAGE_REJECTED, v1.FailureKind_FAILURE_KIND_CONTENT)},
		{403, "ExpiredTokenException", "ExpiredTokenException", refused(v1.Diagnostic_DIAGNOSTIC_SENDER_CONFIGURATION, v1.FailureKind_FAILURE_KIND_AUTHENTICATION)},
		{429, "TooManyRequestsException", "TooManyRequestsException", refused(v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED)},
		{400, "person@example.com", "other", refused(v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.FailureKind_FAILURE_KIND_UNSPECIFIED)},
		{504, "", "other", unconfirmed()},
	} {
		t.Run(fmt.Sprintf("%d %s", tc.status, tc.code), func(t *testing.T) {
			failure := answer(tc.status, tc.code, jsontest.Of(object{"message": text}))
			eachRecorded(t, failure, func(t *testing.T, response *v1.SendEmailResponse, spans []sdktrace.ReadOnlySpan) {
				assert.Empty(t, cmp.Diff(&v1.SendEmailResponse{Result: tc.result}, response, protocmp.Transform()))
				span := spanNamed(t, spans, "SES.SendEmail")
				assert.Equal(t, []attribute.KeyValue{attribute.String("error.type", tc.want)}, attributesNamed(span, "error.type"))
				assert.Equal(t, sdktrace.Status{Code: codes.Error, Description: tc.want}, span.Status())
				for _, span := range spans {
					captured := fmt.Sprint(span.Name(), span.Attributes(), span.Events(), span.Status())
					for _, word := range []string{"person@example.com", "123456789012", "not verified"} {
						assert.NotContains(t, captured, word)
					}
				}
			})
		})
	}
}

// The AWS SDK labels its error count with the code as the endpoint returned it, so none of its
// metrics are recorded.
func TestSESRefusedSendRecordsNoMetricOfTheSDK(t *testing.T) {
	metrics := integrationstest.RecordMetrics(t)
	each(t, answer(http.StatusBadRequest, "person@example.com", `{}`), func(t *testing.T, executor integrations.Executor, s *service) {
		send(t, executor, message("person@example.com"))
		assert.Equal(t, []string{sendCall}, s.names())
	})
	metrics("operation=SendEmail,result=refused", 2, "person", "example.com")
}

func TestSESSendSpansOfARefusedAndAnAcceptedSend(t *testing.T) {
	for name, tc := range map[string]struct {
		answer     http.HandlerFunc
		diagnostic []attribute.KeyValue
		errorType  []attribute.KeyValue
		status     codes.Code
	}{
		"refused": {
			answer:     answer(http.StatusBadRequest, "MessageRejected", `{"message":"private provider detail"}`),
			diagnostic: []attribute.KeyValue{attribute.String("provider.diagnostic", "DIAGNOSTIC_MESSAGE_REJECTED")},
			errorType:  []attribute.KeyValue{attribute.String("error.type", "MessageRejected")},
			status:     codes.Error,
		},
		"accepted": {answer: answer(http.StatusOK, "", `{"MessageId":"message-accepted"}`), status: codes.Unset},
	} {
		t.Run(name, func(t *testing.T) {
			eachRecorded(t, tc.answer, func(t *testing.T, _ *v1.SendEmailResponse, spans []sdktrace.ReadOnlySpan) {
				assert.Equal(t, tc.diagnostic, attributesNamed(spanNamed(t, spans, "provider.SendEmail"), "provider.diagnostic"))
				span := spanNamed(t, spans, "SES.SendEmail")
				assert.Equal(t, tc.errorType, attributesNamed(span, "error.type"))
				assert.Equal(t, tc.status, span.Status().Code)
			})
		})
	}
}

// eachRecorded sends one email, embedded and over gRPC, to a service that gives the answer, and hands over the response
// and the spans of that send.
func eachRecorded(t *testing.T, answer http.HandlerFunc, run func(t *testing.T, response *v1.SendEmailResponse, spans []sdktrace.ReadOnlySpan)) {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	traces := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { _ = traces.Shutdown(t.Context()) })
	old := otel.GetTracerProvider()
	otel.SetTracerProvider(traces)
	t.Cleanup(func() { otel.SetTracerProvider(old) })

	each(t, answer, func(t *testing.T, executor integrations.Executor, _ *service) {
		before := len(recorder.Ended())
		response := send(t, executor, message("person@example.com"))
		run(t, response, recorder.Ended()[before:])
	})
}

func attributesNamed(span sdktrace.ReadOnlySpan, name attribute.Key) []attribute.KeyValue {
	var named []attribute.KeyValue
	for _, value := range span.Attributes() {
		if value.Key == name {
			named = append(named, value)
		}
	}
	return named
}

func spanNamed(t *testing.T, spans []sdktrace.ReadOnlySpan, name string) sdktrace.ReadOnlySpan {
	t.Helper()
	for _, span := range spans {
		if span.Name() == name {
			return span
		}
	}
	require.Fail(t, "no span "+name)
	return nil
}
