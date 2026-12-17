package integrations_test

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/rudderstack"
	"github.com/getsphericon/integrations/segment"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestSegmentExecutorNormalizesTrack(t *testing.T) {
	registry := integrations.NewRegistry()
	if err := registry.Register(segment.New()); err != nil {
		t.Fatal(err)
	}
	for name, executor := range map[string]integrations.Executor{"embedded": registry, "grpc": newRemoteFixture(t, registry)} {
		t.Run(name, func(t *testing.T) {
			body, err := os.ReadFile("testdata/segment/track_server.json")
			if err != nil {
				t.Fatal(err)
			}
			response, err := executor.(integrations.EventSourceNormalizer).NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
				ProviderId: "segment", SettingsVersion: 1, Body: body,
			})
			if err != nil {
				t.Fatal(err)
			}
			results := response.GetResults()
			if len(results) != 1 {
				t.Fatalf("expected one normalized result, got %d", len(results))
			}
			item := results[0]
			if item.GetTrack().GetAction() != "Subscription Renewed" ||
				item.GetMessageId() != "node-5a3e9c21-8d17-4c6b-b0a4-91e3f7d2c5aa" ||
				item.GetUserId() != "user-1" ||
				string(item.GetTrack().GetPropertiesJson()) != `{"plan":"pro","seats":3}` {
				t.Fatal("track differs from the expected normalized fixture")
			}
		})
	}
}

func TestSegmentExecutorPreservesRecordedOperations(t *testing.T) {
	at := func(value string) *timestamppb.Timestamp {
		parsed, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			t.Fatal(err)
		}
		return timestamppb.New(parsed)
	}
	tests := []struct {
		file string
		want *v1.EventSourceResult
	}{
		{"page", &v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, UserId: "user-1",
			MessageId: "ajs-next-page-6f1c2d90", AnonymousId: "9f2b7c0e-3b1a-4c55-8f7e-0a6d1c2e4b11",
			OccurredAt: at("2026-12-11T11:10:00.123Z"),
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{
				Action: "page.view", PropertiesJson: []byte(`{"path":"/pricing","referrer":"https://www.google.com/","title":"Pricing","url":"https://stark.example.com/pricing?plan=pro"}`),
			}},
		}},
		{"screen", &v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, UserId: "user-1", MessageId: "ios-screen-0b8d4e17",
			OccurredAt: at("2026-12-11T11:15:00Z"),
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{
				Action: "screen.view", PropertiesJson: []byte(`{"name":"Course Library"}`),
			}},
		}},
		{"identify_traits_whole", &v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, UserId: "user-whole-segment",
			MessageId: "segment-identify-traits-whole", Email: "stale@example.com", Phone: "+14155550199",
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{
				TraitsJson: []byte(`{"firstName":"Top"}`),
			}},
		}},
		{"group", &v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_GROUP, UserId: "user-1", OccurredAt: at("2026-12-11T11:20:00Z"),
			Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: "a group call is not recorded"}},
		}},
		{"alias", &v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_ALIAS, UserId: "user-1", OccurredAt: at("2026-12-11T11:25:00Z"),
			Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: "an alias call is not recorded"}},
		}},
		{"precision", &v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, AnonymousId: "9007199254740993", MessageId: "9007199254740997",
			OccurredAt: at("2026-12-11T11:30:00.123456789Z"),
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{
				Action: "Imported", PropertiesJson: []byte(`{"nested":{"total":123456789.123456789},"sequence":9007199254740995}`),
			}},
		}},
		{"fallback", &v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, UserId: "user-1", MessageId: "fallback", Email: "example@example.com",
			OccurredAt: at("2026-12-11T11:30:00Z"),
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{
				TraitsJson: []byte(`{"email":"example@example.com","sequence":9007199254740993}`),
			}},
		}},
		{"missing_id", &v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, UserId: "user-1",
			Operation: &v1.EventSourceResult_Refusal{Refusal: &v1.EventSourceRefusal{
				Reason: "messageId is required: supply a stable ID and reuse it on retries",
			}},
		}},
	}

	registry := integrations.NewRegistry()
	if err := registry.Register(segment.New()); err != nil {
		t.Fatal(err)
	}
	for name, executor := range map[string]integrations.Executor{"embedded": registry, "grpc": newRemoteFixture(t, registry)} {
		t.Run(name, func(t *testing.T) {
			manifests, err := executor.ListProviders(t.Context())
			if err != nil || len(manifests) != 1 {
				t.Fatalf("expected one provider manifest, got %d, %v", len(manifests), err)
			}
			manifest := manifests[0]
			if manifest.GetProviderId() != "segment" || manifest.GetDisplayName() != "Segment" ||
				manifest.GetSettingsVersion() != 1 || manifest.GetIconUrl() == "" || manifest.GetSetupInstructions() == "" ||
				len(manifest.GetCapabilities()) != 1 || manifest.GetCapabilities()[0] != v1.Capability_CAPABILITY_EVENT_SOURCE {
				t.Fatal("expected Segment's Event source manifest")
			}
			normalizer := executor.(integrations.EventSourceNormalizer)
			for _, test := range tests {
				t.Run(test.file, func(t *testing.T) {
					body, err := os.ReadFile("testdata/segment/" + test.file + ".json")
					if err != nil {
						t.Fatal(err)
					}
					res, err := normalizer.NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
						ProviderId: "segment", SettingsVersion: 1, Body: body,
					})
					want := &v1.NormalizeEventSourceResponse{Results: []*v1.EventSourceResult{test.want}}
					if err != nil || !proto.Equal(want, res) {
						t.Fatalf("normalized fixture differs from expectation: %v", err)
					}
				})
			}
			res, err := normalizer.NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
				ProviderId: "segment", SettingsVersion: 2,
			})
			if err != nil || res.GetIssue() != v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED {
				t.Fatalf("expected an unsupported settings revision: %v", err)
			}
		})
	}
}

