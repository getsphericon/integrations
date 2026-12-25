package kajabi

import (
	"context"
	"net/url"
	"slices"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// sites are the ids of every site the key reaches.
func (a *Adapter) sites(ctx context.Context, token string) ([]string, v1.CheckIssue, error) {
	var found []string
	for number := 1; number <= maxPages; number++ {
		var page listing
		_, issue, err := a.read(ctx, token, "/v1/sites", pageQuery(number, 50), &page)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return nil, issue, err
		}
		for _, site := range page.Data {
			if !recordID.MatchString(site.ID) {
				return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
			}
			found = append(found, site.ID)
		}
		if page.Links.Next == "" || len(page.Data) == 0 {
			return found, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
	}
	return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, nil
}

// CheckConnection names the account by the id of its site, which stays the same when the key is
// replaced. A key that reaches several sites answers for the one it was bound to.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	token, issue, err := a.authorize(ctx, req.GetCredentials())
	if err != nil {
		return nil, err
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return unavailable(issue), nil
	}
	sites, issue, err := a.sites(ctx, token)
	if err != nil {
		return nil, err
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return unavailable(issue), nil
	}
	site, missing := req.GetAccountId(), v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	if site == "" {
		site, missing = strings.TrimSpace(req.GetCredentials()[siteSetting]), v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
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
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		access.Availability, access.Issue = unavailable(issue).GetAccess(), issue
	}
	return access, nil
}

// bound tells whether the key still reaches the site of the account.
func (a *Adapter) bound(ctx context.Context, token, site string) (v1.CheckIssue, error) {
	if !recordID.MatchString(site) {
		return v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil
	}
	var found document
	status, issue, err := a.read(ctx, token, "/v1/sites/"+site, nil, &found)
	switch {
	case err != nil:
		return issue, err
	case status == 404:
		return v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil
	case issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && found.Data.ID != site:
		return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
	}
	return issue, nil
}

func unavailable(issue v1.CheckIssue) *v1.CheckConnectionResponse {
	access := v1.CheckState_CHECK_STATE_UNKNOWN
	switch issue {
	case v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED,
		v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED:
		access = v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
	return &v1.CheckConnectionResponse{Access: access, Issue: issue}
}
