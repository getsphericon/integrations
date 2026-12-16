package integrations_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/vonage"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

const acceptedID = "aaaaaaaa-bbbb-4ccc-8ddd-0123456789ab"

func TestExecutorAcceptsSMS(t *testing.T) {
	withExecutors(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		key, secret, ok := r.BasicAuth()
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
			r.Method != http.MethodPost || key != "example-key" || secret != "example-secret" || !ok ||
			body["to"] != "447700900000" || body["from"] != "Example" ||
			body["channel"] != "sms" || body["message_type"] != "text" || body["text"] != "Hello" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(w, `{"message_uuid":%q}`, acceptedID)
	}), func(t *testing.T, executor integrations.Executor) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		providers, err := executor.ListProviders(ctx)
		if err != nil || len(providers) != 1 || providers[0].GetProviderId() != "vonage" ||
			len(providers[0].GetCapabilities()) != 1 || providers[0].GetCapabilities()[0] != integrationv1.Capability_CAPABILITY_SMS_SEND {
			t.Fatalf("expected a Vonage SMS manifest, got %v, %v", providers, err)
		}
		response, err := executor.SendSMS(ctx, testRequest())
		if err != nil || response.GetOutcome() != integrationv1.SendOutcome_SEND_OUTCOME_ACCEPTED || response.GetMessageId() != acceptedID {
			t.Fatalf("expected provider acceptance ID, got %v, %v", response, err)
		}
	})
}

func TestExecutorClassifiesProviderOutcomes(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		outcome integrationv1.SendOutcome
		kind    integrationv1.FailureKind
		code    string
	}{
		{"invalid message", 422, "private input", integrationv1.SendOutcome_SEND_OUTCOME_REFUSED, integrationv1.FailureKind_FAILURE_KIND_VALIDATION, "invalid_message"},
		{"wrong credentials", 401, "private upstream detail", integrationv1.SendOutcome_SEND_OUTCOME_REFUSED, integrationv1.FailureKind_FAILURE_KIND_AUTHENTICATION, "unauthorized"},
		{"missing permission", 403, "private upstream detail", integrationv1.SendOutcome_SEND_OUTCOME_REFUSED, integrationv1.FailureKind_FAILURE_KIND_PERMISSION, "forbidden"},
		{"throttled", 429, "private upstream detail", integrationv1.SendOutcome_SEND_OUTCOME_REFUSED, integrationv1.FailureKind_FAILURE_KIND_THROTTLED, "rate_limited"},
		{"malformed acceptance", 202, "{", integrationv1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, integrationv1.FailureKind_FAILURE_KIND_AMBIGUOUS, "invalid_provider_response"},
		{"missing message ID", 202, "{}", integrationv1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, integrationv1.FailureKind_FAILURE_KIND_AMBIGUOUS, "invalid_provider_response"},
		{"invalid message ID", 202, `{"message_uuid":"private upstream detail"}`, integrationv1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, integrationv1.FailureKind_FAILURE_KIND_AMBIGUOUS, "invalid_provider_response"},
		{"upstream failure", 503, "private upstream detail", integrationv1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, integrationv1.FailureKind_FAILURE_KIND_AMBIGUOUS, "unexpected_provider_status"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			withExecutors(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}), func(t *testing.T, executor integrations.Executor) {
				response, err := executor.SendSMS(t.Context(), testRequest())
				if err != nil || response.GetOutcome() != tc.outcome || response.GetFailureKind() != tc.kind ||
					response.GetCode() != tc.code || response.GetMessageId() != "" {
					t.Fatalf("expected %v/%v with code %q, got %v, %v", tc.outcome, tc.kind, tc.code, response, err)
				}
			})
		})
	}
}

