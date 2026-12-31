package executor_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/meta"
	"github.com/getsphericon/integrations/providers/plivo"
	"github.com/getsphericon/integrations/providers/rudderstack"
	"github.com/getsphericon/integrations/providers/segment"
	"github.com/getsphericon/integrations/providers/ses"
	"github.com/getsphericon/integrations/providers/shopify"
	"github.com/getsphericon/integrations/providers/smtp"
	"github.com/getsphericon/integrations/providers/telegram"
	"github.com/getsphericon/integrations/providers/twilio"
	"github.com/getsphericon/integrations/providers/vonage"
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
		if _, err := fmt.Fprintf(w, `{"message_uuid":%q}`, acceptedID); err != nil {
			t.Errorf("write response: %v", err)
		}
	}), func(t *testing.T, executor integrations.Executor) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		providers, err := executor.ListProviders(ctx)
		if err != nil || len(providers) != 1 || providers[0].GetProviderId() != "vonage" ||
			!slices.Contains(providers[0].GetCapabilities(), integrationv1.Capability_CAPABILITY_SMS_SEND) {
			t.Fatalf("expected a Vonage SMS manifest, got %v, %v", providers, err)
		}
		logo := providers[0].GetLogoPng()
		if _, err := png.Decode(bytes.NewReader(logo)); err != nil || len(logo) > 16384 {
			t.Fatalf("expected a small Vonage PNG, got %d bytes: %v", len(logo), err)
		}
		response, err := executor.SendSMS(ctx, testRequest())
		if err != nil || response.GetResult().GetOutcome() != integrationv1.SendOutcome_SEND_OUTCOME_ACCEPTED || response.GetMessageId() != acceptedID {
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
		code    integrationv1.Diagnostic
	}{
		{"invalid message", 422, "private input", integrationv1.SendOutcome_SEND_OUTCOME_REFUSED, integrationv1.FailureKind_FAILURE_KIND_VALIDATION, integrationv1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE},
		{"wrong credentials", 401, "private upstream detail", integrationv1.SendOutcome_SEND_OUTCOME_REFUSED, integrationv1.FailureKind_FAILURE_KIND_AUTHENTICATION, integrationv1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED},
		{"missing permission", 403, "private upstream detail", integrationv1.SendOutcome_SEND_OUTCOME_REFUSED, integrationv1.FailureKind_FAILURE_KIND_PERMISSION, integrationv1.Diagnostic_DIAGNOSTIC_FORBIDDEN},
		{"throttled", 429, "private upstream detail", integrationv1.SendOutcome_SEND_OUTCOME_REFUSED, integrationv1.FailureKind_FAILURE_KIND_THROTTLED, integrationv1.Diagnostic_DIAGNOSTIC_THROTTLED},
		{"malformed acceptance", 202, "{", integrationv1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, integrationv1.FailureKind_FAILURE_KIND_AMBIGUOUS, integrationv1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE},
		{"missing message ID", 202, "{}", integrationv1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, integrationv1.FailureKind_FAILURE_KIND_AMBIGUOUS, integrationv1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE},
		{"invalid message ID", 202, `{"message_uuid":"private upstream detail"}`, integrationv1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, integrationv1.FailureKind_FAILURE_KIND_AMBIGUOUS, integrationv1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE},
		{"upstream failure", 503, "private upstream detail", integrationv1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, integrationv1.FailureKind_FAILURE_KIND_AMBIGUOUS, integrationv1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			withExecutors(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				if _, err := fmt.Fprint(w, tc.body); err != nil {
					t.Errorf("write response: %v", err)
				}
			}), func(t *testing.T, executor integrations.Executor) {
				response, err := executor.SendSMS(t.Context(), testRequest())
				if err != nil || response.GetResult().GetOutcome() != tc.outcome || response.GetResult().GetFailureKind() != tc.kind ||
					response.GetResult().GetDiagnostic() != tc.code || response.GetMessageId() != "" {
					t.Fatalf("expected %v/%v with diagnostic %s, got %v, %v", tc.outcome, tc.kind, tc.code, response, err)
				}
			})
		})
	}
}

