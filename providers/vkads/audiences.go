package vkads

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/peoplefile"
	"google.golang.org/protobuf/proto"
)

const (
	segmentsPath = "/api/v2/remarketing/segments"
	listsPath    = "/api/v3/remarketing/users_lists"

	// header names the columns of a "human" list, which holds identifiers of several kinds.
	header = "email,phone"
	// minimumMembers is the shortest list VK Ads takes, by its help.
	minimumMembers = 100
	maxListLength  = 128 << 20
	maxListPeople  = 5_000_000

	usersListSource = "remarketing_users_list"
	pageSize        = 50
	discardTimeout  = 15 * time.Second
)

// refusal is an operation VK Ads did not carry out.
type refusal struct{ issue *v1.Issue }

func (r *refusal) Error() string { return "VK Ads refused: " + r.issue.GetKind().String() }

// errInUse is the refusal to delete what something else at VK Ads is built on.
var errInUse = &refusal{&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}}

// issueIn takes a refusal out of err.
func issueIn(err error) (*v1.Issue, error) {
	if refused, ok := errors.AsType[*refusal](err); ok {
		return proto.CloneOf(refused.issue), nil
	}
	return nil, err
}

// source is what an audience is made of: a list of people, or something the owner added.
type source struct {
	ID     int64        `json:"id,omitempty"`
	Type   string       `json:"object_type"`
	Params sourceParams `json:"params"`
}

type sourceParams struct {
	SourceID int64  `json:"source_id"`
	Type     string `json:"type"`
}

func sourceOf(list int64) source {
	return source{Type: usersListSource, Params: sourceParams{SourceID: list, Type: "positive"}}
}

type usersList struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Status  string `json:"status"`
	Matched *int64 `json:"matched_ids_count"`
}

// gone is whether VK Ads has deleted the list or is about to.
func (l usersList) gone() bool {
	return slices.Contains([]string{"pending_delete", "deleting", "deleted", "deleted_to_notify"}, l.Status)
}

func (l usersList) ready() bool { return l.Status == "ready" }

// uploaded is the answer to an upload: a list, or why there is none. A list with a few bad lines may come with
// both, and the rest of its lines are taken.
type uploaded struct {
	ID    int64 `json:"id"`
	Error struct {
		Fields struct {
			File []struct {
				Code string `json:"code"`
			} `json:"file"`
		} `json:"fields"`
	} `json:"error"`
}

func (u *uploaded) tooShort() bool {
	for _, refused := range u.Error.Fields.File {
		if refused.Code == "not_enough_ids" {
			return true
		}
	}
	return false
}

// UnmarshalJSON reads what it can: the errors of single lines have another form than those of the file.
func (u *uploaded) UnmarshalJSON(body []byte) error {
	type plain uploaded
	err := json.Unmarshal(body, (*plain)(u))
	if _, ok := errors.AsType[*json.UnmarshalTypeError](err); ok && u.ID > 0 {
		return nil
	}
	return err
}

// audience is one audience of an account. VK Ads calls it a segment, and ads name it by its ID. The people
// are in a list, which is a source of the audience. A list cannot be replaced, so a new one goes in beside
// it, and the one before goes once VK Ads has processed the new one: ads run on meanwhile.
type audience struct {
	*Adapter
	token, name string
}

// md5Of hashes the way VK Ads does. It takes no other hash of an email address.
func md5Of(value []byte) string {
	sum := md5.Sum(value) //nolint:gosec // the platform names the algorithm
	return hex.EncodeToString(sum[:])
}

// idOf reads an ID the adapter gave out, 0 when it is none.
func idOf(external string) int64 {
	id, err := strconv.ParseInt(external, 10, 64)
	if err != nil || id < 0 {
		return 0
	}
	return id
}