func TestExecutorDoesNotReplayWhenProviderResponseIsLost(t *testing.T) {
	var attempts atomic.Int32
	withExecutors(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"message_uuid":`)
	}), func(t *testing.T, executor integrations.Executor) {
		before := attempts.Load()
		response, err := executor.SendSMS(t.Context(), testRequest())
		if err != nil || response.GetOutcome() != integrationv1.SendOutcome_SEND_OUTCOME_UNCONFIRMED ||
			response.GetCode() != "provider_transport" {
			t.Fatalf("expected unconfirmed after truncated acceptance, got %v, %v", response, err)
		}
		if got := attempts.Load() - before; got != 1 {
			t.Fatalf("expected one provider attempt, got %d", got)
		}
	})
}

func TestExecutorPropagatesDeadline(t *testing.T) {
	canceled := make(chan struct{}, 1)
	withExecutors(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		canceled <- struct{}{}
	}), func(t *testing.T, executor integrations.Executor) {
		probe, stopProbe := context.WithTimeout(t.Context(), 5*time.Second)
		defer stopProbe()
		if _, err := executor.ListProviders(probe); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
		defer cancel()
		response, err := executor.SendSMS(ctx, testRequest())
		if response != nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected a deadline with unknown acceptance, got %v, %v", response, err)
		}
		select {
		case <-canceled:
		case <-probe.Done():
			t.Fatal("provider request did not observe deadline cancellation")
		}
	})
}

func TestRemoteDoesNotReplayWhenRPCResponseIsLost(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var attempts atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(w, `{"message_uuid":%q}`, acceptedID)
	}))
	t.Cleanup(provider.Close)
	registry := integrations.NewRegistry()
	if err := registry.Register(vonage.New(provider.Client(), provider.URL)); err != nil {
		t.Fatal(err)
	}

	registryServer := grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		response, err := handler(ctx, req)
		if info.FullMethod == integrationv1.ExecutorService_SendSMS_FullMethodName && err == nil {
			if response.(*integrationv1.SendSMSResponse).GetOutcome() != integrationv1.SendOutcome_SEND_OUTCOME_ACCEPTED {
				return nil, status.Error(codes.Internal, "fixture provider did not accept the message")
			}
			return nil, status.Error(codes.Unavailable, "fixture dropped the response")
		}
		return response, err
	})
	remote := newRemoteFixture(t, registry, registryServer)
	response, err := remote.SendSMS(ctx, testRequest())
	if response != nil || status.Code(err) != codes.Unavailable {
		t.Fatalf("expected unknown acceptance after lost RPC response, got %v, %v", response, err)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("expected one provider attempt, got %d", got)
	}
}

func testRequest() *integrationv1.SendSMSRequest {
	return &integrationv1.SendSMSRequest{
		ProviderId: "vonage", ApiKey: "example-key", ApiSecret: "example-secret",
		From: "Example", To: "+447700900000", Body: "Hello",
	}
}

func withExecutors(t *testing.T, handler http.Handler, check func(*testing.T, integrations.Executor)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			provider := httptest.NewServer(handler)
			t.Cleanup(provider.Close)

			registry := integrations.NewRegistry()
			if err := registry.Register(vonage.New(provider.Client(), provider.URL)); err != nil {
				t.Fatal(err)
			}
			if mode == "embedded" {
				check(t, registry)
				return
			}

			check(t, newRemoteFixture(t, registry))
		})
	}
}

func newRemoteFixture(t *testing.T, registry *integrations.Registry, options ...grpc.ServerOption) integrations.Executor {
	t.Helper()
	listener := bufconn.Listen(1 << 16)
	server := grpc.NewServer(options...)
	integrations.RegisterServer(server, registry)
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		_ = listener.Close()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	conn, err := grpc.NewClient("passthrough:///fixture",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultServiceConfig(`{
			"methodConfig": [{
				"name": [{"service": "integration.v1.ExecutorService", "method": "SendSMS"}],
				"retryPolicy": {
					"MaxAttempts": 3,
					"InitialBackoff": "0.001s",
					"MaxBackoff": "0.001s",
					"BackoffMultiplier": 1,
					"RetryableStatusCodes": ["UNAVAILABLE"]
				}
			}]
		}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return integrations.NewRemote(conn)
}
