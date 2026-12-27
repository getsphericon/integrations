package integrations_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

// adExecutors are the registry of provider and a client of it.
func adExecutors(t *testing.T, provider integrations.Provider) map[string]integrations.AdAudienceExecutor {
	t.Helper()
	registry := integrations.NewRegistry()
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	return map[string]integrations.AdAudienceExecutor{
		"embedded": registry, "remote": integrationstest.Remote(t, registry).(integrations.AdAudienceExecutor),
	}
}

func adTarget(name, id string) *v1.AdAudienceTarget {
	return &v1.AdAudienceTarget{
		ProviderId: integrationstest.AdPlatformID, SettingsVersion: 1, AccountId: integrationstest.AdPlatformAccount, Name: name, ExternalId: id,
		Oauth: &v1.OAuthConnection{Account: integrationstest.AdPlatformAccount, AccessToken: "fixture-ad-access"},
	}
}

// people is a list of count people that ends with end, when there is one.
func people(count int, end error) integrations.AdAudienceList {
	return func(yield func(*v1.AdAudienceMember, error) bool) {
		for i := range count {
			if !yield(&v1.AdAudienceMember{Email: fmt.Sprintf("person-%d@example.com", i)}, nil) {
				return
			}
		}
		if end != nil {
			yield(nil, end)
		}
	}
}

func TestAnAudienceHoldsTheListAndNobodyElse(t *testing.T) {
	platform := &integrationstest.AdPlatform{}
	for mode, executor := range adExecutors(t, platform) {
		// More than two messages of the stream.
		made, err := executor.ReplaceAdAudience(t.Context(), adTarget(mode, ""), people(2500, nil))
		if err != nil || made.GetMembersSent() != 2500 || made.GetExternalId() == "" {
			t.Fatalf("%s: made %v, %v", mode, made, err)
		}
		id := made.GetExternalId()
		if held := platform.Audiences()[id].Members; len(held) != 2500 || held[2499].GetEmail() != "person-2499@example.com" {
			t.Fatalf("%s: holds %d people", mode, len(held))
		}
		// A making whose answer was lost is taken up by its name.
		if again, err := executor.ReplaceAdAudience(t.Context(), adTarget(mode, ""), people(3, nil)); err != nil || again.GetExternalId() != id {
			t.Fatalf("%s: made again %v, %v", mode, again, err)
		}
		if held := platform.Audiences()[id].Members; len(held) != 3 {
			t.Errorf("%s: holds %d people after a replacement by 3", mode, len(held))
		}
		if _, err := executor.DeleteAdAudience(t.Context(), adRequest(id)); err != nil || len(platform.Audiences()) != 0 {
			t.Errorf("%s: the audience stands after its deletion, %v", mode, err)
		}
		read, err := executor.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{
			Name: "Buyers fixture", ProviderId: integrationstest.AdPlatformID, SettingsVersion: 1, AccountId: integrationstest.AdPlatformAccount, ExternalId: id, Oauth: adTarget("", "").GetOauth(),
		})
		if err != nil || read.GetState() != v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING {
			t.Errorf("%s: a deleted audience reads %v, %v", mode, read, err)
		}
	}
}

func adRequest(id string) *v1.DeleteAdAudienceRequest {
	return &v1.DeleteAdAudienceRequest{
		Name: "Buyers fixture", ProviderId: integrationstest.AdPlatformID, SettingsVersion: 1, AccountId: integrationstest.AdPlatformAccount, ExternalId: id, Oauth: adTarget("", "").GetOauth(),
	}
}

func TestAListThatBreaksOffChangesNothing(t *testing.T) {
	platform := &integrationstest.AdPlatform{}
	broken := errors.New("the list could not be read")
	for mode, executor := range adExecutors(t, platform) {
		made, err := executor.ReplaceAdAudience(t.Context(), adTarget(mode, ""), people(3, nil))
		if err != nil {
			t.Fatal(err)
		}
		for _, read := range []int{0, 2, 1500} {
			if _, err := executor.ReplaceAdAudience(t.Context(), adTarget(mode, made.GetExternalId()), people(read, broken)); !errors.Is(err, broken) {
				t.Errorf("%s: a list broken after %d people answers %v", mode, read, err)
			}
		}
		if held := platform.Audiences()[made.GetExternalId()].Members; len(held) != 3 {
			t.Errorf("%s: holds %d people after broken lists", mode, len(held))
		}
	}
}

func TestABadRecordDoesNotKeepTheRestFromThePlatform(t *testing.T) {
	platform := &integrationstest.AdPlatform{}
	for mode, executor := range adExecutors(t, platform) {
		// One value serves for every person, as a caller that saves memory may do.
		reused := &v1.AdAudienceMember{}
		made, err := executor.ReplaceAdAudience(t.Context(), adTarget(mode, ""), func(yield func(*v1.AdAudienceMember, error) bool) {
			for _, email := range []string{"ann@example.com", "\xff@example.com", strings.Repeat("a", 5000), "bob@example.com"} {
				if reused.Email = email; !yield(reused, nil) {
					return
				}
			}
		})
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		var emails []string
		for _, member := range platform.Audiences()[made.GetExternalId()].Members {
			emails = append(emails, member.GetEmail())
		}
		if got := strings.Join(emails, " "); got != "ann@example.com   bob@example.com" {
			t.Errorf("%s: sent %q", mode, got)
		}
	}
}

