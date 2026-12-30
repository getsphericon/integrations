package yandexaudience

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/peoplefile"
)

const (
	// header names the columns of a universal segment. The suffix says that the values are hashes.
	header = "email_SHA256,phone_SHA256"
	// minimumMembers is the shortest list Yandex makes a segment of, and the fewest people it shows
	// ads to.
	minimumMembers = 100
	maxFileLength  = 1 << 30
	segmentsPage   = 1000
	discardTimeout = 15 * time.Second
)

var segmentID = regexp.MustCompile("^[1-9][0-9]{0,18}$")

func sha256Of(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}

type segment struct {
	ID     int64  `json:"id"`
	Type   string `json:"type"`
	Owner  string `json:"owner"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

func (s segment) state() v1.AdAudienceState {
	switch s.Status {
	case "processed":
		return v1.AdAudienceState_AD_AUDIENCE_STATE_READY
	case "few_data":
		return v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL
	case "processing_failed":
		return v1.AdAudienceState_AD_AUDIENCE_STATE_FAILED
	default:
		return v1.AdAudienceState_AD_AUDIENCE_STATE_PROCESSING
	}
}

type segmentList struct {
	Segments []segment `json:"segments" exchange:"required"`
}

type segmentAnswer struct {
	Segment segment `json:"segment"`
}

// ReplaceAdAudience uploads the whole list. A list too short for Yandex makes no segment, and one
// that Yandex does not take in place of a longer one deletes the segment, so that the people who left
// the list do not stay in it.
func (a *Adapter) ReplaceAdAudience(ctx context.Context, target *v1.AdAudienceTarget, members integrations.AdAudienceList) (*v1.ReplaceAdAudienceResponse, error) {
	list, err := peoplefile.Read(members, header, sha256Of, peoplefile.Limits{People: math.MaxInt64, Bytes: maxFileLength})
	if errors.Is(err, peoplefile.ErrTooLong) {
		return &v1.ReplaceAdAudienceResponse{ExternalId: target.GetExternalId(), Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	if err != nil {
		return nil, err
	}
	token, id := target.GetAccount().GetOauth().GetAccessToken(), target.GetExternalId()
	if id == "" {
		// The list has segments of other kinds and of other logins too, which are not the caller's to change.
		found, issue, err := a.find(ctx, token, func(s segment) bool {
			return s.Name == target.GetName() && s.Type == "uploading" && s.Owner == target.GetAccount().GetId()
		})
		if err != nil || issue != nil {
			return &v1.ReplaceAdAudienceResponse{Issue: issue}, err
		}
		if found == nil {
			return a.create(ctx, token, target.GetName(), list)
		}
		id = strconv.FormatInt(found.ID, 10)
	}
	if !segmentID.MatchString(id) {
		return &v1.ReplaceAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING}, nil
	}
	if list.People() == 0 {
		return a.drop(ctx, token, id)
	}
	return a.replace(ctx, token, id, list)
}

func (a *Adapter) replace(ctx context.Context, token, id string, list *peoplefile.File) (*v1.ReplaceAdAudienceResponse, error) {
	file, err := list.Form()
	if err != nil {
		return nil, err
	}
	var changed segmentAnswer
	query := url.Values{"modification_type": {"replace"}, "check_size": {"false"}}
	answer, err := a.manage(ctx, token, http.MethodPost, "segment/"+id+"/modify_data", query, file, &changed)
	response := &v1.ReplaceAdAudienceResponse{ExternalId: id, MembersSent: list.People()}
	switch {
	case err != nil:
		return nil, err
	case answer.Issue == nil && strconv.FormatInt(changed.Segment.ID, 10) != id:
		return nil, errResponse
	case answer.Issue == nil:
		response.State = changed.Segment.state()
		return response, nil
	case answer.Status == http.StatusNotFound && list.People() < minimumMembers:
		// An earlier try may have deleted it for its size, with the answer lost.
		return tooSmall(), nil
	case answer.Status == http.StatusNotFound:
		return &v1.ReplaceAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING}, nil
	case kindOf(answer.Body) == "no_changes":
		// The segment holds this very list already.
		reading, err := a.read(ctx, token, id)
		response.State, response.Issue = reading.GetState(), reading.GetIssue()
		return response, err
	case answer.Status == http.StatusBadRequest && list.People() < minimumMembers:
		return a.drop(ctx, token, id)
	default:
		// What Yandex answers while it processes the segment is not known, so a refusal may pass.
		if answer.Issue.GetKind() == v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED {
			answer.Issue.Kind = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
		}
		return &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: answer.Issue}, nil
	}
}

// create uploads a file and names the segment Yandex made of it, which becomes one only then.
func (a *Adapter) create(ctx context.Context, token, name string, list *peoplefile.File) (*v1.ReplaceAdAudienceResponse, error) {
	if list.People() < minimumMembers {
		return tooSmall(), nil
	}
	file, err := list.Form()
	if err != nil {
		return nil, err
	}
	var uploaded segmentAnswer
	answer, err := a.manage(ctx, token, http.MethodPost, "segments/upload_csv_file", nil, file, &uploaded)
	if err != nil || answer.Issue != nil {
		return &v1.ReplaceAdAudienceResponse{Issue: answer.Issue}, err
	}
	if uploaded.Segment.ID <= 0 {
		return nil, errResponse
	}
	id := strconv.FormatInt(uploaded.Segment.ID, 10)
	body := map[string]any{"segment": map[string]any{
		"id": uploaded.Segment.ID, "name": name, "content_type": "unified", "hashed": true, "hashing_alg": "SHA256",
	}}
	var confirmed segmentAnswer
	answer, err = a.manage(ctx, token, http.MethodPost, "segment/"+id+"/confirm", nil, body, &confirmed)
	if err == nil && answer.Issue == nil && confirmed.Segment.ID != uploaded.Segment.ID {
		err = errResponse
	}
	if err != nil || answer.Issue != nil {
		a.discard(ctx, token, id)
		return &v1.ReplaceAdAudienceResponse{Issue: answer.Issue}, err
	}
	return &v1.ReplaceAdAudienceResponse{ExternalId: id, State: confirmed.Segment.state(), MembersSent: list.People()}, nil
}

// discard deletes an upload that did not become a segment, also after the deadline of its request.
func (a *Adapter) discard(ctx context.Context, token, id string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
	defer cancel()
	// A segment that was named after all is found by its name the next time. An upload without a name
	// stays at Yandex when this fails, and no ad can use it.
	_, _ = a.remove(ctx, token, id)
}

func (a *Adapter) drop(ctx context.Context, token, id string) (*v1.ReplaceAdAudienceResponse, error) {
	issue, err := a.remove(ctx, token, id)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: issue}, nil
	}
	return tooSmall(), nil
}

func tooSmall() *v1.ReplaceAdAudienceResponse {
	return &v1.ReplaceAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL}
}

func (a *Adapter) ReadAdAudience(ctx context.Context, req *v1.ReadAdAudienceRequest) (*v1.ReadAdAudienceResponse, error) {
	return a.read(ctx, req.GetAccount().GetOauth().GetAccessToken(), req.GetExternalId())
}

// read finds a segment in the list of all, since Yandex answers for no single one.
func (a *Adapter) read(ctx context.Context, token, id string) (*v1.ReadAdAudienceResponse, error) {
	found, issue, err := a.find(ctx, token, func(s segment) bool { return strconv.FormatInt(s.ID, 10) == id })
	switch {
	case err != nil:
		return nil, err
	case issue != nil:
		return &v1.ReadAdAudienceResponse{Issue: issue}, nil
	case found == nil:
		return &v1.ReadAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING}, nil
	}
	return &v1.ReadAdAudienceResponse{State: found.state()}, nil
}

func (a *Adapter) find(ctx context.Context, token string, matches func(segment) bool) (*segment, *v1.Issue, error) {
	for offset := 0; ; offset += segmentsPage {
		var page segmentList
		query := url.Values{"limit": {strconv.Itoa(segmentsPage)}, "offset": {strconv.Itoa(offset)}}
		answer, err := a.manage(ctx, token, http.MethodGet, "segments", query, nil, &page)
		if err != nil || answer.Issue != nil {
			return nil, answer.Issue, err
		}
		for _, segment := range page.Segments {
			if matches(segment) {
				return &segment, nil, nil
			}
		}
		if len(page.Segments) < segmentsPage {
			return nil, nil, nil
		}
	}
}

func (a *Adapter) DeleteAdAudience(ctx context.Context, req *v1.DeleteAdAudienceRequest) (*v1.DeleteAdAudienceResponse, error) {
	if !segmentID.MatchString(req.GetExternalId()) {
		return &v1.DeleteAdAudienceResponse{}, nil
	}
	issue, err := a.remove(ctx, req.GetAccount().GetOauth().GetAccessToken(), req.GetExternalId())
	if err != nil {
		return nil, err
	}
	return &v1.DeleteAdAudienceResponse{Issue: issue}, nil
}

func (a *Adapter) remove(ctx context.Context, token, id string) (*v1.Issue, error) {
	var deleted struct{}
	answer, err := a.manage(ctx, token, http.MethodDelete, "segment/"+id, nil, nil, &deleted)
	switch answer.Status {
	case http.StatusNotFound:
		return nil, nil
	case http.StatusBadRequest, http.StatusConflict:
		// Yandex keeps a segment that a look-alike segment was built from.
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}, nil
	}
	return answer.Issue, err
}