func TestBatchExecutorContract(t *testing.T) {
	registry := integrations.NewRegistry()
	if err := registry.Register(segment.New()); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(rudderstack.New()); err != nil {
		t.Fatal(err)
	}
	identify := &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: "identify", UserId: "u",
		Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{}},
	}
	bad := &v1.EventSourceResult{
		Operation: &v1.EventSourceResult_Refusal{Refusal: &v1.EventSourceRefusal{Reason: "the message is not a JSON object"}},
	}
	track := &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: "track", UserId: "u",
		Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: "Finished", PropertiesJson: []byte(`{"id":9007199254740993}`)}},
	}
	for name, executor := range map[string]integrations.Executor{"embedded": registry, "grpc": newRemoteFixture(t, registry)} {
		for _, provider := range []string{segment.ID, rudderstack.ID} {
			t.Run(name+"/"+provider, func(t *testing.T) {
				normalize := func(body string) *v1.NormalizeEventSourceResponse {
					t.Helper()
					res, err := executor.(integrations.EventSourceNormalizer).NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
						ProviderId: provider, SettingsVersion: 1, Body: []byte(body),
					})
					if err != nil {
						t.Fatal(err)
					}
					return res
				}
				got := normalize(`{"batch":[{"type":"identify","messageId":"identify","userId":"u"},null,{"type":"track","messageId":"track","userId":"u","event":"Finished","properties":{"id":9007199254740993}}]}`)
				want := &v1.NormalizeEventSourceResponse{Results: []*v1.EventSourceResult{identify, bad, track}}
				if !proto.Equal(want, got) {
					t.Fatalf("normalized batch differs from expectation: %v", got)
				}
				entry := `{"type":"identify","messageId":"identify","userId":"u"}`
				atLimit := normalize(`{"batch":[` + strings.Repeat(entry+",", 99) + entry + `]}`)
				wantAtLimit := &v1.NormalizeEventSourceResponse{}
				for range 100 {
					wantAtLimit.Results = append(wantAtLimit.Results, identify)
				}
				if !proto.Equal(wantAtLimit, atLimit) {
					t.Fatal("100 items should all normalize")
				}
				overLimit := normalize(`{"batch":[` + strings.Repeat(entry+",", 100) + entry + `]}`)
				wantRefused := &v1.NormalizeEventSourceResponse{Results: []*v1.EventSourceResult{{
					Operation: &v1.EventSourceResult_Refusal{Refusal: &v1.EventSourceRefusal{
						Reason: "batch exceeds the limit of 100 messages", InvalidBody: true,
					}},
				}}}
				if !proto.Equal(wantRefused, overLimit) {
					t.Fatalf("oversized batch should yield one envelope refusal: %v", overLimit)
				}

			})
		}
	}
}

func TestSegmentExecutorDistinguishesMalformedInputFromTransportFailure(t *testing.T) {
	registry := integrations.NewRegistry()
	if err := registry.Register(segment.New()); err != nil {
		t.Fatal(err)
	}
	request := &v1.NormalizeEventSourceRequest{ProviderId: segment.ID, SettingsVersion: 1, Body: []byte(`{"private-field":`)}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "grpc": newRemoteFixture(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			res, err := executor.(integrations.EventSourceNormalizer).NormalizeEventSource(t.Context(), request)
			if err != nil || len(res.GetResults()) != 1 {
				t.Fatalf("expected one permanent refusal, got %d results and error %v", len(res.GetResults()), err)
			}
			refusal := res.GetResults()[0].GetRefusal()
			if !refusal.GetInvalidBody() || refusal.GetReason() != "the body is not valid JSON" {
				t.Fatal("expected a safe reason for invalid JSON")
			}
		})
	}
	conn, err := grpc.NewClient("passthrough:///offline",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return nil, errors.New("private proxy address")
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	res, err := integrations.NewRemote(conn).(integrations.EventSourceNormalizer).NormalizeEventSource(t.Context(), request)
	if res != nil || status.Code(err) != codes.Unavailable || status.Convert(err).Message() != "executor RPC failed" {
		t.Fatal("expected a separate, sanitized transport failure")
	}
}

// Every delivery yields a bounded sequence of operations or refusals.
func FuzzSegmentExecutorNormalization(f *testing.F) {
	files, err := filepath.Glob("testdata/segment/*.json")
	if err != nil || len(files) == 0 {
		f.Fatalf("could not find recorded Segment fixtures: %v", err)
	}
	for _, file := range files {
		body, err := os.ReadFile(file)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(body)
	}
	f.Add([]byte(""))
	f.Add([]byte("null"))
	f.Add([]byte(`{"type":"track","userId":"u","timestamp":"not a time"}`))

	registry := integrations.NewRegistry()
	if err := registry.Register(segment.New()); err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		res, err := registry.NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
			ProviderId: "segment", SettingsVersion: 1, Body: body,
		})
		results := res.GetResults()
		if err != nil || len(results) == 0 || len(results) > integrations.MaxEventSourceOperations {
			t.Fatalf("expected bounded normalized operations or refusals, got %d results and error %v", len(results), err)
		}
		for _, item := range results {
			if item.GetOperation() == nil {
				t.Fatal("missing normalized operation")
			}
			if item.GetRefusal() == nil && item.GetUserId() == "" && item.GetAnonymousId() == "" {
				t.Fatal("normalized operation has no identity")
			}
		}
	})
}
