package googleads

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const (
	// minimumMembers is the shortest list Google shows ads to.
	minimumMembers = 100
	// membership is 540 days, the longest Google keeps a member without a new upload.
	membership = "46656000s"
	// clockMargin is taken off the time the members before are removed by, so that none of those just added
	// is among them.
	clockMargin = time.Minute
	// A reading has 30 seconds: it asks about no more requests than these, and starts no new question
	// after statusBudget.
	maxStatusReads = 50
	statusBudget   = 15 * time.Second
	discardTimeout = 15 * time.Second
	// maxPages of 1000 lists are more than an account has.
	maxPages = 100

	processing = v1.AdAudienceState_AD_AUDIENCE_STATE_PROCESSING
	ready      = v1.AdAudienceState_AD_AUDIENCE_STATE_READY
	tooSmall   = v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL
	failed     = v1.AdAudienceState_AD_AUDIENCE_STATE_FAILED
	missing    = v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING
)

type userList struct {
	ID          json.Number `json:"id" exchange:"required"`
	DisplayName string      `json:"displayName"`
	ReadOnly    bool        `json:"readOnly"`
	Status      string      `json:"membershipStatus"`
	Size        struct {
		Search  json.Number `json:"searchNetworkMembersCount"`
		Display json.Number `json:"displayNetworkMembersCount"`
		YouTube json.Number `json:"youtubeMembersCount"`
		Gmail   json.Number `json:"gmailMembersCount"`
	} `json:"sizeInfo"`
}

// state is what a list is when no replacement of it is under way.
func (l userList) state() v1.AdAudienceState {
	if l.Status == "CLOSED" {
		return failed
	}
	largest := int64(0)
	for _, count := range []json.Number{l.Size.Search, l.Size.Display, l.Size.YouTube, l.Size.Gmail} {
		if people, err := count.Int64(); err == nil {
			largest = max(largest, people)
		}
	}
	// Google counts the members of a list some time after they are added, so a size of 0 says nothing.
	if largest > 0 && largest < minimumMembers {
		return tooSmall
	}
	return ready
}

type userLists struct {
	Lists []userList `json:"userLists"`
	Next  string     `json:"nextPageToken"`
}

func (s *session) lists() string { return accountName(s.customer) + "/userLists" }

// aboutList is a failure of a call about one list. Google may forbid what does not exist, so a list that is
// forbidden is gone when the lists of the account can be listed and it is not among them.
func (s *session) aboutList(ctx context.Context, id string, failure error) error {
	if !errors.Is(failure, permissionDenied) {
		return failure
	}
	found, err := s.search(ctx, url.Values{}, func(l userList) bool { return l.ID.String() == id })
	if err != nil || found != "" {
		return failure
	}
	return errMissing
}

func (s *session) get(ctx context.Context, id string) (userList, error) {
	var list userList
	err := s.call(ctx, http.MethodGet, s.lists()+"/"+id, nil, nil, &list)
	return list, s.aboutList(ctx, id, err)
}

var quoted = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// find is the list of this name that a call without an answer made, empty when there is none.
func (s *session) find(ctx context.Context, name string) (string, error) {
	query := url.Values{"filter": {`display_name = "` + quoted.Replace(name) + `"`}}
	return s.search(ctx, query, func(l userList) bool { return l.DisplayName == name && !l.ReadOnly })
}

// search is the ID of the first list of query that matches, empty when none does.
func (s *session) search(ctx context.Context, query url.Values, matches func(userList) bool) (string, error) {
	query.Set("pageSize", "1000")
	for range maxPages {
		var page userLists
		if err := s.call(ctx, http.MethodGet, s.lists(), query, nil, &page); err != nil {
			return "", err
		}
		if at := slices.IndexFunc(page.Lists, matches); at >= 0 {
			if id := page.Lists[at].ID.String(); listID.MatchString(id) {
				return id, nil
			}
			return "", errResponse
		}
		if page.Next == "" {
			return "", nil
		}
		query.Set("pageToken", page.Next)
	}
	return "", errResponse
}

func (s *session) create(ctx context.Context, name string) (string, error) {
	body := map[string]any{
		"displayName": name, "description": "Kept in step with a list of people.", "membershipDuration": membership,
		"ingestedUserListInfo": map[string]any{
			"uploadKeyTypes": []string{"CONTACT_ID"},
			"contactIdInfo":  map[string]any{"dataSourceType": "DATA_SOURCE_TYPE_FIRST_PARTY"},
		},
	}
	var made userList
	if err := s.call(ctx, http.MethodPost, s.lists(), nil, body, &made); err != nil {
		return "", err
	}
	if !listID.MatchString(made.ID.String()) {
		return "", errResponse
	}
	return made.ID.String(), nil
}

