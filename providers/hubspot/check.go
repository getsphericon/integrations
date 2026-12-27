package hubspot

import (
	"context"
	"net/http"
	"strconv"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection names the account by its Hub ID, which stays the same when the key is rotated.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	key := req.GetCredentials()[keySetting]
	if key == "" {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	var account struct {
		PortalID int64 `exchange:"required"`
	}
	answer, err := a.call(ctx, key, http.MethodGet, "/account-info/2026-09/details", nil, &account)
	if err != nil {
		return nil, err
	}
	if answer.Issue != nil {
		return &v1.CheckConnectionResponse{Access: accessState(answer.Issue), Issue: answer.Issue}, nil
	}
	if account.PortalID <= 0 {
		return nil, errResponse
	}
	contacts, err := a.checkContacts(ctx, key)
	if err != nil {
		return nil, err
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: strconv.FormatInt(account.PortalID, 10),
		ImportStreams: []*v1.ResourceAccess{{Id: contactsStream, Availability: accessState(contacts), Issue: contacts}},
	}, nil
}

func (a *Adapter) checkContacts(ctx context.Context, key string) (*v1.Issue, error) {
	var page contactList
	answer, err := a.call(ctx, key, http.MethodGet, contactsPath+"?limit=1", nil, &page)
	return answer.Issue, err
}

func accessState(issue *v1.Issue) v1.CheckState {
	switch issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_UNSPECIFIED:
		return v1.CheckState_CHECK_STATE_AVAILABLE
	case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
		return v1.CheckState_CHECK_STATE_UNAVAILABLE
	default:
		return v1.CheckState_CHECK_STATE_UNKNOWN
	}
}