func TestExecutorRefusesInvalidUTF8BeforeDispatch(t *testing.T) {
	var attempts atomic.Int32
	withExecutors(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}), func(t *testing.T, executor integrations.Executor) {
		for _, field := range []struct {
			name string
			set  func(*integrationv1.SendSMSRequest, string)
		}{
			{"provider_id", func(req *integrationv1.SendSMSRequest, value string) { req.Account.ProviderId = value }},
			{"credentials", func(req *integrationv1.SendSMSRequest, value string) {
				req.Account.GetCredentials().GetValues()["apiKey"] = value
			}},
			{"settings", func(req *integrationv1.SendSMSRequest, value string) { req.Settings["from"] = value }},
			{"to", func(req *integrationv1.SendSMSRequest, value string) { req.To = value }},
			{"body", func(req *integrationv1.SendSMSRequest, value string) { req.Body = value }},
		} {
			t.Run(field.name, func(t *testing.T) {
				req := testRequest()
				field.set(req, string([]byte{0xff}))
				response, err := executor.SendSMS(t.Context(), req)
				if err != nil || response.GetResult().GetOutcome() != integrationv1.SendOutcome_SEND_OUTCOME_REFUSED ||
					response.GetResult().GetFailureKind() != integrationv1.FailureKind_FAILURE_KIND_VALIDATION ||
					response.GetResult().GetDiagnostic() != integrationv1.Diagnostic_DIAGNOSTIC_INVALID_UTF8 {
					t.Fatalf("expected invalid_utf8 refusal, got %v, %v", response, err)
				}
			})
		}
	})
	if got := attempts.Load(); got != 0 {
		t.Fatalf("invalid requests reached the provider %d times", got)
	}
}

func TestExecutorDistinguishesMissingSettingsFromMissingInput(t *testing.T) {
	var attempts atomic.Int32
	withExecutors(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}), func(t *testing.T, executor integrations.Executor) {
		for _, tc := range []struct {
			name  string
			clear func(*integrationv1.SendSMSRequest)
			code  integrationv1.Diagnostic
		}{
			{"apiKey", func(req *integrationv1.SendSMSRequest) {
				delete(req.GetAccount().GetCredentials().GetValues(), "apiKey")
			}, integrationv1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS},
			{"apiSecret", func(req *integrationv1.SendSMSRequest) {
				delete(req.GetAccount().GetCredentials().GetValues(), "apiSecret")
			}, integrationv1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS},
			{"from", func(req *integrationv1.SendSMSRequest) { delete(req.GetSettings(), "from") }, integrationv1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS},
			{"to", func(req *integrationv1.SendSMSRequest) { req.To = "" }, integrationv1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST},
			{"body", func(req *integrationv1.SendSMSRequest) { req.Body = "" }, integrationv1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := testRequest()
				tc.clear(req)
				response, err := executor.SendSMS(t.Context(), req)
				if err != nil || response.GetResult().GetOutcome() != integrationv1.SendOutcome_SEND_OUTCOME_REFUSED ||
					response.GetResult().GetFailureKind() != integrationv1.FailureKind_FAILURE_KIND_VALIDATION ||
					response.GetResult().GetDiagnostic() != tc.code {
					t.Fatalf("expected %s refusal, got %v, %v", tc.code, response, err)
				}
			})
		}
	})
	if got := attempts.Load(); got != 0 {
		t.Fatalf("incomplete requests reached the provider %d times", got)
	}
}

func TestExecutorRedactsProviderErrors(t *testing.T) {
	const privateDetail = "private provider detail"
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"generic", errors.New(privateDetail), nil},
		{"canceled", fmt.Errorf("%s: %w", privateDetail, context.Canceled), context.Canceled},
		{"deadline", fmt.Errorf("%s: %w", privateDetail, context.DeadlineExceeded), context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := executor.NewRegistry()
			if err := registry.Register(failingSMSProvider{err: tc.err}.provider()); err != nil {
				t.Fatal(err)
			}
			for _, mode := range []struct {
				name     string
				executor integrations.Executor
			}{
				{"embedded", registry},
				{"grpc", integrationstest.Remote(t, registry)},
			} {
				t.Run(mode.name, func(t *testing.T) {
					req := testRequest()
					req.Account.ProviderId = "test-provider"
					response, err := mode.executor.SendSMS(t.Context(), req)
					if response != nil || err == nil || strings.Contains(err.Error(), privateDetail) ||
						errors.Is(err, tc.err) || (tc.want != nil && !errors.Is(err, tc.want)) {
						t.Fatalf("expected a redacted provider error, got %v, %v", response, err)
					}
				})
			}
		})
	}
}

type failingSMSProvider struct {
	err error
}

func (provider failingSMSProvider) provider() integrations.Provider {
	return integrations.Provider{Manifest: provider.manifest(), SMS: provider}
}

func (failingSMSProvider) manifest() *integrationv1.ProviderManifest {
	return &integrationv1.ProviderManifest{
		ProviderId: "test-provider", DisplayName: "Test Provider", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Capabilities: []integrationv1.Capability{integrationv1.Capability_CAPABILITY_SMS_SEND},
	}
}

func (provider failingSMSProvider) SendSMS(context.Context, *integrationv1.SendSMSRequest) (*integrationv1.SendSMSResponse, error) {
	return nil, provider.err
}

