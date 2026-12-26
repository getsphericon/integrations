package yandexaudience

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const (
	// minimumMembers is the shortest list Yandex makes a segment of, and the fewest people it shows
	// ads to.
	minimumMembers = 100
	segmentsPage   = 1000
	discardTimeout = 15 * time.Second
)

var segmentID = regexp.MustCompile("^[1-9][0-9]{0,18}$")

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
	Segments []segment `json:"segments"`
}

type segmentAnswer struct {
	Segment segment `json:"segment"`
}

type upload struct {
	content     io.Reader
	length      int64
	contentType string
}

// ReplaceAdAudience uploads the whole list. A list too short for Yandex makes no segment, and one
// that Yandex does not take in place of a longer one deletes the segment, so that the people who left
// the list do not stay in it.
func (a *Adapter) ReplaceAdAudience(ctx context.Context, target *v1.AdAudienceTarget, members integrations.AdAudienceList) (*v1.ReplaceAdAudienceResponse, error) {
	list, err := listOf(members)
	if err != nil {
		return nil, err
	}
	token, id := target.GetOauth().GetAccessToken(), target.GetExternalId()
	if id == "" {
		// The list has segments of other kinds and of other logins too, which are not the caller's to change.
		found, refused, err := a.find(ctx, token, func(s segment) bool {
			return s.Name == target.GetName() && s.Type == "uploading" && s.Owner == target.GetOauth().GetAccount()
		})
		if err != nil || refused.status != 0 {
			return &v1.ReplaceAdAudienceResponse{Issue: refused.issue()}, err
		}
		if found == nil {
			return a.create(ctx, token, target.GetName(), list)
		}
		id = strconv.FormatInt(found.ID, 10)
	}
	if !segmentID.MatchString(id) {
		return &v1.ReplaceAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING}, nil
	}
	if list.people == 0 {
		return a.drop(ctx, token, id)
	}
	return a.replace(ctx, token, id, list)
}

func (a *Adapter) replace(ctx context.Context, token, id string, list *list) (*v1.ReplaceAdAudienceResponse, error) {
	file, err := list.upload()
	if err != nil {
		return nil, err
	}
	var answer segmentAnswer
	query := url.Values{"modification_type": {"replace"}, "check_size": {"false"}}
	refused, err := a.manage(ctx, token, http.MethodPost, "segment/"+id+"/modify_data", query, file, &answer)
	response := &v1.ReplaceAdAudienceResponse{ExternalId: id, MembersSent: list.people}
	switch {
	case err != nil:
		return nil, err
	case refused.status == 0 && strconv.FormatInt(answer.Segment.ID, 10) != id:
		return nil, errResponse
	case refused.status == 0:
		response.State = answer.Segment.state()
		return response, nil
	case refused.status == http.StatusNotFound && list.people < minimumMembers:
		// An earlier try may have deleted it for its size, with the answer lost.
		return tooSmall(), nil
	case refused.status == http.StatusNotFound:
		return &v1.ReplaceAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING}, nil
	case refused.kind == "no_changes":
		// The segment holds this very list already.
		reading, err := a.read(ctx, token, id)
		response.State, response.Issue = reading.GetState(), reading.GetIssue()
		return response, err
	case refused.status == http.StatusBadRequest && list.people < minimumMembers:
		return a.drop(ctx, token, id)
	default:
		return &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: refused.issue()}, nil
	}
}

// create uploads a file and names the segment Yandex made of it, which becomes one only then.
func (a *Adapter) create(ctx context.Context, token, name string, list *list) (*v1.ReplaceAdAudienceResponse, error) {
	if list.people < minimumMembers {
		return tooSmall(), nil
	}
	file, err := list.upload()
	if err != nil {
		return nil, err
	}
	var uploaded segmentAnswer
	refused, err := a.manage(ctx, token, http.MethodPost, "segments/upload_csv_file", nil, file, &uploaded)
	if err != nil || refused.status != 0 {
		return &v1.ReplaceAdAudienceResponse{Issue: refused.issue()}, err
	}
	if uploaded.Segment.ID <= 0 {
		return nil, errResponse
	}
	id := strconv.FormatInt(uploaded.Segment.ID, 10)
	body, err := json.Marshal(map[string]any{"segment": map[string]any{
		"id": uploaded.Segment.ID, "name": name, "content_type": "unified", "hashed": true, "hashing_alg": "SHA256",
	}})
	if err != nil {
		return nil, errResponse
	}
	var answer segmentAnswer
	refused, err = a.manage(ctx, token, http.MethodPost, "segment/"+id+"/confirm", nil,
		&upload{content: bytes.NewReader(body), length: int64(len(body)), contentType: "application/json"}, &answer)
	if err == nil && refused.status == 0 && answer.Segment.ID != uploaded.Segment.ID {
		err = errResponse
	}
	if err != nil || refused.status != 0 {
		a.discard(ctx, token, id)
		return &v1.ReplaceAdAudienceResponse{Issue: refused.issue()}, err
	}
	return &v1.ReplaceAdAudienceResponse{ExternalId: id, State: answer.Segment.state(), MembersSent: list.people}, nil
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
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: issue}, nil
	}
	return tooSmall(), nil
}

