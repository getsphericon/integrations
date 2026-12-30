package telegramads

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/peoplefile"
)

const (
	// batchSize is the most numbers Telegram takes in one request.
	batchSize     = 10_000
	maxListLength = 128 << 20
	// maxTitle is the longest title of an audience, in bytes: Telegram counts characters when it makes one and
	// bytes when it edits one.
	maxTitle  = 64
	titleHash = 12
	// maxPages ends a list of audiences that never comes to its total.
	maxPages     = 100
	batchRepeats = 2
	// maxFloodWait is the longest wait, in seconds, that is waited out inside a call, and floodWaits how often
	// for one request.
	maxFloodWait = 60
	floodWaits   = 10
)

var (
	// maxListPeople is the most numbers Telegram keeps in one audience.
	maxListPeople int64 = 1_000_000
	// repeatPause is waited before a request is sent again, and twice as long before the second time.
	repeatPause = time.Second
	// floodSecond is the second of a wait that Telegram asks for.
	floodSecond = time.Second
)

func sha256Of(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}

// audience is what Telegram says of an audience.
type audience struct {
	ID    int64  `json:"audience_id"`
	Title string `json:"title"`
	// Size is approximate: 0 is empty, and 50 is fewer than 100.
	Size *int64 `json:"size"`
	Ads  *int64 `json:"ads_count"`
}

// titleOf is the title of the audience of a name. A long name is cut, and ends in a hash of the whole of it,
// so that two names never share a title.
func titleOf(name string) string {
	if len(name) <= maxTitle {
		return name
	}
	mark := " #" + sha256Of([]byte(name))[:titleHash]
	cut := maxTitle - len(mark)
	for !utf8.RuneStart(name[cut]) {
		cut--
	}
	return name[:cut] + mark
}

// idOf reads an ID the adapter gave out, 0 when it is none.
func idOf(external string) int64 {
	id, err := strconv.ParseInt(external, 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

// phonesOnly drops the email addresses, which Telegram does not take, so that a person with no phone number
// is left out.
func phonesOnly(members integrations.AdAudienceList) integrations.AdAudienceList {
	return func(yield func(*v1.AdAudienceMember, error) bool) {
		for member, err := range members {
			if err != nil {
				yield(nil, err)
				return
			}
			if !yield(&v1.AdAudienceMember{Phone: member.GetPhone()}, nil) {
				return
			}
		}
	}
}

func (a *Adapter) ReplaceAdAudience(ctx context.Context, target *v1.AdAudienceTarget, members integrations.AdAudienceList) (*v1.ReplaceAdAudienceResponse, error) {
	refused := func(id string, issue *v1.Issue) *v1.ReplaceAdAudienceResponse {
		return &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: issue}
	}
	people, err := peoplefile.Read(phonesOnly(members), "", sha256Of, peoplefile.Limits{People: maxListPeople, Bytes: maxListLength})
	if errors.Is(err, peoplefile.ErrTooLong) {
		return refused(target.GetExternalId(), &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}), nil
	}
	if err != nil {
		return nil, err
	}
	held, ok := a.account(target.GetAccount().GetCredentials().GetValues())
	if !ok {
		return refused(target.GetExternalId(), &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	response, id, err := held.replace(ctx, target.GetExternalId(), titleOf(target.GetName()), people)
	// An answer that was cut, or a call that ran out of time, still says which audience it left half done. A
	// caller that cancelled wants no answer.
	if id != "" && !errors.Is(ctx.Err(), context.Canceled) && (errors.Is(err, errResponse) || errors.Is(err, context.DeadlineExceeded)) {
		return refused(id, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}), nil
	}
	issue, err := issueIn(err)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		// The ID of an audience that was found or made goes back, so that the caller can delete it.
		return refused(id, issue), nil
	}
	return response, nil
}

// replace returns beside an error the ID of the audience it was working on, as far as it knows one.
func (a *account) replace(ctx context.Context, external, title string, people *peoplefile.File) (*v1.ReplaceAdAudienceResponse, string, error) {
	empty := people.People() == 0
	id := idOf(external)
	if external == "" {
		found, ok, err := a.find(ctx, func(u audience) bool { return u.Title == title })
		if err != nil {
			return nil, "", err
		}
		if ok {
			id = found.ID
		}
	} else {
		_, found, err := a.read(ctx, id)
		switch {
		case err != nil:
			return nil, external, err
		case !found && !empty:
			return &v1.ReplaceAdAudienceResponse{ExternalId: external, State: v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING}, external, nil
		case !found:
			id = 0
		}
	}
	if id == 0 {
		if empty {
			return &v1.ReplaceAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL}, "", nil
		}
		var err error
		if id, err = a.create(ctx, title, firstBatch(people)); err != nil {
			return nil, "", err
		}
	}
	answered := strconv.FormatInt(id, 10)
	size, err := a.fill(ctx, id, people)
	if err != nil {
		return nil, answered, err
	}
	state := v1.AdAudienceState_AD_AUDIENCE_STATE_READY
	switch {
	case empty:
		state = v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL
	case size == 0:
		state = v1.AdAudienceState_AD_AUDIENCE_STATE_PROCESSING
	}
	return &v1.ReplaceAdAudienceResponse{ExternalId: answered, State: state, MembersSent: people.People()}, answered, nil
}

