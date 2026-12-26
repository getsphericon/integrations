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

// Only these bounded outcomes reach telemetry. Provider errors and response
// details can contain account data or echo the submitted message.
func observeProviderCall[Request, Response any](ctx context.Context, registry *Registry, entry registration, operation string, request *Request, call func(context.Context, *Request) (*Response, error)) (*Response, error) {
	start := time.Now()
	ctx, span := registry.telemetry.tracer.Start(ctx, "provider."+operation,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("provider.id", entry.manifest.GetProviderId())))
	defer span.End()
	response, err := call(ctx, request)
	result := providerResult(response, err)
	if result != "ok" {
		span.SetStatus(codes.Error, result)
	}
	labels := attribute.NewSet(attribute.String("operation", operation), attribute.String("result", result))
	span.SetAttributes(labels.ToSlice()...)
	if duration := registry.telemetry.duration; duration != nil {
		duration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributeSet(labels))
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
	case interface{ GetIssue() v1.CheckIssue }:
		if result.GetIssue() != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return "unavailable"
		}
	}
	return "ok"
}