func (a *Adapter) ReplaceAdAudience(ctx context.Context, target *v1.AdAudienceTarget, members integrations.AdAudienceList) (*v1.ReplaceAdAudienceResponse, error) {
	people, err := peoplefile.Read(members, header, md5Of, peoplefile.Limits{People: maxListPeople, Bytes: maxListLength})
	if errors.Is(err, peoplefile.ErrTooLong) {
		return &v1.ReplaceAdAudienceResponse{ExternalId: target.GetExternalId(), Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	if err != nil {
		return nil, err
	}
	held := &audience{Adapter: a, token: target.GetAccount().GetOauth().GetAccessToken(), name: target.GetName()}
	response, err := held.replace(ctx, target.GetExternalId(), people)
	issue, err := issueBeside(response.GetState(), err)
	if err != nil {
		return nil, err
	}
	if response == nil {
		response = &v1.ReplaceAdAudienceResponse{ExternalId: target.GetExternalId()}
	}
	response.Issue = issue
	return response, nil
}

func (a *Adapter) ReadAdAudience(ctx context.Context, req *v1.ReadAdAudienceRequest) (*v1.ReadAdAudienceResponse, error) {
	held := &audience{Adapter: a, token: req.GetAccount().GetOauth().GetAccessToken(), name: req.GetName()}
	state, err := held.settle(ctx, idOf(req.GetExternalId()))
	issue, err := issueBeside(state, err)
	if err != nil {
		return nil, err
	}
	return &v1.ReadAdAudienceResponse{State: state, Issue: issue}, nil
}

func (a *Adapter) DeleteAdAudience(ctx context.Context, req *v1.DeleteAdAudienceRequest) (*v1.DeleteAdAudienceResponse, error) {
	held := &audience{Adapter: a, token: req.GetAccount().GetOauth().GetAccessToken(), name: req.GetName()}
	_, err := held.remove(ctx, idOf(req.GetExternalId()))
	issue, err := issueIn(err)
	if err != nil {
		return nil, err
	}
	return &v1.DeleteAdAudienceResponse{Issue: issue}, nil
}

// issueBeside is issueIn for a call that may have found out or changed what the audience is before it failed.
// That is answered in any case, or the caller would take a deleted audience for one that stands.
func issueBeside(state v1.AdAudienceState, err error) (*v1.Issue, error) {
	issue, err := issueIn(err)
	if err != nil && state != v1.AdAudienceState_AD_AUDIENCE_STATE_UNSPECIFIED {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, nil
	}
	return issue, err
}

// replace may answer with a refusal beside what became of the audience.
func (a *audience) replace(ctx context.Context, external string, people *peoplefile.File) (*v1.ReplaceAdAudienceResponse, error) {
	id := idOf(external)
	if external == "" {
		var err error
		if id, err = a.find(ctx); err != nil {
			return nil, err
		}
	}
	if people.People() < minimumMembers {
		return a.tooSmall(ctx, id)
	}
	if external != "" {
		if _, found, err := a.sources(ctx, id); err != nil {
			return nil, err
		} else if !found {
			return &v1.ReplaceAdAudienceResponse{ExternalId: external, State: v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING}, a.removeLists(ctx)
		}
	}
	list, err := a.upload(ctx, people)
	if err != nil {
		return nil, err
	}
	if list == 0 {
		return a.tooSmall(ctx, id)
	}
	if id == 0 {
		id, err = a.create(ctx, list)
	} else {
		err = a.attach(ctx, id, list)
	}
	if err != nil {
		a.discard(ctx, list)
		// Whether an audience takes a list still in processing is not known, so such a refusal may pass.
		if refused, ok := errors.AsType[*refusal](err); ok && refused.issue.GetKind() == v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED {
			refused.issue.Kind = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
		}
		return nil, err
	}
	return &v1.ReplaceAdAudienceResponse{
		ExternalId: strconv.FormatInt(id, 10), State: v1.AdAudienceState_AD_AUDIENCE_STATE_PROCESSING, MembersSent: people.People(),
	}, nil
}

// tooSmall deletes the audience when the list is too short to take the place of the one before, so that the
// people who left do not stay in it.
func (a *audience) tooSmall(ctx context.Context, id int64) (*v1.ReplaceAdAudienceResponse, error) {
	gone, err := a.remove(ctx, id)
	if !gone {
		return nil, err
	}
	return &v1.ReplaceAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL}, err
}

// settle leaves the audience with its newest list, and says how far VK Ads is with that one. Until it is
// ready, the newest ready one before it stays too. A refusal comes beside the state.
func (a *audience) settle(ctx context.Context, id int64) (v1.AdAudienceState, error) {
	const (
		unspecified = v1.AdAudienceState_AD_AUDIENCE_STATE_UNSPECIFIED
		processing  = v1.AdAudienceState_AD_AUDIENCE_STATE_PROCESSING
	)
	sources, found, err := a.sources(ctx, id)
	if err != nil {
		return unspecified, err
	}
	if !found {
		return v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING, a.removeLists(ctx)
	}
	lists, err := a.lists(ctx)
	if err != nil {
		return unspecified, err
	}
	// attached are the sources that hold a list of this audience, by the list. The owner's own sources are
	// left alone.
	attached := map[int64]int64{}
	for _, source := range sources {
		if source.Type != usersListSource {
			continue
		}
		list := source.Params.SourceID
		if list == 0 {
			return unspecified, errResponse
		}
		if _, listed := lists[list]; !listed {
			// A list that was just made may not be listed yet, and one of the owner's has another name.
			if err := a.addList(ctx, lists, list); err != nil {
				return unspecified, err
			}
		}
		if _, ours := lists[list]; ours {
			attached[list] = source.ID
		}
	}
	newest, kept := usersList{}, usersList{}
	for id, list := range lists {
		if id > newest.ID {
			newest = list
		}
		if _, holds := attached[id]; holds && id > kept.ID && list.ready() {
			kept = list
		}
	}
	if _, holds := attached[newest.ID]; !holds || newest.gone() {
		// Someone took the newest list out, or VK Ads deleted it. The people of the one before may still be in
		// the audience. Nothing is deleted, so that the next reading says the same until a new list comes.
		return v1.AdAudienceState_AD_AUDIENCE_STATE_FAILED, nil
	}
	state := processing
	switch {
	case !newest.ready():
	case newest.Matched != nil && *newest.Matched == 0:
		state = v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL
	default:
		state = v1.AdAudienceState_AD_AUDIENCE_STATE_READY
	}
	for list, source := range attached {
		if list == newest.ID || list == kept.ID {
			continue
		}
		relation := segmentPath(id) + "/relations/" + strconv.FormatInt(source, 10)
		answer, err := a.call(ctx, http.MethodDelete, relation, nil, nil, nil, http.StatusNotFound, http.StatusBadRequest)
		if answer.Status == http.StatusBadRequest {
			// The owner made the audience ask for more sources than would be left.
			err = errInUse
		}
		if err != nil {
			return processing, err
		}
	}
	delete(lists, newest.ID)
	delete(lists, kept.ID)
	return state, a.deleteLists(ctx, lists)
}

// remove deletes the audience and then its lists. What is already gone is deleted. gone is whether the
// audience is, whatever became of the lists.
func (a *audience) remove(ctx context.Context, id int64) (gone bool, err error) {
	if id != 0 {
		answer, err := a.call(ctx, http.MethodDelete, segmentPath(id), nil, nil, nil, http.StatusNotFound, http.StatusConflict)
		if err != nil {
			return false, err
		}
		if answer.Status == http.StatusConflict {
			return false, errInUse
		}
	}
	return true, a.removeLists(ctx)
}

// removeLists deletes every list of the audience, one that an earlier call left behind included.
func (a *audience) removeLists(ctx context.Context) error {
	lists, err := a.lists(ctx)
	if err != nil {
		return err
	}
	return a.deleteLists(ctx, lists)
}

// deleteLists deletes lists. One that a look-alike audience is built from stays, and the others go all the
// same.
func (a *audience) deleteLists(ctx context.Context, lists map[int64]usersList) error {
	inUse := false
	for id, list := range lists {
		if list.gone() {
			continue
		}
		answer, err := a.call(ctx, http.MethodDelete, listPath(id), nil, nil, nil, http.StatusNotFound, http.StatusConflict)
		if err != nil {
			return err
		}
		inUse = inUse || answer.Status == http.StatusConflict
	}
	if inUse {
		return errInUse
	}
	return nil
}

// find is the audience of this name that a call without an answer made, 0 when there is none. One that holds
// no list of the adapter's is the owner's.
func (a *audience) find(ctx context.Context) (int64, error) {
	var page struct {
		Items []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"items" exchange:"required"`
	}
	query := pageAt(0)
	query.Set("_name", a.name)
	if _, err := a.call(ctx, http.MethodGet, segmentsPath, query, nil, &page); err != nil || len(page.Items) == 0 {
		return 0, err
	}
	lists, err := a.lists(ctx)
	if err != nil {
		return 0, err
	}
	for _, segment := range page.Items {
		if segment.Name != a.name {
			continue
		}
		sources, _, err := a.sources(ctx, segment.ID)
		if err != nil {
			return 0, err
		}
		for _, source := range sources {
			if _, ours := lists[source.Params.SourceID]; ours && source.Type == usersListSource {
				return segment.ID, nil
			}
		}
	}
	return 0, nil
}

func (a *audience) sources(ctx context.Context, id int64) (sources []source, found bool, err error) {
	if id == 0 {
		return nil, false, nil
	}
	for {
		var page struct {
			Items []source `json:"items" exchange:"required"`
		}
		query := pageAt(len(sources))
		query.Set("fields", "id,object_type,params")
		answer, err := a.call(ctx, http.MethodGet, segmentPath(id)+"/relations", query, nil, &page, http.StatusNotFound)
		if err != nil || answer.Status == http.StatusNotFound {
			return nil, false, err
		}
		// VK Ads documents no pages of sources, and one that takes no offset answers the same again.
		repeated := len(sources) != 0 && len(page.Items) != 0 && page.Items[0].ID == sources[0].ID
		if !repeated {
			sources = append(sources, page.Items...)
		}
		if repeated || len(page.Items) != pageSize {
			return sources, true, nil
		}
	}
}

// lists are the lists of this audience by their ID, with those VK Ads is deleting. The adapter names each after
// the audience, so that one whose upload was cut short is found too.
func (a *audience) lists(ctx context.Context) (map[int64]usersList, error) {
	lists := map[int64]usersList{}
	for offset := 0; ; offset += pageSize {
		var page struct {
			Items []usersList `json:"items" exchange:"required"`
		}
		if _, err := a.call(ctx, http.MethodGet, listsPath, pageAt(offset), nil, &page); err != nil {
			return nil, err
		}
		for _, list := range page.Items {
			if a.owns(list) {
				lists[list.ID] = list
			}
		}
		if len(page.Items) != pageSize {
			return lists, nil
		}
	}
}

func (a *audience) addList(ctx context.Context, lists map[int64]usersList, id int64) error {
	var list usersList
	answer, err := a.call(ctx, http.MethodGet, listPath(id), nil, nil, &list, http.StatusNotFound, http.StatusForbidden)
	if err == nil && answer.Status == http.StatusOK && list.ID == id && a.owns(list) {
		lists[id] = list
	}
	return err
}

// listMark sets the lists of the adapter apart from those the owner names after the same audience.
const listMark = " #sync-"

var listTime = regexp.MustCompile("^[0-9]{10}$")

// listName is the name of a new list: the audience's own, the mark and the second it was made.
func (a *audience) listName() string {
	return a.name + listMark + strconv.FormatInt(time.Now().Unix(), 10)
}

func (a *audience) owns(list usersList) bool {
	made, ours := strings.CutPrefix(list.Name, a.name+listMark)
	return ours && listTime.MatchString(made)
}

// upload makes a list of people, 0 when VK Ads finds it too short.
func (a *audience) upload(ctx context.Context, people *peoplefile.File) (int64, error) {
	form, err := people.Form(peoplefile.Field{Name: "name", Value: a.listName()}, peoplefile.Field{Name: "type", Value: "human"})
	if err != nil {
		return 0, err
	}
	var made uploaded
	answer, err := a.call(ctx, http.MethodPost, listsPath, nil, form, &made, http.StatusBadRequest)
	refused := answer.Status == http.StatusBadRequest
	if refused {
		// The text of a refusal can repeat the request, so only its codes are read. A body that cannot be
		// read leaves none.
		_ = json.Unmarshal(answer.Body, &made)
	}
	switch {
	case err != nil:
		return 0, err
	case made.ID > 0:
		return made.ID, nil
	case refused && made.tooShort():
		return 0, nil
	case refused:
		return 0, &refusal{answer.Issue}
	}
	return 0, errResponse
}

func (a *audience) create(ctx context.Context, list int64) (int64, error) {
	body := map[string]any{"name": a.name, "pass_condition": 1, "relations": []source{sourceOf(list)}}
	var made struct {
		ID int64 `json:"id"`
	}
	if _, err := a.call(ctx, http.MethodPost, segmentsPath, nil, body, &made); err != nil {
		return 0, err
	}
	if made.ID <= 0 {
		return 0, errResponse
	}
	return made.ID, nil
}

func (a *audience) attach(ctx context.Context, id, list int64) error {
	body := map[string]any{"items": []source{sourceOf(list)}}
	_, err := a.call(ctx, http.MethodPost, segmentPath(id)+"/relations", nil, body, nil)
	return err
}

// discard deletes a list that no audience took, also after the deadline of its request. When it fails, a
// reading after the next replacement finds the list by its name, or the deletion of the audience does.
func (a *audience) discard(ctx context.Context, list int64) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
	defer cancel()
	_, _ = a.call(ctx, http.MethodDelete, listPath(list), nil, nil, nil)
}

// call sends one request, with a form of the people as it is and anything else as JSON. An answer that is
// neither a success nor one of expected is a refusal.
func (a *audience) call(ctx context.Context, method, path string, query url.Values, body, output any, expected ...int) (exchange.Answer, error) {
	request := a.service.Request(ctx).SetAuthToken(a.token).SetQueryParamsFromValues(query)
	switch form := body.(type) {
	case nil:
	case *peoplefile.Form:
		request.SetBody(form.Content).SetContentLength(form.Length).SetContentType(form.ContentType)
	default:
		request.SetBody(body)
	}
	answer, err := a.service.Do(request, method, baseURL+path+".json", output)
	if err == nil && answer.Issue != nil && !slices.Contains(expected, answer.Status) {
		err = &refusal{answer.Issue}
	}
	return answer, err
}

func pageAt(offset int) url.Values {
	return url.Values{"limit": {strconv.Itoa(pageSize)}, "offset": {strconv.Itoa(offset)}}
}

func segmentPath(id int64) string { return segmentsPath + "/" + strconv.FormatInt(id, 10) }

func listPath(id int64) string { return listsPath + "/" + strconv.FormatInt(id, 10) }