// firstBatch is the numbers of the first request.
func firstBatch(people *peoplefile.File) []string {
	batch := make([]string, 0, min(people.People(), batchSize))
	for _, phone := range people.Rows() {
		if batch = append(batch, phone); len(batch) == batchSize {
			break
		}
	}
	return batch
}

// fill makes the audience hold the people and nobody else: the first request empties it and adds the first
// batch, and the others add the rest. It returns the size Telegram answers last.
func (a *account) fill(ctx context.Context, id int64, people *peoplefile.File) (int64, error) {
	reset, size := true, int64(0)
	batch := make([]string, 0, min(people.People(), batchSize))
	flush := func() error {
		params := map[string]any{"audience_id": id}
		if reset {
			params["reset_phones"] = true
		}
		if len(batch) != 0 {
			params["add_phones"] = batch
		}
		var edited audience
		if err := a.send(ctx, "editAudience", params, &edited); err != nil {
			return err
		}
		if edited.ID != id || edited.Size == nil {
			return errResponse
		}
		reset, size, batch = false, *edited.Size, batch[:0]
		return nil
	}
	for _, phone := range people.Rows() {
		if batch = append(batch, phone); len(batch) == batchSize {
			if err := flush(); err != nil {
				return 0, err
			}
		}
	}
	// An empty list is one request too.
	if len(batch) != 0 || reset {
		if err := flush(); err != nil {
			return 0, err
		}
	}
	return size, nil
}

func (a *Adapter) ReadAdAudience(ctx context.Context, req *v1.ReadAdAudienceRequest) (*v1.ReadAdAudienceResponse, error) {
	held, ok := a.account(req.GetAccount().GetCredentials().GetValues())
	if !ok {
		return &v1.ReadAdAudienceResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	read, found, err := held.read(ctx, idOf(req.GetExternalId()))
	if err == nil && found && read.Size == nil {
		err = errResponse
	}
	issue, err := issueIn(err)
	switch {
	case err != nil:
		return nil, err
	case issue != nil:
		return &v1.ReadAdAudienceResponse{Issue: issue}, nil
	case !found:
		return &v1.ReadAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING}, nil
	case *read.Size == 0:
		return &v1.ReadAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL}, nil
	}
	return &v1.ReadAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_READY}, nil
}

func (a *Adapter) DeleteAdAudience(ctx context.Context, req *v1.DeleteAdAudienceRequest) (*v1.DeleteAdAudienceResponse, error) {
	held, ok := a.account(req.GetAccount().GetCredentials().GetValues())
	if !ok {
		return &v1.DeleteAdAudienceResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	err := held.remove(ctx, idOf(req.GetExternalId()))
	if errors.Is(err, errInUse) {
		return &v1.DeleteAdAudienceResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}}, nil
	}
	issue, err := issueIn(err)
	if err != nil {
		return nil, err
	}
	return &v1.DeleteAdAudienceResponse{Issue: issue}, nil
}

// errInUse is an audience that Telegram keeps, emptied, because ads use it.
var errInUse = errors.New("the Telegram Ads audience is in use")

// remove deletes an audience. One that is already gone is deleted. One that ads use is emptied, so that its
// people leave at once.
func (a *account) remove(ctx context.Context, id int64) error {
	held, found, err := a.read(ctx, id)
	if err != nil || !found {
		return err
	}
	if held.Ads == nil || *held.Ads == 0 {
		var deleted bool
		refused := a.call(ctx, "deleteAudience", map[string]any{"audience_id": id}, &deleted)
		if refused == nil && !deleted {
			refused = errResponse
		}
		if refused == nil || !aboutTheRequest(refused) {
			return refused
		}
		// The code for an audience in use is not known, so the audience is read again: one that no ad uses was
		// refused for another reason.
		held, found, err = a.read(ctx, id)
		switch {
		case err != nil || !found:
			return err
		case held.Ads != nil && *held.Ads == 0:
			return refused
		}
	}
	if _, err := a.fill(ctx, id, &peoplefile.File{}); err != nil {
		return err
	}
	return errInUse
}

