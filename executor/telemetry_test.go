package executor_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

const (
	fixtureCredential = "fixture" + "-secret"
	callbackPayload   = "fixture-callback-payload"
	callData          = fixtureCredential + " person@example.com private-message " + callbackPayload
)

type telemetryProvider struct{}

func (p telemetryProvider) provider() integrations.Provider {
	return integrations.Provider{Manifest: p.manifest(), SMS: p, OAuth: p}
}

func (telemetryProvider) manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId: "fixture", DisplayName: "Fixture", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Capabilities: []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND},
		Oauth:        &v1.OAuthSetup{},
	}
}

func (telemetryProvider) SendSMS(context.Context, *v1.SendSMSRequest) (*v1.SendSMSResponse, error) {
	return &v1.SendSMSResponse{Result: &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED}}, nil
}

func (telemetryProvider) OAuth(_ context.Context, request *v1.OAuthRequest) (*v1.OAuthResponse, error) {
	return nil, errors.New(request.GetAccount().GetOauthClient().GetClientSecret() + " " + request.GetExchange().GetCallbackQuery())
}

func TestExecutorTelemetryCorrelatesWithoutProviderPayloads(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(fmt.Sprintf("remote=%v", remote), func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			traces := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			t.Cleanup(func() { _ = traces.Shutdown(t.Context()) })
			reader := sdkmetric.NewManualReader()
			metrics := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			t.Cleanup(func() { _ = metrics.Shutdown(t.Context()) })
			oldTracer, oldMeter := otel.GetTracerProvider(), otel.GetMeterProvider()
			otel.SetTracerProvider(traces)
			otel.SetMeterProvider(metrics)
			t.Cleanup(func() {
				otel.SetTracerProvider(oldTracer)
				otel.SetMeterProvider(oldMeter)
			})

			registry := executor.NewRegistry()
			if err := registry.Register(telemetryProvider{}.provider()); err != nil {
				t.Fatal(err)
			}
			var calls integrations.Executor = registry
			if remote {
				listener := bufconn.Listen(1 << 20)
				server := grpc.NewServer(grpc.StatsHandler(otelgrpc.NewServerHandler(otelgrpc.WithPropagators(propagation.TraceContext{}))))
				executor.RegisterServer(server, registry)
				go func() { _ = server.Serve(listener) }()
				t.Cleanup(server.Stop)
				conn, err := grpc.NewClient("passthrough:///fixture",
					grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
					grpc.WithTransportCredentials(insecure.NewCredentials()),
					grpc.WithStatsHandler(otelgrpc.NewClientHandler(otelgrpc.WithPropagators(propagation.TraceContext{}))),
				)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = conn.Close() })
				calls = executor.NewRemote(conn)
			}

			ctx, worker := traces.Tracer("test").Start(t.Context(), "send worker")
			defer worker.End()
			response, err := calls.SendSMS(ctx, &v1.SendSMSRequest{
				Account: &v1.Account{ProviderId: "fixture", SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"password": fixtureCredential})}, To: "person@example.com", Body: "private-message",
			})
			if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED {
				t.Fatalf("expected provider refusal, got %v", err)
			}
			_, err = calls.OAuth(ctx, &v1.OAuthRequest{
				Account: &v1.Account{
					ProviderId: "fixture", SettingsVersion: 1, Id: "fixture-account",
					Access: &v1.Account_OauthClient{OauthClient: &v1.OAuthClient{ClientSecret: fixtureCredential}},
				},
				Operation: &v1.OAuthRequest_Exchange{Exchange: &v1.OAuthExchange{CallbackQuery: callbackPayload}},
			})
			if err == nil {
				t.Fatal("expected an OAuth refusal")
			}
			assertNoCallData(t, err.Error())

			spans := recorder.Ended()
			var provider, client, server sdktrace.ReadOnlySpan
			for _, span := range spans {
				switch {
				case span.Name() == "provider.SendSMS":
					provider = span
				case span.SpanKind() == trace.SpanKindClient && strings.HasSuffix(span.Name(), "/SendSMS"):
					client = span
				case span.SpanKind() == trace.SpanKindServer && strings.HasSuffix(span.Name(), "/SendSMS"):
					server = span
				}
				assertNoCallData(t, fmt.Sprint(span.Name(), span.Attributes(), span.Events(), span.Status()))
			}
			if provider == nil || provider.SpanContext().TraceID() != worker.SpanContext().TraceID() {
				t.Fatal("missing provider span in worker trace")
			}
			if !slices.Contains(provider.Attributes(), attribute.String("provider.diagnostic", "DIAGNOSTIC_PROVIDER_REFUSED")) {
				t.Fatalf("missing the diagnostic of the refusal: %v", provider.Attributes())
			}
			if remote {
				if client == nil || server == nil || provider.Parent().SpanID() != server.SpanContext().SpanID() ||
					server.Parent().SpanID() != client.SpanContext().SpanID() || client.Parent().SpanID() != worker.SpanContext().SpanID() {
					t.Fatal("provider span must descend from server, client, and worker")
				}
			} else if provider.Parent().SpanID() != worker.SpanContext().SpanID() {
				t.Fatal("provider span must descend directly from worker")
			}

			var collected metricdata.ResourceMetrics
			if err := reader.Collect(t.Context(), &collected); err != nil {
				t.Fatal(err)
			}
			for _, scope := range collected.ScopeMetrics {
				for _, instrument := range scope.Metrics {
					assertNoCallData(t, fmt.Sprintf("%+v", instrument))
					if instrument.Name != "sphericon.provider.operation.duration" {
						continue
					}
					points := instrument.Data.(metricdata.Histogram[float64]).DataPoints
					want := map[string]bool{"operation=SendSMS,result=refused": true, "operation=OAuth,result=error": true}
					for _, point := range points {
						label := point.Attributes.Encoded(attribute.DefaultEncoder())
						if point.Count != 1 || !want[label] {
							t.Fatalf("unexpected provider metric: %+v", point)
						}
						delete(want, label)
					}
					if len(want) != 0 {
						t.Fatalf("missing provider metrics: %v", want)
					}
					return
				}
			}
			t.Fatal("missing bounded provider operation metric")
		})
	}
}

