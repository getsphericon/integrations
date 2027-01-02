package metaads

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/peoplefile"
)

const (
	// batchSize is the most rows Meta takes in one request.
	batchSize      = 10_000
	pageSize       = 100
	maxPages       = 100
	maxListLength  = 128 << 20
	batchRepeats   = 2
	discardTimeout = 15 * time.Second

	replaceInProgress = 414
)

var (
	// maxListPeople keeps a replacement to 100 requests, so that it ends within the time of a call: a session
	// cut by the deadline leaves part of the list, and the next one would be cut the same way.
	maxListPeople int64 = 1_000_000
	// repeatPause is waited before a batch is sent again, and twice as long before the second time.
	repeatPause = time.Second
)

func sha256Of(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}

type status struct {
	Code int `json:"code"`
}

// audience is what Meta says of a custom audience.
type audience struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Subtype   string `json:"subtype"`
	Operation status `json:"operation_status"`
	Delivery  status `json:"delivery_status"`
}

// state is what the codes of an audience mean. A code that is not known leaves it PROCESSING, never READY.
func (u audience) state() v1.AdAudienceState {
	switch u.Operation.Code {
	// Normal, or done with few people recognized or many rows that are no identifier: it delivers or not by
	// its delivery status.
	case 200, 411, 412:
		switch code := u.Delivery.Code; {
		case code == 200:
			return v1.AdAudienceState_AD_AUDIENCE_STATE_READY
		case code == 300:
			return v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL
		case code >= 400:
			return v1.AdAudienceState_AD_AUDIENCE_STATE_FAILED
		}
	// The replacement failed, Meta flagged the audience, or an error.
	case 415, 471, 500:
		return v1.AdAudienceState_AD_AUDIENCE_STATE_FAILED
	}
	return v1.AdAudienceState_AD_AUDIENCE_STATE_PROCESSING
}

