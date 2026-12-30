package executor_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

// adExecutors are the registry of provider and a client of it.
func adExecutors(t *testing.T, provider integrations.Provider) map[string]integrations.AdAudienceExecutor {
	t.Helper()
	registry := executor.NewRegistry()
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	return map[string]integrations.AdAudienceExecutor{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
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
	for mode, executor := range adExecutors(t, platform.Provider()) {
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
	for mode, executor := range adExecutors(t, platform.Provider()) {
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
	for mode, executor := range adExecutors(t, platform.Provider()) {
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

func (p *hastyPlatform) provider() integrations.Provider {
	provider := p.Provider()
	provider.AdAudiences = p
	return provider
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
		for mode, executor := range adExecutors(t, (&hastyPlatform{answer: tc.answer}).provider()) {
			response, err := executor.ReplaceAdAudience(t.Context(), adTarget("Buyers", ""), people(tc.count, nil))
			if (err != nil) != tc.refused || (!tc.refused && response.GetIssue().GetKind() != tc.answer.GetIssue().GetKind()) {
				t.Errorf("%s, %s: %v, %v", name, mode, response, err)
			}
		}
	}
}

func TestAnAudienceNeedsAnAccountAndAName(t *testing.T) {
	for mode, executor := range adExecutors(t, (&integrationstest.AdPlatform{}).Provider()) {
		for name, tc := range map[string]struct {
			spoil   func(*v1.AdAudienceTarget)
			invalid bool
		}{
			"no account":       {func(target *v1.AdAudienceTarget) { target.AccountId = "" }, true},
			"no name":          {func(target *v1.AdAudienceTarget) { target.Name = "" }, true},
			"a long name":      {func(target *v1.AdAudienceTarget) { target.Name = strings.Repeat("ы", 201) }, true},
			"another provider": {func(target *v1.AdAudienceTarget) { target.ProviderId = "other" }, false},
			"another version":  {func(target *v1.AdAudienceTarget) { target.SettingsVersion = 2 }, false},
		} {
			target := adTarget("Buyers", "")
			tc.spoil(target)
			response, err := executor.ReplaceAdAudience(t.Context(), target, people(3, nil))
			if errors.Is(err, integrations.ErrInvalidRequest) != tc.invalid || unsupported(response) == tc.invalid {
				t.Errorf("%s, %s: %v, %v", mode, name, response, err)
			}
		}
		if response, err := executor.DeleteAdAudience(t.Context(), adRequest("")); !errors.Is(err, integrations.ErrInvalidRequest) {
			t.Errorf("%s: deleting no audience answers %v, %v", mode, response, err)
		}
	}
}

func TestAudiencesAreDeclaredWithTheirOperations(t *testing.T) {
	provider := (&integrationstest.AdPlatform{}).Provider()
	provider.AdAudiences = nil
	if err := executor.NewRegistry().Register(provider); err == nil {
		t.Error("registered audiences without their operations")
	}
}

// wordyPlatform answers a reading with a progress of the given length.
type wordyPlatform struct {
	integrationstest.AdPlatform
	length int
}

func (p *wordyPlatform) provider() integrations.Provider {
	provider := p.Provider()
	provider.AdAudiences = p
	return provider
}

func (p *wordyPlatform) ReadAdAudience(context.Context, *v1.ReadAdAudienceRequest) (*v1.ReadAdAudienceResponse, error) {
	return &v1.ReadAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_PROCESSING, Progress: strings.Repeat("a", p.length)}, nil
}

func TestTheProgressIsBoundedInARequestAndAnAnswer(t *testing.T) {
	platform := &wordyPlatform{}
	for mode, executor := range adExecutors(t, platform.provider()) {
		for name, tc := range map[string]struct {
			sent, answered int
			refused        bool
		}{
			"the longest progress both ways": {sent: 64 << 10, answered: 64 << 10},
			"a longer one in an answer":      {answered: 64<<10 + 1, refused: true},
			"a longer one in a request":      {sent: 64<<10 + 1, refused: true},
		} {
			platform.length = tc.answered
			oauth := adTarget("", "").GetOauth()
			response, err := executor.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{
				ProviderId: integrationstest.AdPlatformID, SettingsVersion: 1, AccountId: integrationstest.AdPlatformAccount, Name: "Buyers fixture",
				ExternalId: "1", Oauth: oauth, Progress: strings.Repeat("a", tc.sent),
			})
			if tc.refused != (err != nil) {
				t.Errorf("%s, %s: answers %v, %v", mode, name, response.GetIssue().GetKind(), err)
			}
		}
	}
}