// hastyPlatform answers before it has read the list.
type hastyPlatform struct {
	integrationstest.AdPlatform
	answer *v1.ReplaceAdAudienceResponse
}

func (p *hastyPlatform) ReplaceAdAudience(context.Context, *v1.AdAudienceTarget, integrations.AdAudienceList) (*v1.ReplaceAdAudienceResponse, error) {
	return p.answer, nil
}

func TestAnAnswerThatDoesNotCoverTheListIsRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		answer  *v1.ReplaceAdAudienceResponse
		count   int
		refused bool
	}{
		"a refusal before the end": {&v1.ReplaceAdAudienceResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}}, 5000, false},
		"a success before the end": {&v1.ReplaceAdAudienceResponse{ExternalId: "1", State: v1.AdAudienceState_AD_AUDIENCE_STATE_READY}, 5000, true},
		"no answer":                {nil, 0, true},
		"no state":                 {&v1.ReplaceAdAudienceResponse{ExternalId: "1"}, 0, true},
		"no audience":              {&v1.ReplaceAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_PROCESSING}, 0, true},
		"a progress past 64 KiB": {&v1.ReplaceAdAudienceResponse{
			ExternalId: "1", State: v1.AdAudienceState_AD_AUDIENCE_STATE_PROCESSING, Progress: strings.Repeat("a", 64<<10+1),
		}, 0, true},
	} {
		for mode, executor := range adExecutors(t, &hastyPlatform{answer: tc.answer}) {
			response, err := executor.ReplaceAdAudience(t.Context(), adTarget("Buyers", ""), people(tc.count, nil))
			if (err != nil) != tc.refused || (!tc.refused && response.GetIssue().GetKind() != tc.answer.GetIssue().GetKind()) {
				t.Errorf("%s, %s: %v, %v", name, mode, response, err)
			}
		}
	}
}

func TestAnAudienceNeedsAnAccountAndAName(t *testing.T) {
	for mode, executor := range adExecutors(t, &integrationstest.AdPlatform{}) {
		for name, spoil := range map[string]func(*v1.AdAudienceTarget){
			"no account":       func(target *v1.AdAudienceTarget) { target.AccountId = "" },
			"no name":          func(target *v1.AdAudienceTarget) { target.Name = "" },
			"a long name":      func(target *v1.AdAudienceTarget) { target.Name = strings.Repeat("ы", 201) },
			"another provider": func(target *v1.AdAudienceTarget) { target.ProviderId = "other" },
			"another version":  func(target *v1.AdAudienceTarget) { target.SettingsVersion = 2 },
		} {
			target := adTarget("Buyers", "")
			spoil(target)
			response, err := executor.ReplaceAdAudience(t.Context(), target, people(3, nil))
			if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
				t.Errorf("%s, %s: %v, %v", mode, name, response, err)
			}
		}
		if response, err := executor.DeleteAdAudience(t.Context(), adRequest("")); err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
			t.Errorf("%s: deleting no audience answers %v, %v", mode, response, err)
		}
	}
}

// declared is a provider with a manifest of the test's own and no operation on audiences.
type declared struct {
	integrations.Provider
	manifest *v1.ProviderManifest
}

func (d declared) Manifest() *v1.ProviderManifest { return d.manifest }

func TestAudiencesAreDeclaredWithTheirOperations(t *testing.T) {
	platform := &integrationstest.AdPlatform{}
	if err := integrations.NewRegistry().Register(declared{platform, platform.Manifest()}); err == nil {
		t.Error("registered audiences without their operations")
	}
}

// wordyPlatform answers a reading with a progress of the given length.
type wordyPlatform struct {
	integrationstest.AdPlatform
	length int
}

func (p *wordyPlatform) ReadAdAudience(context.Context, *v1.ReadAdAudienceRequest) (*v1.ReadAdAudienceResponse, error) {
	return &v1.ReadAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_PROCESSING, Progress: strings.Repeat("a", p.length)}, nil
}

func TestTheProgressHasABoundBesideThatOfTheRequest(t *testing.T) {
	platform := &wordyPlatform{}
	for mode, executor := range adExecutors(t, platform) {
		for name, tc := range map[string]struct {
			sent, rest, answered int
			refused, unsupported bool
		}{
			"the longest progress both ways": {sent: 64 << 10, rest: 31 << 10, answered: 64 << 10},
			"a longer one in an answer":      {answered: 64<<10 + 1, refused: true},
			"a longer one in a request":      {sent: 64<<10 + 1, unsupported: true},
			"the rest past its own bound":    {rest: 32 << 10, unsupported: true},
		} {
			platform.length = tc.answered
			oauth := adTarget("", "").GetOauth()
			response, err := executor.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{
				ProviderId: integrationstest.AdPlatformID, SettingsVersion: 1, AccountId: integrationstest.AdPlatformAccount, Name: "Buyers fixture",
				ExternalId: "1", Oauth: oauth, Progress: strings.Repeat("a", tc.sent), Credentials: map[string]string{"key": strings.Repeat("a", tc.rest)},
			})
			if tc.refused != (err != nil) || tc.unsupported != (response.GetIssue().GetKind() == v1.IssueKind_ISSUE_KIND_UNSUPPORTED) {
				t.Errorf("%s, %s: answers %v, %v", mode, name, response.GetIssue().GetKind(), err)
			}
		}
	}
}
