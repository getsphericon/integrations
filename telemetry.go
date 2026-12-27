package integrations

import (
	"context"
	"errors"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

const telemetryScope = "github.com/getsphericon/integrations"

type providerTelemetry struct {
	tracer   trace.Tracer
	duration metric.Float64Histogram
}

func newProviderTelemetry() providerTelemetry {
	duration, err := otel.Meter(telemetryScope).Float64Histogram("sphericon.provider.operation.duration", metric.WithUnit("s"))
	if err != nil {
		otel.Handle(err)
	}
	return providerTelemetry{tracer: otel.Tracer(telemetryScope), duration: duration}
}

// observe records one call of a provider's adapter. Only bounded values reach telemetry: provider
// errors and response details can contain account data or echo the submitted message.
func observe[Response message](ctx context.Context, telemetry providerTelemetry, providerID, operation string, call func(context.Context) (Response, error)) (Response, error) {
	start := time.Now()
	ctx, span := telemetry.tracer.Start(ctx, "provider."+operation,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("provider.id", providerID)))
	defer span.End()
	response, err := call(ctx)
	result := providerResult(response, err)
	if result != "ok" {
		span.SetStatus(codes.Error, result)
	}
	labels := attribute.NewSet(attribute.String("operation", operation), attribute.String("result", result))
	span.SetAttributes(labels.ToSlice()...)
	// Why a call did not succeed goes on the span only, the duration metric is not labelled by it.
	if answer, ok := any(response).(interface{ GetDiagnostic() v1.Diagnostic }); ok &&
		err == nil && answer.GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_UNSPECIFIED {
		span.SetAttributes(attribute.String("provider.diagnostic", answer.GetDiagnostic().String()))
	}
	if telemetry.duration != nil {
		telemetry.duration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributeSet(labels))
	}
	return response, err
}

func providerResult(response any, err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case err != nil:
		return "error"
	}
	switch result := response.(type) {
	case interface{ GetOutcome() v1.SendOutcome }:
		switch result.GetOutcome() {
		case v1.SendOutcome_SEND_OUTCOME_ACCEPTED:
			return "ok"
		case v1.SendOutcome_SEND_OUTCOME_REFUSED:
			return "refused"
		case v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED:
			return "unconfirmed"
		default:
			return "error"
		}
	case interface{ GetOutcome() v1.CallbackOutcome }:
		if result.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED {
			return "rejected"
		}
		if incomplete, ok := response.(interface{ GetIncomplete() bool }); ok && incomplete.GetIncomplete() {
			return "partial"
		}
	case interface{ GetDiagnostic() v1.Diagnostic }:
		if result.GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_UNSPECIFIED {
			return "refused"
		}
	case interface{ GetIssue() *v1.Issue }:
		if result.GetIssue() != nil {
			return "unavailable"
		}
	}
	return "ok"
}