func (a *Adapter) ReplaceAdAudience(ctx context.Context, target *v1.AdAudienceTarget, members integrations.AdAudienceList) (*v1.ReplaceAdAudienceResponse, error) {
	people, err := peoplefile.Read(members, "", sha256Of, peoplefile.Limits{People: maxListPeople, Bytes: maxListLength})
	if errors.Is(err, peoplefile.ErrTooLong) {
		return &v1.ReplaceAdAudienceResponse{ExternalId: target.GetExternalId(), Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	if err != nil {
		return nil, err
	}
	held, ok := a.account(target.GetAccount().GetCredentials().GetValues(), target.GetAccount().GetId())
	if !ok {
		return &v1.ReplaceAdAudienceResponse{ExternalId: target.GetExternalId(), Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	response, err := held.replace(ctx, target.GetExternalId(), target.GetName(), people)
	issue, err := issueIn(err)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return &v1.ReplaceAdAudienceResponse{ExternalId: target.GetExternalId(), Issue: issue}, nil
	}
	return response, nil
}

func (a *account) replace(ctx context.Context, external, name string, people *peoplefile.File) (*v1.ReplaceAdAudienceResponse, error) {
	id := external
	if external == "" {
		// Only an audience of customer lists takes people; another kind of this name is the owner's.
		found, err := a.find(ctx, func(u audience) bool { return u.Name == name && u.Subtype == "CUSTOM" })
		if err != nil {
			return nil, err
		}
		id = found
	}
	if people.People() == 0 {
		// Meta documents no replacement by nothing, and nobody may stay in the audience.
		if err := a.remove(ctx, id); err != nil {
			return nil, err
		}
		return &v1.ReplaceAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL}, nil
	}
	if id != "" {
		held, found, err := a.read(ctx, id)
		switch {
		case err != nil:
			return nil, err
		case !found && external != "":
			return &v1.ReplaceAdAudienceResponse{ExternalId: external, State: v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING}, nil
		case !found:
			// Deleted since it was listed: the caller named none, so none is missing.
			id = ""
		case held.Operation.Code == replaceInProgress:
			return nil, busy()
		}
	}
	made := id == ""
	if made {
		var err error
		if id, err = a.create(ctx, name); err != nil {
			return nil, err
		}
	}
	if err := a.upload(ctx, id, people); err != nil {
		if made {
			a.discard(ctx, id)
		}
		return nil, err
	}
	return &v1.ReplaceAdAudienceResponse{
		ExternalId: id, State: v1.AdAudienceState_AD_AUDIENCE_STATE_PROCESSING, MembersSent: people.People(),
	}, nil
}

func (a *Adapter) ReadAdAudience(ctx context.Context, req *v1.ReadAdAudienceRequest) (*v1.ReadAdAudienceResponse, error) {
	held, ok := a.account(req.GetAccount().GetCredentials().GetValues(), req.GetAccount().GetId())
	if !ok {
		return &v1.ReadAdAudienceResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	read, found, err := held.read(ctx, req.GetExternalId())
	issue, err := issueIn(err)
	switch {
	case err != nil:
		return nil, err
	case issue != nil:
		return &v1.ReadAdAudienceResponse{Issue: issue}, nil
	case !found:
		return &v1.ReadAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING}, nil
	}
	return &v1.ReadAdAudienceResponse{State: read.state()}, nil
}

func (a *Adapter) DeleteAdAudience(ctx context.Context, req *v1.DeleteAdAudienceRequest) (*v1.DeleteAdAudienceResponse, error) {
	held, ok := a.account(req.GetAccount().GetCredentials().GetValues(), req.GetAccount().GetId())
	if !ok {
		return &v1.DeleteAdAudienceResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	issue, err := issueIn(held.remove(ctx, req.GetExternalId()))
	if err != nil {
		return nil, err
	}
	return &v1.DeleteAdAudienceResponse{Issue: issue}, nil
}

// read reads an audience, and finds none for an ID the adapter never gave out.
func (a *account) read(ctx context.Context, id string) (audience, bool, error) {
	var read audience
	if !objectID.MatchString(id) {
		return read, false, nil
	}
	err := a.call(ctx, http.MethodGet, "/"+id, url.Values{"fields": {"operation_status,delivery_status"}}, &read)
	if err != nil {
		gone, err := a.gone(ctx, id, err)
		if gone {
			return read, false, nil
		}
		return read, false, err
	}
	return read, true, nil
}

// remove deletes an audience. One that is already gone is deleted.
func (a *account) remove(ctx context.Context, id string) error {
	if !objectID.MatchString(id) {
		return nil
	}
	var answer struct {
		Success bool `json:"success"`
	}
	err := a.call(ctx, http.MethodDelete, "/"+id, nil, &answer)
	if err != nil {
		gone, err := a.gone(ctx, id, err)
		if gone {
			return nil
		}
		return err
	}
	if !answer.Success {
		return errResponse
	}
	return nil
}

// gone settles a refusal that may mean a missing audience or a token that may not see it: the audience is gone
// only when the audiences of the account can be listed and it is not among them. Otherwise the error stays.
func (a *account) gone(ctx context.Context, id string, failure error) (bool, error) {
	if refused, ok := errors.AsType[refusal](failure); !ok || !unknownObject(refused.code, refused.subcode) {
		return false, failure
	}
	found, err := a.find(ctx, func(u audience) bool { return u.ID == id })
	switch {
	case err != nil:
		return false, err
	case found != "":
		return false, failure
	}
	return true, nil
}

// find is the ID of the first audience of the account that matches, empty when none does.
func (a *account) find(ctx context.Context, matches func(audience) bool) (string, error) {
	params := url.Values{"fields": {"id,name,subtype"}, "limit": {strconv.Itoa(pageSize)}}
	for range maxPages {
		var page struct {
			Data   []audience `json:"data"`
			Paging struct {
				Next    string `json:"next"`
				Cursors struct {
					After string `json:"after"`
				} `json:"cursors"`
			} `json:"paging"`
		}
		if err := a.call(ctx, http.MethodGet, "/act_"+a.id+"/customaudiences", params, &page); err != nil {
			return "", err
		}
		if page.Data == nil {
			return "", errResponse
		}
		for _, u := range page.Data {
			if matches(u) {
				if !objectID.MatchString(u.ID) {
					return "", errResponse
				}
				return u.ID, nil
			}
		}
		// The link to the next page may carry the token, so only its cursor is taken.
		after := page.Paging.Cursors.After
		if page.Paging.Next == "" {
			return "", nil
		}
		if after == "" || after == params.Get("after") {
			return "", errResponse
		}
		params.Set("after", after)
	}
	// Audiences are left unread, so none can be said to be missing.
	return "", errResponse
}

func (a *account) create(ctx context.Context, name string) (string, error) {
	var made audience
	params := url.Values{"name": {name}, "subtype": {"CUSTOM"}, "customer_file_source": {"USER_PROVIDED_ONLY"}}
	if err := a.call(ctx, http.MethodPost, "/act_"+a.id+"/customaudiences", params, &made); err != nil {
		return "", err
	}
	if !objectID.MatchString(made.ID) {
		return "", errResponse
	}
	return made.ID, nil
}

// uploadSession tells Meta which batch of which session a request is.
type uploadSession struct {
	ID    int64 `json:"session_id"`
	Batch int   `json:"batch_seq"`
	Last  bool  `json:"last_batch_flag"`
	Total int64 `json:"estimated_num_total"`
}

// uploadPayload has the hashes of a person in each row, in the order of Schema.
type uploadPayload struct {
	Schema [2]string   `json:"schema"`
	Data   [][2]string `json:"data"`
}

// upload replaces the people of an audience in one session of requests. Meta ends a session that gets no last
// request after 90 minutes, and the audience then holds what had arrived.
func (a *account) upload(ctx context.Context, id string, people *peoplefile.File) error {
	drawn, err := rand.Int(rand.Reader, big.NewInt(math.MaxInt64))
	if err != nil {
		return errResponse
	}
	session := uploadSession{ID: drawn.Int64() + 1, Total: people.People()}
	payload := uploadPayload{Schema: [2]string{"EMAIL", "PHONE"}}
	sent := int64(0)
	for email, phone := range people.Rows() {
		payload.Data = append(payload.Data, [2]string{email, phone})
		sent++
		if len(payload.Data) < batchSize && sent < session.Total {
			continue
		}
		session.Batch++
		session.Last = sent == session.Total
		about, err := json.Marshal(session)
		if err != nil {
			return errResponse
		}
		rows, err := json.Marshal(payload)
		if err != nil {
			return errResponse
		}
		if err := a.send(ctx, id, url.Values{"session": {string(about)}, "payload": {string(rows)}}); err != nil {
			return err
		}
		payload.Data = payload.Data[:0]
	}
	return nil
}

// send sends one batch of a session, and sends the same one again when its answer was lost or Meta was
// unavailable. Retries are otherwise the caller's, but a caller can only start a new session, and only once
// Meta has ended this one, up to 90 minutes in which the audience is left with part of the list.
func (a *account) send(ctx context.Context, id string, params url.Values) error {
	for repeat := 0; ; repeat++ {
		var answer struct {
			Audience any `json:"audience_id"`
		}
		err := a.call(ctx, http.MethodPost, "/"+id+"/usersreplace", params, &answer)
		switch {
		case err == nil && answer.Audience != nil:
			return nil
		case err == nil:
			return errResponse
		case repeat == batchRepeats || !passing(err):
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(repeatPause << repeat):
		}
	}
}

// passing is whether the same request may succeed in a moment: its answer was lost or cut, or Meta was
// unavailable. What Meta says of the session itself (code 2650) stays said.
func passing(err error) bool {
	if refused, ok := errors.AsType[refusal](err); ok {
		return refused.issue.GetKind() == v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE && refused.code != 2650
	}
	return errors.Is(err, errResponse)
}

// discard deletes an audience made by a call that could not fill it, also after the deadline of its request.
// When it fails, the next replacement finds the audience by its name.
func (a *account) discard(ctx context.Context, id string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
	defer cancel()
	_ = a.remove(ctx, id)
}
