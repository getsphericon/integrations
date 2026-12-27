package integrationstest

import (
	"context"
	"net/url"
	"slices"
	"strconv"
	"sync"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// AdPlatformID names the AdPlatform provider.
const AdPlatformID = "fixture-ad-platform"

const (
	// AdPlatformAccount is the account every code of AdPlatform authorizes.
	AdPlatformAccount = "example-advertiser"
	// AdPlatformMinimum is the fewest people an audience of AdPlatform is used in ads with.
	AdPlatformMinimum = 2

	adPlatformToken = "fixture-ad-access"
)

// AdAudience is an audience of AdPlatform, with its people as they were sent.
type AdAudience struct {
	Name    string
	Members []*v1.AdAudienceMember
	State   v1.AdAudienceState
}

// AdPlatform is an advertising platform that signs no OAuth callback. An audience is ready at once, or
// too small.
type AdPlatform struct {
	mu        sync.Mutex
	issue     *v1.Issue
	made      int
	audiences map[string]*AdAudience
}

// Refuse makes every operation on an audience answer issue until it is UNSPECIFIED again.
func (p *AdPlatform) Refuse(issue *v1.Issue) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.issue = issue
}

// Audiences are the audiences that stand, by their external ID.
func (p *AdPlatform) Audiences() map[string]AdAudience {
	p.mu.Lock()
	defer p.mu.Unlock()
	standing := make(map[string]AdAudience, len(p.audiences))
	for id, audience := range p.audiences {
		standing[id] = AdAudience{Name: audience.Name, Members: slices.Clone(audience.Members), State: audience.State}
	}
	return standing
}

// SetState changes what the platform says of an audience.
func (p *AdPlatform) SetState(id string, state v1.AdAudienceState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if audience := p.audiences[id]; audience != nil {
		audience.State = state
	}
}

// Drop deletes an audience as its owner does at the platform.
func (p *AdPlatform) Drop(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.audiences, id)
}

func (p *AdPlatform) Provider() integrations.Provider {
	return integrations.Provider{Manifest: p.Manifest(), OAuth: p, AdAudiences: p, Connection: p}
}

func (*AdPlatform) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId: AdPlatformID, DisplayName: "Example Ad Platform", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Categories:        []*v1.Category{integrations.CategoryAdvertising()},
		AccountSchemaJson: `{"type":"object","additionalProperties":false,"x-identity":["login"],"required":["login"],"properties":{"login":{"type":"string","title":"Login","minLength":1}}}`,
		Oauth:             &v1.OAuthSetup{SupportsPkce: true, UnsignedCallback: true},
		AdAudiences:       &v1.AdAudienceDefinition{MinimumMembers: AdPlatformMinimum},
	}
}

func (*AdPlatform) OAuth(_ context.Context, req *v1.OAuthRequest) (*v1.OAuthResponse, error) {
	switch req.GetOperation().(type) {
	case *v1.OAuthRequest_Begin:
		query := url.Values{"state": {req.GetBegin().GetState()}}
		return &v1.OAuthResponse{AuthorizationUrl: "https://ads.example.com/authorize?" + query.Encode()}, nil
	case *v1.OAuthRequest_Exchange:
		query, err := url.ParseQuery(req.GetExchange().GetCallbackQuery())
		if err != nil || query.Get("code") == "" || query.Get("state") != req.GetExchange().GetState() || req.GetAccount() != AdPlatformAccount {
			return &v1.OAuthResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
		}
	case *v1.OAuthRequest_Refresh:
	default:
		return &v1.OAuthResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	return &v1.OAuthResponse{Tokens: &v1.OAuthTokens{
		AccessToken: adPlatformToken, RefreshToken: "fixture-ad-refresh", ExpiresInSeconds: 86400, RefreshExpiresInSeconds: 30 * 86400,
	}}, nil
}

func (*AdPlatform) CheckConnection(_ context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	if req.GetOauth().GetAccessToken() != adPlatformToken || req.GetOauth().GetAccount() != AdPlatformAccount {
		return &v1.CheckConnectionResponse{
			Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		}, nil
	}
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: AdPlatformAccount}, nil
}

// refusal is why an operation with oauth is not carried out. p.mu is held.
func (p *AdPlatform) refusal(oauth *v1.OAuthConnection) *v1.Issue {
	if oauth.GetAccessToken() != adPlatformToken {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	}
	return p.issue
}

func (p *AdPlatform) ReplaceAdAudience(_ context.Context, target *v1.AdAudienceTarget, members integrations.AdAudienceList) (*v1.ReplaceAdAudienceResponse, error) {
	var people []*v1.AdAudienceMember
	for member, err := range members {
		if err != nil {
			return nil, err
		}
		people = append(people, member)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if issue := p.refusal(target.GetOauth()); issue != nil {
		return &v1.ReplaceAdAudienceResponse{ExternalId: target.GetExternalId(), Issue: issue}, nil
	}
	id := target.GetExternalId()
	if id == "" {
		id = p.named(target.GetName())
	} else if p.audiences[id] == nil {
		return &v1.ReplaceAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING}, nil
	}
	if len(people) < AdPlatformMinimum {
		delete(p.audiences, id)
		return &v1.ReplaceAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL}, nil
	}
	if id == "" {
		p.made++
		id = strconv.Itoa(p.made)
	}
	if p.audiences == nil {
		p.audiences = map[string]*AdAudience{}
	}
	if p.audiences[id] == nil {
		p.audiences[id] = &AdAudience{Name: target.GetName()}
	}
	p.audiences[id].Members, p.audiences[id].State = people, v1.AdAudienceState_AD_AUDIENCE_STATE_READY
	return &v1.ReplaceAdAudienceResponse{
		ExternalId: id, State: v1.AdAudienceState_AD_AUDIENCE_STATE_READY, MembersSent: int64(len(people)),
	}, nil
}

func (p *AdPlatform) named(name string) string {
	for id, audience := range p.audiences {
		if audience.Name == name {
			return id
		}
	}
	return ""
}

func (p *AdPlatform) ReadAdAudience(_ context.Context, req *v1.ReadAdAudienceRequest) (*v1.ReadAdAudienceResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if issue := p.refusal(req.GetOauth()); issue != nil {
		return &v1.ReadAdAudienceResponse{Issue: issue}, nil
	}
	audience := p.audiences[req.GetExternalId()]
	if audience == nil {
		return &v1.ReadAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING}, nil
	}
	return &v1.ReadAdAudienceResponse{State: audience.State}, nil
}

func (p *AdPlatform) DeleteAdAudience(_ context.Context, req *v1.DeleteAdAudienceRequest) (*v1.DeleteAdAudienceResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if issue := p.refusal(req.GetOauth()); issue != nil {
		return &v1.DeleteAdAudienceResponse{Issue: issue}, nil
	}
	delete(p.audiences, req.GetExternalId())
	return &v1.DeleteAdAudienceResponse{}, nil
}