func TestExecutorDoesNotReplayWhenProviderResponseIsLost(t *testing.T) {
	var attempts atomic.Int32
	withExecutors(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusAccepted)
		if _, err := fmt.Fprint(w, `{"message_uuid":`); err != nil {
			t.Errorf("write response: %v", err)
		}
	}), func(t *testing.T, executor integrations.Executor) {
		before := attempts.Load()
		response, err := executor.SendSMS(t.Context(), testRequest())
		if err != nil || response.GetResult().GetOutcome() != integrationv1.SendOutcome_SEND_OUTCOME_UNCONFIRMED ||
			response.GetResult().GetDiagnostic() != integrationv1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE {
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

func TestRemoteRejectsPreviousExecutorProtocol(t *testing.T) {
	listener := bufconn.Listen(1 << 16)
	server := grpc.NewServer()
	oldService := integrationv1.ExecutorV6Service_ServiceDesc
	oldService.ServiceName = "integration.v1.ExecutorService"
	var sends atomic.Int32
	oldService.Methods = []grpc.MethodDesc{
		{MethodName: "ListProviders", Handler: func(_ any, _ context.Context, _ func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			return &integrationv1.ListProvidersResponse{Providers: []*integrationv1.ProviderManifest{{ProviderId: "example"}}}, nil
		}},
		{MethodName: "SendSMS", Handler: func(_ any, _ context.Context, _ func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			sends.Add(1)
			return &integrationv1.SendSMSResponse{Result: accepted(), MessageId: acceptedID}, nil
		}},
	}
	server.RegisterService(&oldService, &integrationv1.UnimplementedExecutorV6ServiceServer{})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///previous", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	remote := executor.NewRemote(conn)
	if manifests, err := remote.ListProviders(ctx); !errors.Is(err, executor.ErrIncompatibleProtocol) || len(manifests) != 0 {
		t.Errorf("incompatible executor returned a catalog: %v, %v", manifests, err)
	}
	if response, err := remote.SendSMS(ctx, testRequest()); err != nil || !unsupported(response) || sends.Load() != 0 {
		t.Errorf("incompatible executor attempted sends: %d, %v, %v", sends.Load(), response, err)
	}
}

func TestRemoteDoesNotReplayWhenRPCResponseIsLost(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var attempts atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusAccepted)
		if _, err := fmt.Fprintf(w, `{"message_uuid":%q}`, acceptedID); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	t.Cleanup(provider.Close)
	registry := executor.NewRegistry()
	if err := registry.Register(vonage.New(provider.Client(), provider.URL)); err != nil {
		t.Fatal(err)
	}

	registryServer := grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		response, err := handler(ctx, req)
		if info.FullMethod == integrationv1.ExecutorV6Service_SendSMS_FullMethodName && err == nil {
			if response.(*integrationv1.SendSMSResponse).GetResult().GetOutcome() != integrationv1.SendOutcome_SEND_OUTCOME_ACCEPTED {
				return nil, status.Error(codes.Internal, "fixture provider did not accept the message")
			}
			return nil, status.Error(codes.Unavailable, "fixture dropped the response")
		}
		return response, err
	})
	remote := integrationstest.Remote(t, registry, registryServer)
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
		Account: &integrationv1.Account{
			ProviderId: "vonage", SettingsVersion: 1,
			Access: integrations.ByCredentials(map[string]string{"apiKey": "example-key", "apiSecret": "example-secret"}),
		},
		Settings: map[string]string{"from": "Example"}, To: "+447700900000", Body: "Hello",
	}
}

func withExecutors(t *testing.T, handler http.Handler, check func(*testing.T, integrations.Executor)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			provider := httptest.NewServer(handler)
			t.Cleanup(provider.Close)

			registry := executor.NewRegistry()
			if err := registry.Register(vonage.New(provider.Client(), provider.URL)); err != nil {
				t.Fatal(err)
			}
			if mode == "embedded" {
				check(t, registry)
				return
			}

			check(t, integrationstest.Remote(t, registry))
		})
	}
}

func TestBundledProviderLogos(t *testing.T) {
	for _, manifest := range []*integrationv1.ProviderManifest{
		meta.New(nil, "").Manifest, plivo.New(nil, "").Manifest, rudderstack.New().Manifest, segment.New().Manifest,
		ses.New(nil).Manifest, shopify.New(nil).Manifest,
		smtp.NewMailgun(smtp.Connection{}, false).Manifest,
		smtp.NewPostmark(smtp.Connection{}, false).Manifest,
		smtp.NewResend(smtp.Connection{}, false).Manifest,
		smtp.NewBrevo(smtp.Connection{}, false).Manifest,
		smtp.NewSendGrid(smtp.Connection{}, false).Manifest,
		telegram.New(nil, "").Manifest, twilio.New(nil, "").Manifest, vonage.New(nil, "").Manifest,
	} {
		t.Run(manifest.GetProviderId(), func(t *testing.T) {
			data := manifest.GetLogoPng()
			img, err := png.Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			if len(data) > 16<<10 || img.Bounds().Dx() > 256 || img.Bounds().Dy() > 256 {
				t.Fatalf("oversized logo: %d bytes, %v", len(data), img.Bounds())
			}
		})
	}
}