// delete deletes a list. One that is gone is deleted.
func (s *session) delete(ctx context.Context, id string) error {
	var none struct{}
	err := s.aboutList(ctx, id, s.call(ctx, http.MethodDelete, s.lists()+"/"+id, nil, nil, &none))
	if errors.Is(err, errMissing) {
		return nil
	}
	return err
}

// discard deletes a list that was made and not filled, also after the deadline of its request. When it
// fails, the next replacement finds the list by its name.
func (s *session) discard(ctx context.Context, id string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
	defer cancel()
	_ = s.delete(ctx, id)
}

type destinationAccount struct {
	Type string `json:"accountType"`
	ID   string `json:"accountId"`
}

type destination struct {
	Operating destinationAccount  `json:"operatingAccount"`
	Login     *destinationAccount `json:"loginAccount,omitempty"`
	List      string              `json:"productDestinationId"`
}

func (s *session) destinations(list string) []destination {
	to := destination{Operating: destinationAccount{Type: "GOOGLE_ADS", ID: s.customer}, List: list}
	if s.manager != "" {
		to.Login = &destinationAccount{Type: "GOOGLE_ADS", ID: s.manager}
	}
	return []destination{to}
}

type consent struct {
	UserData        string `json:"adUserData"`
	Personalization string `json:"adPersonalization"`
}

type terms struct {
	CustomerMatch string `json:"customerMatchTermsOfServiceStatus"`
}

type ingestion struct {
	Destinations []destination    `json:"destinations"`
	Members      []audienceMember `json:"audienceMembers"`
	Consent      *consent         `json:"consent,omitempty"`
	Encoding     string           `json:"encoding"`
	Terms        terms            `json:"termsOfService"`
}

// request sends a change of the members of a list, which Google carries out later under the ID it answers.
func (s *session) request(ctx context.Context, method string, body any) (string, error) {
	var answer struct {
		ID string `json:"requestId"`
	}
	if err := s.call(ctx, http.MethodPost, "audienceMembers:"+method, nil, body, &answer); err != nil {
		return "", err
	}
	if !requestID.MatchString(answer.ID) {
		return "", errResponse
	}
	return answer.ID, nil
}

// ingest adds the people to the list, and answers the ID of each request.
func (s *session) ingest(ctx context.Context, list string, people *crowd) ([]string, error) {
	body := ingestion{Destinations: s.destinations(list), Encoding: "HEX", Terms: terms{CustomerMatch: "ACCEPTED"}}
	if s.consent {
		body.Consent = &consent{UserData: "CONSENT_GRANTED", Personalization: "CONSENT_GRANTED"}
	}
	requests := []string{}
	err := people.send(func(batch []person) error {
		body.Members = membersOf(batch)
		id, err := s.request(ctx, "ingest", body)
		requests = append(requests, id)
		return err
	})
	return requests, s.aboutList(ctx, list, err)
}

// removeAll removes the members of the list that were last added before the given time.
func (s *session) removeAll(ctx context.Context, list string, before time.Time) (string, error) {
	id, err := s.request(ctx, "removeAll", map[string]any{
		"destinations": s.destinations(list), "removeAsOfTime": before.Format(time.RFC3339Nano),
	})
	return id, s.aboutList(ctx, list, err)
}

