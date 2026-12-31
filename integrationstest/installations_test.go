package integrationstest_test

import (
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"google.golang.org/protobuf/proto"
)

func TestInstallationEventFeedContract(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(integrationstest.EventFeed()); err != nil {
		t.Fatal(err)
	}
	t.Run("embedded", func(t *testing.T) { checkEventFeed(t, registry) })
	t.Run("remote", func(t *testing.T) { checkEventFeed(t, integrationstest.Remote(t, registry)) })
}

func checkEventFeed(t *testing.T, executor integrations.Executor) {
	t.Helper()
	providers, err := executor.ListProviders(t.Context())
	if err != nil || len(providers) != 1 || providers[0].GetProviderId() != "fixture-event-feed" {
		t.Fatalf("expected the Event feed manifest: %v, %v", providers, err)
	}
	got, err := executor.NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
		ProviderId: "fixture-event-feed", SettingsVersion: 1,
		Body: []byte(`{"type":"track","messageId":"event-1","userId":"visitor-1","event":"Pricing Viewed","timestamp":"2026-01-01T01:02:03Z"}`),
	})
	if err != nil || len(got.GetResults()) != 1 {
		t.Fatalf("expected one normalized Event: %v, %v", got, err)
	}
	event := got.GetResults()[0]
	if event.GetTrack().GetAction() != "Pricing Viewed" || event.GetMessageId() != "event-1" || event.GetUserId() != "visitor-1" {
		t.Fatalf("unexpected normalized Event: %v", event)
	}
}

func TestInstallationEmailContract(t *testing.T) {
	adapter := integrationstest.NewEmail("fixture-contract-mail",
		`{"type":"object","required":["mailbox"],"x-identity":["mailbox"],"properties":{"mailbox":{"type":"string"}}}`, true)
	registry := executor.NewRegistry()
	if err := registry.Register(adapter.Provider()); err != nil {
		t.Fatal(err)
	}
	t.Run("embedded", func(t *testing.T) { checkEmail(t, registry, adapter.Sends()) })
	t.Run("remote", func(t *testing.T) { checkEmail(t, integrationstest.Remote(t, registry), adapter.Sends()) })
}

func checkEmail(t *testing.T, executor integrations.Executor, sends <-chan *v1.SendEmailRequest) {
	t.Helper()
	ctx := t.Context()
	const id = "fixture-contract-mail"
	manifests, err := executor.ListProviders(ctx)
	if err != nil || len(manifests) != 1 || manifests[0].GetProviderId() != id {
		t.Fatalf("expected the email manifest: %v, %v", manifests, err)
	}
	check, err := executor.CheckConnection(ctx, &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: id, SettingsVersion: 1, Access: integrations.ByCredentials(nil)},
	})
	if err != nil || check.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
		t.Fatalf("expected an available Connection: %v, %v", check, err)
	}

	for _, scenario := range []struct {
		destination string
		outcome     v1.SendOutcome
		receipt     string
	}{
		{"subscriber@example.com", v1.SendOutcome_SEND_OUTCOME_ACCEPTED, "receipt-123"},
		{"unanswered@example.com", v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, ""},
		{"revoked@example.com", v1.SendOutcome_SEND_OUTCOME_REFUSED, ""},
	} {
		request := &v1.SendEmailRequest{
			Account: &v1.Account{ProviderId: id, SettingsVersion: 1, Access: integrations.ByCredentials(nil)}, EnvelopeFrom: "sender@example.com",
			EnvelopeTo: []string{scenario.destination}, Mime: []byte("Subject: Welcome\r\n\r\nWelcome."),
		}
		sent, sendErr := executor.SendEmail(ctx, request)
		if sendErr != nil || sent.GetResult().GetOutcome() != scenario.outcome || sent.GetMessageId() != scenario.receipt {
			t.Fatalf("unexpected send result for %q: %v, %v", scenario.destination, sent, sendErr)
		}
		select {
		case attempt := <-sends:
			if !proto.Equal(request, attempt) {
				t.Fatalf("unexpected delivery attempt for %q: %v", scenario.destination, attempt)
			}
		default:
			t.Fatalf("no delivery attempt for %q", scenario.destination)
		}
	}

	report := &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: id, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"secret": "fixture"})},
	}
	rejected, err := executor.VerifyCallback(ctx, report)
	if err != nil || rejected.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC {
		t.Fatalf("expected rejection of an unsigned report: %v, %v", rejected, err)
	}
	report.Headers = []*v1.CallbackHeader{{Name: "X-Fixture-Signature", Values: [][]byte{[]byte("fixture")}}}
	verified, err := executor.VerifyCallback(ctx, report)
	notices := verified.GetNotices().GetNotices()
	if err != nil || verified.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(notices) != 1 ||
		notices[0].GetMessageId() != "receipt-123" || !notices[0].GetEmail().GetHardBounce() {
		t.Fatalf("expected a verified hard bounce for receipt-123: %v, %v", verified, err)
	}
}