func tooSmall() *v1.ReplaceAdAudienceResponse {
	return &v1.ReplaceAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL}
}

func (a *Adapter) ReadAdAudience(ctx context.Context, req *v1.ReadAdAudienceRequest) (*v1.ReadAdAudienceResponse, error) {
	return a.read(ctx, req.GetOauth().GetAccessToken(), req.GetExternalId())
}

// read finds a segment in the list of all, since Yandex answers for no single one.
func (a *Adapter) read(ctx context.Context, token, id string) (*v1.ReadAdAudienceResponse, error) {
	found, refused, err := a.find(ctx, token, func(s segment) bool { return strconv.FormatInt(s.ID, 10) == id })
	switch {
	case err != nil:
		return nil, err
	case refused.status != 0:
		return &v1.ReadAdAudienceResponse{Issue: refused.issue()}, nil
	case found == nil:
		return &v1.ReadAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING}, nil
	}
	return &v1.ReadAdAudienceResponse{State: found.state()}, nil
}

func (a *Adapter) find(ctx context.Context, token string, matches func(segment) bool) (*segment, refusal, error) {
	for offset := 0; ; offset += segmentsPage {
		var page segmentList
		query := url.Values{"limit": {strconv.Itoa(segmentsPage)}, "offset": {strconv.Itoa(offset)}}
		refused, err := a.manage(ctx, token, http.MethodGet, "segments", query, nil, &page)
		if err != nil || refused.status != 0 {
			return nil, refused, err
		}
		for _, segment := range page.Segments {
			if matches(segment) {
				return &segment, refusal{}, nil
			}
		}
		if len(page.Segments) < segmentsPage {
			return nil, refusal{}, nil
		}
	}
}

func (a *Adapter) DeleteAdAudience(ctx context.Context, req *v1.DeleteAdAudienceRequest) (*v1.DeleteAdAudienceResponse, error) {
	if !segmentID.MatchString(req.GetExternalId()) {
		return &v1.DeleteAdAudienceResponse{}, nil
	}
	issue, err := a.remove(ctx, req.GetOauth().GetAccessToken(), req.GetExternalId())
	if err != nil {
		return nil, err
	}
	return &v1.DeleteAdAudienceResponse{Issue: issue}, nil
}

func (a *Adapter) remove(ctx context.Context, token, id string) (v1.CheckIssue, error) {
	var answer struct{}
	refused, err := a.manage(ctx, token, http.MethodDelete, "segment/"+id, nil, nil, &answer)
	switch refused.status {
	case http.StatusNotFound:
		return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	case http.StatusBadRequest, http.StatusConflict:
		// Yandex keeps a segment that a look-alike segment was built from.
		return v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, nil
	}
	return refused.issue(), err
}

// fileOf is the form of one file, sent with its length and without a copy of the rows.
func fileOf(rows []io.Reader, length int64) (*upload, error) {
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	if _, err := writer.CreateFormFile("file", "people.csv"); err != nil {
		return nil, errResponse
	}
	opening := form.Len()
	if err := writer.Close(); err != nil {
		return nil, errResponse
	}
	content := append([]io.Reader{bytes.NewReader(form.Bytes()[:opening])}, rows...)
	content = append(content, bytes.NewReader(form.Bytes()[opening:]))
	return &upload{content: io.MultiReader(content...), length: length + int64(form.Len()), contentType: writer.FormDataContentType()}, nil
}