// aboutTheRequest is whether Telegram answered with a code that may be about the audience asked for, not about
// the token, the account or the rate of requests.
func aboutTheRequest(err error) bool {
	// Anything else than a refusal has no code.
	refused, _ := errors.AsType[refusal](err)
	if refused.code == "" || refused.status >= http.StatusInternalServerError || refused.code == inProgress {
		return false
	}
	switch refused.issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE:
		return true
	}
	return false
}

// read reads an audience. It finds none only when Telegram answers without it, by its ID or in the list of the
// account: the code of a missing audience is not known.
func (a *account) read(ctx context.Context, id int64) (audience, bool, error) {
	if id == 0 {
		return audience{}, false, nil
	}
	var read []audience
	err := a.call(ctx, "getAudiencesById", map[string]any{"audience_ids": []int64{id}}, &read)
	if err == nil && read == nil {
		err = errResponse
	}
	if err != nil {
		if !aboutTheRequest(err) {
			return audience{}, false, err
		}
		_, found, listed := a.find(ctx, func(u audience) bool { return u.ID == id })
		switch {
		case listed != nil:
			return audience{}, false, listed
		case found:
			return audience{}, false, err
		}
		return audience{}, false, nil
	}
	for _, u := range read {
		if u.ID == id {
			return u, true, nil
		}
	}
	return audience{}, false, nil
}

type audiences struct {
	Total *int       `json:"total_count"`
	Items []audience `json:"audiences"`
}

func (a *account) page(ctx context.Context, params map[string]any) (audiences, error) {
	var page audiences
	err := a.call(ctx, "getAudiencesList", params, &page)
	if err == nil && (page.Items == nil || page.Total == nil) {
		err = errResponse
	}
	return page, err
}

// find is the first audience of the account that matches. Telegram answers all of them when no limit is asked
// for; should it answer fewer than it counts, the rest is asked for by offset.
func (a *account) find(ctx context.Context, matches func(audience) bool) (audience, bool, error) {
	params, listed := map[string]any{}, 0
	for range maxPages {
		page, err := a.page(ctx, params)
		if err != nil {
			return audience{}, false, err
		}
		for _, u := range page.Items {
			if matches(u) {
				if u.ID <= 0 {
					return audience{}, false, errResponse
				}
				return u, true, nil
			}
		}
		listed += len(page.Items)
		if listed >= *page.Total {
			return audience{}, false, nil
		}
		if len(page.Items) == 0 {
			break
		}
		params["offset"] = listed
	}
	// Audiences are left unread, so none can be said to be missing.
	return audience{}, false, errResponse
}

// create makes an audience of the first batch, since Telegram may want numbers to make one. The key lets the
// request be sent again without a second audience.
func (a *account) create(ctx context.Context, title string, phones []string) (int64, error) {
	key := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		return 0, errResponse
	}
	var made audience
	params := map[string]any{"title": title, "add_phones": phones, "idempotency_key": hex.EncodeToString(key)}
	if err := a.send(ctx, "createAudience", params, &made); err != nil {
		return 0, err
	}
	if made.ID <= 0 {
		return 0, errResponse
	}
	return made.ID, nil
}

// send sends a request that may be sent again, since it sets the same values or has a key. It waits out a
// short flood wait, and repeats a request whose answer was lost: stopping leaves part of the list.
func (a *account) send(ctx context.Context, method string, params map[string]any, output any) error {
	for lost, flooded := 0, 0; ; {
		err := a.call(ctx, method, params, output)
		if err == nil {
			return nil
		}
		var pause time.Duration
		refused, ok := errors.AsType[refusal](err)
		throttled := refused.issue.GetKind() == v1.IssueKind_ISSUE_KIND_THROTTLED
		switch {
		case ok && throttled && refused.wait > 0 && refused.wait <= maxFloodWait && flooded < floodWaits:
			pause = time.Duration(refused.wait) * floodSecond
			flooded++
		case passing(err) && lost < batchRepeats:
			pause = repeatPause << lost
			lost++
		default:
			return err
		}
		// A wait that outlasts the call would lose what Telegram said.
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= pause {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pause):
		}
	}
}

// passing is whether the answer to a request was lost or cut, or Telegram could not give one yet.
func passing(err error) bool {
	if refused, ok := errors.AsType[refusal](err); ok {
		return refused.status == 0 || refused.status >= http.StatusInternalServerError || refused.code == inProgress || refused.unread
	}
	return errors.Is(err, errResponse)
}