func (a *Adapter) ReplaceAdAudience(ctx context.Context, target *v1.AdAudienceTarget, members integrations.AdAudienceList) (*v1.ReplaceAdAudienceResponse, error) {
	external := target.GetExternalId()
	people, err := readCrowd(members)
	if errors.Is(err, errTooLong) {
		return &v1.ReplaceAdAudienceResponse{ExternalId: external, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	if err != nil {
		return nil, err
	}
	held, ok := accountOf(target.GetAccount().GetCredentials().GetValues(), target.GetAccount().GetId())
	if !ok {
		return &v1.ReplaceAdAudienceResponse{ExternalId: external, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	open, err := a.open(ctx, held, scope)
	response := &v1.ReplaceAdAudienceResponse{ExternalId: external}
	switch {
	case err != nil:
	case open.now.IsZero():
		// Without Google's time nothing could be removed later.
		err = unavailable
	default:
		response, err = open.replace(ctx, external, target.GetName(), people)
	}
	issue, err := issueIn(err)
	if err != nil {
		return nil, err
	}
	response.Issue = issue
	return response, nil
}

// replace adds the people of the list and leaves the removal of the others to the readings, once Google has
// taken these in. Its response is never nil, and stands beside an error too.
func (s *session) replace(ctx context.Context, external, name string, people *crowd) (*v1.ReplaceAdAudienceResponse, error) {
	response := &v1.ReplaceAdAudienceResponse{ExternalId: external}
	gone := &v1.ReplaceAdAudienceResponse{ExternalId: external, State: missing}
	id := external
	switch {
	case external == "":
		var err error
		if id, err = s.find(ctx, name); err != nil {
			return response, err
		}
	case !listID.MatchString(external):
		return gone, nil
	}
	if people.count < minimumMembers {
		return s.shrink(ctx, external, id)
	}
	made := false
	if external != "" {
		if _, err := s.get(ctx, id); errors.Is(err, errMissing) {
			return gone, nil
		} else if err != nil {
			return response, err
		}
	} else if id == "" {
		var err error
		if id, err = s.create(ctx, name); err != nil {
			return response, err
		}
		made = true
	}
	since := s.now.Add(-clockMargin)
	requests, err := s.ingest(ctx, id, people)
	switch {
	case err == nil:
	case made && errors.Is(err, errMissing):
		// A list that was just made may not be there yet: it is kept for the next replacement.
		response.ExternalId = id
		return response, unavailable
	case made:
		s.discard(ctx, id)
		return response, err
	case errors.Is(err, errMissing):
		return gone, nil
	default:
		// The members before stay, and those already added beside them.
		response.ExternalId = id
		return response, err
	}
	return &v1.ReplaceAdAudienceResponse{
		ExternalId: id, State: processing, MembersSent: people.count,
		Progress: progress{Version: progressVersion, List: id, Since: since, Step: stepIngest, Requests: requests}.encode(),
	}, nil
}

// shrink rids the account of the list id, when there is one, since the list to send is too short for ads.
// One that cannot be deleted is emptied instead, or the people who left would stay in it.
func (s *session) shrink(ctx context.Context, external, id string) (*v1.ReplaceAdAudienceResponse, error) {
	gone := &v1.ReplaceAdAudienceResponse{State: tooSmall}
	if id == "" {
		return gone, nil
	}
	kept := s.delete(ctx, id)
	if kept == nil {
		return gone, nil
	}
	response := &v1.ReplaceAdAudienceResponse{ExternalId: id}
	if !errors.Is(kept, setupRequired) {
		return response, kept
	}
	request, err := s.removeAll(ctx, id, s.now)
	switch {
	case errors.Is(err, errMissing):
		return gone, nil
	case err != nil:
		// The people stay. The next replacement tries again.
		return response, kept
	}
	// The readings see the removal through, and then say that the list is too short.
	response.State = processing
	response.Progress = progress{Version: progressVersion, List: id, Since: s.now, Step: stepEmpty, Requests: []string{request}}.encode()
	return response, kept
}

// status is how far Google is with a request, and whether it names a missing or denied consent among its
// errors. One Google no longer knows has failed: nothing tells that it did not.
func (s *session) status(ctx context.Context, request string) (string, bool, error) {
	var answer struct {
		Destinations []struct {
			Status string `json:"requestStatus"`
			Errors struct {
				Counts []struct {
					Reason string `json:"reason"`
				} `json:"errorCounts"`
			} `json:"errorInfo"`
		} `json:"requestStatusPerDestination"`
	}
	err := s.call(ctx, http.MethodGet, "requestStatus:retrieve", url.Values{"requestId": {request}}, nil, &answer)
	if errors.Is(err, errMissing) {
		return "FAILED", false, nil
	}
	if err != nil || len(answer.Destinations) == 0 {
		return "", false, err
	}
	// Each request has one destination.
	consent := false
	for _, count := range answer.Destinations[0].Errors.Counts {
		consent = consent || strings.HasSuffix(count.Reason, "NO_CONSENT") || strings.HasSuffix(count.Reason, "DENIED_CONSENT")
	}
	return answer.Destinations[0].Status, consent, nil
}

// advance takes a replacement as far as Google allows now, and answers what is still under way, nil when
// nothing is. It answers a state beside an error too.
func (s *session) advance(ctx context.Context, under *progress) (v1.AdAudienceState, *progress, error) {
	switch under.Step {
	case stepRemove:
		return s.finish(ctx, under)
	case stepEmpty:
		return s.emptied(ctx, under)
	}
	start := time.Now()
	for asked := 0; len(under.Requests) > 0; asked++ {
		if asked == maxStatusReads || time.Since(start) > statusBudget {
			return processing, under, nil
		}
		status, consent, err := s.status(ctx, under.Requests[0])
		switch {
		case err != nil:
			return processing, under, err
		// A partial success took in all but the records Google could not read, which it would not take the
		// next time either. To keep the members before because of them would keep the people who left.
		case status == "SUCCESS" || status == "PARTIAL_SUCCESS":
			under.Requests = under.Requests[1:]
		// To remove the members before now would empty the list.
		case status == "FAILED" && consent:
			return failed, nil, setupRequired
		case status == "FAILED":
			return failed, nil, nil
		default:
			return processing, under, nil
		}
	}
	request, err := s.removeAll(ctx, under.List, under.Since)
	switch {
	case errors.Is(err, errMissing):
		return missing, nil, nil
	case err != nil:
		// The answer may be lost. The next reading asks again with the same time, which removes no more.
		return processing, under, err
	}
	under.Step, under.Requests = stepRemove, []string{request}
	return processing, under, nil
}

// finish sees the removal of the members before through, and then says what the list is.
func (s *session) finish(ctx context.Context, under *progress) (v1.AdAudienceState, *progress, error) {
	status, _, err := s.status(ctx, under.Requests[0])
	switch {
	case err != nil:
		return processing, under, err
	case status == "FAILED" || status == "PARTIAL_SUCCESS":
		// Some who left the list may still be in it.
		return failed, nil, nil
	case status != "SUCCESS":
		return processing, under, nil
	}
	list, err := s.get(ctx, under.List)
	switch {
	case errors.Is(err, errMissing):
		return missing, nil, nil
	case err != nil:
		return processing, under, err
	}
	return list.state(), nil, nil
}

// emptied sees the removal of every member of a list that cannot be deleted through. The issue stands beside
// each answer: the list stays until someone removes what is built on it.
func (s *session) emptied(ctx context.Context, under *progress) (v1.AdAudienceState, *progress, error) {
	status, _, err := s.status(ctx, under.Requests[0])
	switch {
	case err != nil:
		return processing, under, err
	case status == "FAILED" || status == "PARTIAL_SUCCESS":
		return failed, nil, setupRequired
	case status != "SUCCESS":
		return processing, under, setupRequired
	}
	return tooSmall, nil, setupRequired
}

func (a *Adapter) ReadAdAudience(ctx context.Context, req *v1.ReadAdAudienceRequest) (*v1.ReadAdAudienceResponse, error) {
	// What is answered beside an issue keeps the progress: the caller stores the last one.
	response := &v1.ReadAdAudienceResponse{Progress: req.GetProgress()}
	held, ok := accountOf(req.GetAccount().GetCredentials().GetValues(), req.GetAccount().GetId())
	if !ok {
		response.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
		return response, nil
	}
	id := req.GetExternalId()
	if !listID.MatchString(id) {
		return &v1.ReadAdAudienceResponse{State: missing}, nil
	}
	var under *progress
	if req.GetProgress() != "" {
		read, ok := progressOf(req.GetProgress(), id)
		if !ok {
			// Nothing is removed on the word of a progress that cannot be read.
			return &v1.ReadAdAudienceResponse{State: failed}, nil
		}
		under = &read
	}
	open, err := a.open(ctx, held, scope)
	switch {
	case err != nil:
	case under != nil:
		var next *progress
		response.State, next, err = open.advance(ctx, under)
		response.Progress = ""
		if next != nil {
			response.Progress = next.encode()
		}
	default:
		var list userList
		list, err = open.get(ctx, id)
		if errors.Is(err, errMissing) {
			return &v1.ReadAdAudienceResponse{State: missing}, nil
		}
		if err == nil {
			response.State = list.state()
		}
	}
	if response.Issue, err = issueIn(err); err != nil {
		return nil, err
	}
	return response, nil
}

func (a *Adapter) DeleteAdAudience(ctx context.Context, req *v1.DeleteAdAudienceRequest) (*v1.DeleteAdAudienceResponse, error) {
	held, ok := accountOf(req.GetAccount().GetCredentials().GetValues(), req.GetAccount().GetId())
	if !ok {
		return &v1.DeleteAdAudienceResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	if !listID.MatchString(req.GetExternalId()) {
		return &v1.DeleteAdAudienceResponse{}, nil
	}
	open, err := a.open(ctx, held, scope)
	if err == nil {
		err = open.delete(ctx, req.GetExternalId())
	}
	issue, err := issueIn(err)
	if err != nil {
		return nil, err
	}
	return &v1.DeleteAdAudienceResponse{Issue: issue}, nil
}