func TestVerificationSettingsNeverReachTelemetry(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	traces := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { _ = traces.Shutdown(t.Context()) })
	old := otel.GetTracerProvider()
	otel.SetTracerProvider(traces)
	t.Cleanup(func() { otel.SetTracerProvider(old) })

	registry := executor.NewRegistry()
	if err := registry.Register((&integrationstest.ManagedSupportDesk{}).Provider()); err != nil {
		t.Fatal(err)
	}
	response, err := registry.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{
			ProviderId: integrationstest.SupportDeskProviderID, SettingsVersion: 1, Id: "desk-42",
			Access: integrations.ByCredentials(map[string]string{"apiKey": "desk-key"}),
		},
		TopicId: "ticket-closed",
		Url:     "https://example.com/callback", Active: true,
	})
	secret := response.GetVerificationSettings()["secret"]
	if err != nil || secret == "" || len(recorder.Ended()) != 1 {
		t.Fatalf("expected one traced subscription with a secret: %v", err)
	}
	span := recorder.Ended()[0]
	if strings.Contains(fmt.Sprint(span.Name(), span.Attributes(), span.Events(), span.Status()), secret) {
		t.Fatal("telemetry contains a verification setting")
	}
}

func assertNoCallData(t *testing.T, captured string) {
	t.Helper()
	for _, value := range strings.Fields(callData) {
		if strings.Contains(captured, value) {
			t.Fatal("telemetry contains provider call data")
		}
	}
}

// callbackAnswer answers every callback with what a test gives it.
type callbackAnswer struct{ response *v1.VerifyCallbackResponse }

func (a callbackAnswer) VerifyCallback(context.Context, *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	return a.response, nil
}

func TestTelemetryTellsWhatBecameOfACallback(t *testing.T) {
	order := &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: &v1.Order{}}}
	for result, answer := range map[string]*v1.VerifyCallbackResponse{
		"partial": {Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, Incomplete: true},
		// An answer that is not passed on is no success.
		"error": {
			Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
			Result: &v1.VerifyCallbackResponse_BusinessEvents{
				BusinessEvents: &v1.BusinessEvents{Operations: []*v1.EventSourceResult{order}},
			},
		},
	} {
		t.Run(result, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			traces := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			t.Cleanup(func() { _ = traces.Shutdown(t.Context()) })
			old := otel.GetTracerProvider()
			otel.SetTracerProvider(traces)
			t.Cleanup(func() { otel.SetTracerProvider(old) })

			registry := executor.NewRegistry()
			provider := telemetryProvider{}.provider()
			provider.Manifest.Capabilities = append(provider.Manifest.Capabilities, v1.Capability_CAPABILITY_DELIVERY_CALLBACK)
			provider.Callbacks = callbackAnswer{answer}
			if err := registry.Register(provider); err != nil {
				t.Fatal(err)
			}
			if _, err := registry.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
				Account: &v1.Account{ProviderId: "fixture", SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"secret": fixtureCredential})}, Method: "POST", Url: "https://example.com/callback",
				Body: []byte(callbackPayload),
			}); (err != nil) != (result == "error") {
				t.Fatal(err)
			}
			spans := recorder.Ended()
			if len(spans) != 1 || !slices.Contains(spans[0].Attributes(), attribute.String("result", result)) {
				t.Fatalf("want one provider span with the result %s, got %v", result, spans)
			}
			assertNoCallData(t, fmt.Sprint(spans[0].Attributes(), spans[0].Events(), spans[0].Status()))
		})
	}
}
