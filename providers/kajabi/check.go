package kajabi

import (
	"context"
	"net/url"
	"slices"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// sites are the ids of every site the key reaches.
func (a *Adapter) sites(ctx context.Context, token string) ([]string, *v1.Issue, error) {
	var found []string
	for number := 1; number <= maxPages; number++ {
		var page listing
		_, issue, err := a.read(ctx, token, "/v1/sites", pageQuery(number, 50), &page)
		if err != nil || issue != nil {
			return nil, issue, err
		}
		for _, site := range page.Data {
			if !recordID.MatchString(site.ID) {
				return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
			}
			found = append(found, site.ID)
		}
		if page.Links.Next == "" || len(page.Data) == 0 {
			return found, nil, nil
		}
	}
	return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, nil
}

// CheckConnection names the account by the id of its site, which stays the same when the key is
// replaced. A key that reaches several sites answers for the one it was bound to.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	token, issue, err := a.authorize(ctx, req.GetAccount().GetCredentials().GetValues())
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return unavailable(issue), nil
	}
	sites, issue, err := a.sites(ctx, token)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return unavailable(issue), nil
	}
	site, missing := req.GetAccount().GetId(), &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	if site == "" {
		site, missing = strings.TrimSpace(req.GetAccount().GetCredentials().GetValues()[siteSetting]), &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
		if site == "" && len(sites) == 1 {
			site = sites[0]
		}
	}
	if !slices.Contains(sites, site) {
		return unavailable(missing), nil
	}
	contacts := pageQuery(1, 1)
	contacts.Set("filter[site_id]", site)
	stream, err := a.probe(ctx, token, contactsStream, "/v1/contacts", contacts)
	if err != nil {
		return nil, err
	}
	// Only the account owner's key reaches the webhooks.
	topic, err := a.probe(ctx, token, activityTopic, "/v1/hooks", pageQuery(1, 1))
	if err != nil {
		return nil, err
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: site,
		ImportStreams: []*v1.ResourceAccess{stream}, SubscriptionTopics: []*v1.ResourceAccess{topic},
	}, nil
}

func (a *Adapter) probe(ctx context.Context, token, id, path string, query url.Values) (*v1.ResourceAccess, error) {
	var page listing
	_, issue, err := a.read(ctx, token, path, query, &page)
	if err != nil {
		return nil, err
	}
	access := &v1.ResourceAccess{Id: id, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
	if issue != nil {
		access.Availability, access.Issue = unavailable(issue).GetAccess(), issue
	}
	return access, nil
}

// bound tells whether the key still reaches the site of the account.
func (a *Adapter) bound(ctx context.Context, token, site string) (*v1.Issue, error) {
	if !recordID.MatchString(site) {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	}
	var found document
	status, issue, err := a.read(ctx, token, "/v1/sites/"+site, nil, &found)
	switch {
	case err != nil:
		return issue, err
	case status == 404:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	case issue == nil && found.Data.ID != site:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
	}
	return issue, nil
}

func unavailable(issue *v1.Issue) *v1.CheckConnectionResponse {
	access := v1.CheckState_CHECK_STATE_UNKNOWN
	switch issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED,
		v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED:
		access = v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
	return &v1.CheckConnectionResponse{Access: access, Issue: issue}
}
