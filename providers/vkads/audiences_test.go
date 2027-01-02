package vkads_test

import (
	"context"
	"crypto/md5"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/vkads"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

const (
	unstated   = v1.AdAudienceState_AD_AUDIENCE_STATE_UNSPECIFIED
	ready      = v1.AdAudienceState_AD_AUDIENCE_STATE_READY
	processing = v1.AdAudienceState_AD_AUDIENCE_STATE_PROCESSING
	small      = v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL
	failed     = v1.AdAudienceState_AD_AUDIENCE_STATE_FAILED
	missing    = v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING

	audienceName = "Buyers fixture"
	// listName is the name of a list the adapter made for the audience.
	listName = audienceName + " #sync-1766739999"
	segments = "/api/v2/remarketing/segments"
	lists    = "/api/v3/remarketing/users_lists"
)

type storedList struct {
	name, status, kind string
	matched            int
	rows               [][]string
	// lookalike keeps the list from its deletion, and unlisted from the page of all lists.
	lookalike, unlisted bool
}

type storedSegment struct {
	name string
	// sources are the lists by the ID of their relation; 0 is a source of another kind.
	sources map[int]int
	used    bool
}

// remarketing is the part of VK Ads that keeps audiences.
type remarketing struct {
	t        *testing.T
	made     int
	lists    map[int]*storedList
	segments map[int]*storedSegment
	// unpaged ignores the offset of sources, which VK Ads does not document.
	unpaged bool
	// refusals answer a call by its method and path; a status of 0 is a lost connection. lost carries the
	// call out and loses the answer.
	refusals map[string]answer
	lost     map[string]bool
	calls    []string
	// before runs when a call comes in.
	before func(call string)
}

type answer struct {
	status int
	body   string
}

var numbers = regexp.MustCompile("/[0-9]+")

func (r *remarketing) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "ads.vk.ru" || req.Header.Get("Authorization") != "Bearer "+token || !strings.HasSuffix(req.URL.Path, ".json") {
		r.calls = append(r.calls, "unexpected "+req.Method+" "+req.URL.Host)
		assert.Fail(r.t, "an unexpected request", "%s %s", req.Method, req.URL)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	call := req.Method + " " + numbers.ReplaceAllString(strings.TrimSuffix(req.URL.Path, ".json"), "/N")
	r.calls = append(r.calls, call)
	if r.before != nil {
		r.before(call)
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	reply, refused := r.refusals[call]
	if !refused {
		reply = r.answer(req)
	}
	if reply.status == 0 || r.lost[call] {
		return nil, errors.New("connection reset")
	}
	return &http.Response{StatusCode: reply.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(reply.body)), Request: req}, nil
}

func (r *remarketing) next() int { r.made++; return r.made }

func (r *remarketing) answer(req *http.Request) answer {
	path, _ := strings.CutSuffix(req.URL.Path, ".json")
	ids := lo.Map(numbers.FindAllString(path, -1), func(number string, _ int) int {
		id, _ := strconv.Atoi(number[1:])
		return id
	})
	page := func(items []object) answer {
		limit, _ := strconv.Atoi(req.URL.Query().Get("limit"))
		offset, _ := strconv.Atoi(req.URL.Query().Get("offset"))
		return reply(http.StatusOK, object{"count": len(items), "items": items[min(offset, len(items)):min(offset+limit, len(items))]})
	}
	switch call := req.Method + " " + numbers.ReplaceAllString(path, "/N"); call {
	case "GET " + lists:
		items := lo.FilterMap(slices.Sorted(maps.Keys(r.lists)), func(id int, _ int) (object, bool) {
			if r.lists[id].unlisted {
				return nil, false
			}
			return r.describe(id), true
		})
		return page(items)
	case "GET " + lists + "/N":
		if r.lists[ids[0]] == nil {
			return answer{status: http.StatusNotFound}
		}
		return reply(http.StatusOK, r.describe(ids[0]))
	case "POST " + lists:
		id := r.next()
		r.lists[id] = r.received(req)
		return reply(http.StatusOK, r.describe(id))
	case "DELETE " + lists + "/N":
		list := r.lists[ids[0]]
		if list == nil {
			return answer{status: http.StatusNotFound}
		}
		used := list.lookalike
		for _, segment := range r.segments {
			used = used || slices.Contains(slices.Collect(maps.Values(segment.sources)), ids[0])
		}
		if used {
			return answer{status: http.StatusConflict}
		}
		delete(r.lists, ids[0])
		return answer{status: http.StatusNoContent}
	case "GET " + segments:
		items := lo.FilterMapToSlice(r.segments, func(id int, segment *storedSegment) (object, bool) {
			return object{"id": id, "name": segment.name}, segment.name == req.URL.Query().Get("_name")
		})
		return page(items)
	case "POST " + segments:
		var body struct {
			Name      string
			Condition int `json:"pass_condition"`
			Relations []relation
		}
		r.decode(req, &body)
		assert.Equal(r.t, 1, body.Condition)
		id := r.next()
		r.segments[id] = &storedSegment{name: body.Name, sources: map[int]int{}}
		r.add(id, body.Relations)
		return reply(http.StatusOK, object{"id": id, "name": body.Name})
	}
	if len(ids) == 0 {
		assert.Fail(r.t, "an unknown request", "%s %s", req.Method, req.URL.Path)
		return answer{status: http.StatusTeapot}
	}
	segment := r.segments[ids[0]]
	if segment == nil {
		return answer{status: http.StatusNotFound}
	}
	switch call := req.Method + " " + numbers.ReplaceAllString(path, "/N"); call {
	case "DELETE " + segments + "/N":
		if segment.used {
			return answer{status: http.StatusConflict}
		}
		delete(r.segments, ids[0])
		return answer{status: http.StatusNoContent}
	case "GET " + segments + "/N/relations":
		assert.Equal(r.t, "id,object_type,params", req.URL.Query().Get("fields"))
		items := []object{}
		for _, id := range slices.Sorted(maps.Keys(segment.sources)) {
			item := object{"id": id, "object_type": "remarketing_counter", "params": object{"goal_id": "buy", "type": "positive"}}
			if list := segment.sources[id]; list != 0 {
				item["object_type"], item["params"] = "remarketing_users_list", object{"source_id": list, "type": "positive"}
			}
			items = append(items, item)
		}
		if r.unpaged {
			return reply(http.StatusOK, object{"items": items})
		}
		return page(items)
	case "POST " + segments + "/N/relations":
		var body struct{ Items []relation }
		r.decode(req, &body)
		r.add(ids[0], body.Items)
		return reply(http.StatusOK, object{"items": list{}})
	case "DELETE " + segments + "/N/relations/N":
		if len(segment.sources) == 1 {
			return answer{status: http.StatusBadRequest}
		}
		delete(segment.sources, ids[1])
		return answer{status: http.StatusNoContent}
	}
	assert.Fail(r.t, "an unknown request", "%s %s", req.Method, req.URL.Path)
	return answer{status: http.StatusTeapot}
}

type relation struct {
	Type   string `json:"object_type"`
	Params struct {
		Source int `json:"source_id"`
		Type   string
	}
}

func (r *remarketing) add(segment int, relations []relation) {
	for _, relation := range relations {
		assert.Equal(r.t, "remarketing_users_list", relation.Type)
		assert.Equal(r.t, "positive", relation.Params.Type)
		assert.Contains(r.t, r.lists, relation.Params.Source)
		r.segments[segment].sources[r.next()] = relation.Params.Source
	}
}

func (r *remarketing) describe(id int) object {
	list := r.lists[id]
	return object{"id": id, "name": list.name, "status": list.status, "type": list.kind, "matched_ids_count": list.matched, "error": nil}
}

func (r *remarketing) decode(req *http.Request, body any) {
	assert.Equal(r.t, "application/json", req.Header.Get("Content-Type"))
	assert.NoError(r.t, json.NewDecoder(req.Body).Decode(body))
}

// uploaded are the rows of the one file of a form, and how long its body was.
func uploaded(req *http.Request) (rows [][]string, length int64, err error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, 0, err
	}
	req.Body = io.NopCloser(strings.NewReader(string(body)))
	file, _, err := req.FormFile("file")
	if err != nil {
		return nil, int64(len(body)), err
	}
	rows, err = csv.NewReader(file).ReadAll()
	return rows, int64(len(body)), err
}

// received is the list of an upload. It checks that the length of the body was announced.
func (r *remarketing) received(req *http.Request) *storedList {
	rows, length, err := uploaded(req)
	made := &storedList{name: req.FormValue("name"), kind: req.FormValue("type"), status: "receiving", rows: rows, matched: len(rows) - 1}
	assert.Equal(r.t, req.ContentLength, length)
	assert.NoError(r.t, err)
	return made
}

func reply(status int, value any) answer {
	return answer{status: status, body: jsontest.Of(value)}
}

// process makes every list ready.
func (r *remarketing) process() {
	for _, list := range r.lists {
		list.status = "ready"
	}
}

// segment is the audience of an ID, which stands.
func (r *remarketing) segment(t *testing.T, id string) *storedSegment {
	t.Helper()
	number, err := strconv.Atoi(id)
	require.NoError(t, err)
	require.Contains(t, r.segments, number)
	return r.segments[number]
}

// held are the lists the audience is made of, the oldest first. There are count of them.
func (r *remarketing) held(t *testing.T, id string, count int) []int {
	t.Helper()
	held := slices.Sorted(maps.Values(r.segment(t, id).sources))
	require.Len(t, held, count)
	return held
}

// standing are the lists that stand.
func (r *remarketing) standing() []int { return slices.Sorted(maps.Keys(r.lists)) }

func newRemarketing(t *testing.T) *remarketing {
	return &remarketing{t: t, made: 41, lists: map[int]*storedList{}, segments: map[int]*storedSegment{}, refusals: map[string]answer{}, lost: map[string]bool{}}
}

func eachAudience(t *testing.T, run func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			vk := newRemarketing(t)
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(vkads.New(&http.Client{Transport: vk})))
			var executor integrations.AdAudienceExecutor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, vk)
		})
	}
}

func crowd(count int) []*v1.AdAudienceMember {
	members := lo.Times(count, func(i int) *v1.AdAudienceMember {
		return &v1.AdAudienceMember{Email: fmt.Sprintf("person-%d@example.com", i)}
	})
	return members
}

func listOf(members ...*v1.AdAudienceMember) integrations.AdAudienceList {
	return func(yield func(*v1.AdAudienceMember, error) bool) {
		for _, member := range members {
			if !yield(member, nil) {
				return
			}
		}
	}
}

func replace(t *testing.T, executor integrations.AdAudienceExecutor, id string, members ...*v1.AdAudienceMember) *v1.ReplaceAdAudienceResponse {
	t.Helper()
	target := &v1.AdAudienceTarget{Account: account(token), ExternalId: id, Name: audienceName}
	response, err := executor.ReplaceAdAudience(t.Context(), target, listOf(members...))
	require.NoError(t, err)
	return response
}

func made(t *testing.T, executor integrations.AdAudienceExecutor, count int) string {
	t.Helper()
	response := replace(t, executor, "", crowd(count)...)
	require.NotEmpty(t, response.GetExternalId())
	replaced(t, response.GetExternalId(), count, response)
	return response.GetExternalId()
}

func read(t *testing.T, executor integrations.AdAudienceExecutor, id string) *v1.ReadAdAudienceResponse {
	t.Helper()
	response, err := executor.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{Account: account(token), ExternalId: id, Name: audienceName})
	require.NoError(t, err)
	return response
}

func remove(t *testing.T, executor integrations.AdAudienceExecutor, id string) v1.IssueKind {
	t.Helper()
	response, err := executor.DeleteAdAudience(t.Context(), &v1.DeleteAdAudienceRequest{Account: account(token), ExternalId: id, Name: audienceName})
	require.NoError(t, err)
	return response.GetIssue().GetKind()
}

// replaced asserts that a list of count people took the place of the one before in the audience.
func replaced(t *testing.T, id string, count int, got *v1.ReplaceAdAudienceResponse) {
	t.Helper()
	answered(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, State: processing, MembersSent: int64(count)}, got)
}

// answered asserts the whole answer to a replacement.
func answered(t *testing.T, want, got *v1.ReplaceAdAudienceResponse) {
	t.Helper()
	assert.Empty(t, cmp.Diff(want, got, protocmp.Transform()))
}

// reads asserts what a reading of the audience says, and what it finds wrong beside.
func reads(t *testing.T, executor integrations.AdAudienceExecutor, id string, state v1.AdAudienceState, kind v1.IssueKind) {
	t.Helper()
	assert.Empty(t, cmp.Diff(&v1.ReadAdAudienceResponse{State: state, Issue: issueOf(kind)}, read(t, executor, id), protocmp.Transform()))
}

func hashed(value string) string {
	sum := md5.Sum([]byte(value))
	return hex.EncodeToString(sum[:])
}

func TestAListBecomesAnAudienceOfHashes(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		members := append(crowd(100),
			&v1.AdAudienceMember{Email: " Ann@Example.com ", Phone: "+14155550100"}, &v1.AdAudienceMember{Phone: "+14155550101"},
			&v1.AdAudienceMember{Email: "no address", Phone: "12"})
		response := replace(t, executor, "", members...)
		id := response.GetExternalId()
		replaced(t, id, 102, response)
		stored := vk.lists[vk.held(t, id, 1)[0]]
		assert.Equal(t, "human", stored.kind)
		assert.Regexp(t, "^"+audienceName+" #sync-[0-9]{10}$", stored.name)
		assert.Equal(t, audienceName, vk.segment(t, id).name)
		want := [][]string{{"email", "phone"}}
		want = append(want, lo.Times(100, func(i int) []string {
			return []string{hashed(fmt.Sprintf("person-%d@example.com", i)), ""}
		})...)
		want = append(want, []string{hashed("ann@example.com"), hashed("14155550100")}, []string{"", hashed("14155550101")})
		assert.Equal(t, want, stored.rows)

		// VK Ads has not processed it yet.
		reads(t, executor, id, processing, unspecified)
		vk.process()
		reads(t, executor, id, ready, unspecified)
		// Nobody was recognized.
		stored.matched = 0
		reads(t, executor, id, small, unspecified)
	})
}

func TestTheListBeforeStaysUntilTheNewOneIsProcessed(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 120)
		vk.process()
		first := vk.held(t, id, 1)[0]

		// The owner's own: a list, and sources of the same audience.
		vk.lists[900] = &storedList{name: audienceName, status: "ready"}
		for i, suffix := range []string{" #mine", " #2", " #1766739999", " #sync-2"} {
			vk.lists[910+i] = &storedList{name: audienceName + suffix, status: "ready"}
		}
		vk.lists[914] = &storedList{name: "1766739999", status: "ready"}
		segment := vk.segment(t, id)
		segment.sources[902], segment.sources[903] = 900, 0

		replaced(t, id, 110, replace(t, executor, id, crowd(110)...))
		reads(t, executor, id, processing, unspecified)
		assert.Contains(t, vk.held(t, id, 4), first)
		// A third list supersedes the second, which was never ready.
		replaced(t, id, 105, replace(t, executor, id, crowd(105)...))
		third := vk.made - 1
		reads(t, executor, id, processing, unspecified)
		assert.Equal(t, []int{0, first, third, 900}, vk.held(t, id, 4))
		vk.process()
		reads(t, executor, id, ready, unspecified)
		assert.Equal(t, []int{0, third, 900}, vk.held(t, id, 3))
		assert.Equal(t, []int{third, 900, 910, 911, 912, 913, 914}, vk.standing())
		assert.Len(t, vk.lists[third].rows, 106)
	})
}

// A list that no audience took, made after the one before, does not put it out of the audience.
func TestAListLeftBehindIsNotTheOneBefore(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 120)
		first := vk.held(t, id, 1)[0]
		vk.lists[vk.next()] = &storedList{name: listName}
		vk.process()
		replaced(t, id, 110, replace(t, executor, id, crowd(110)...))
		reads(t, executor, id, processing, unspecified)
		held := vk.held(t, id, 2)
		assert.Equal(t, first, held[0])
		assert.Equal(t, held, vk.standing())
	})
}

func TestNobodyStaysInAnAudienceTheListIsTooShortFor(t *testing.T) {
	tooSmall := &v1.ReplaceAdAudienceResponse{State: small}
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		answered(t, tooSmall, replace(t, executor, "", crowd(99)...))
		// There is no audience to delete, and the people were not sent.
		assert.Equal(t, []string{"GET " + segments, "GET " + lists}, vk.calls)

		id := made(t, executor, 100)
		vk.segment(t, id).used = true
		answered(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: issueOf(setup)}, replace(t, executor, id, crowd(10)...))
		vk.segment(t, id).used = false
		answered(t, tooSmall, replace(t, executor, id, crowd(10)...))
		assert.Empty(t, vk.segments)
		assert.Empty(t, vk.lists)

		// VK Ads may ask for more people than its help says.
		id = made(t, executor, 150)
		vk.refusals["POST "+lists] = answer{http.StatusBadRequest, `{"error":{"fields":{"file":[{"code":"not_enough_ids"}]}}}`}
		answered(t, tooSmall, replace(t, executor, id, crowd(150)...))
		assert.Empty(t, vk.segments)
		assert.Empty(t, vk.lists)
		vk.refusals["POST "+lists] = answer{http.StatusBadRequest, `{"error":{"fields":{"file":[{"code":"invalid_csv_header"}]}}}`}
		answered(t, &v1.ReplaceAdAudienceResponse{Issue: issueOf(rejected)}, replace(t, executor, "", crowd(150)...))
	})
}

func TestAListNoAudienceTookIsDeleted(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		vk.refusals["POST "+segments] = answer{status: http.StatusTooManyRequests}
		answered(t, &v1.ReplaceAdAudienceResponse{Issue: issueOf(throttled)}, replace(t, executor, "", crowd(100)...))
		assert.Contains(t, vk.calls, "POST "+lists)
		assert.Empty(t, vk.lists)
		delete(vk.refusals, "POST "+segments)
		id := made(t, executor, 100)
		vk.process()

		attach, discard := "POST "+segments+"/N/relations", "DELETE "+lists+"/N"
		refused := &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: issueOf(down)}
		vk.refusals[attach], vk.refusals[discard] = answer{status: http.StatusInternalServerError}, answer{}
		answered(t, refused, replace(t, executor, id, crowd(100)...))
		assert.Len(t, vk.lists, 2)
		// VK does not say what it answers for a list still in processing, so the caller comes back.
		vk.refusals[attach] = answer{status: http.StatusBadRequest}
		delete(vk.refusals, discard)
		answered(t, refused, replace(t, executor, id, crowd(100)...))
		assert.Len(t, vk.lists, 2)
		// The list left behind goes once another has taken its place.
		clear(vk.refusals)
		vk.process()
		// The newest list is in no audience.
		reads(t, executor, id, failed, unspecified)
		replaced(t, id, 100, replace(t, executor, id, crowd(100)...))
		vk.process()
		reads(t, executor, id, ready, unspecified)
		assert.Equal(t, vk.held(t, id, 1), vk.standing())
	})
}

func TestAMakingWhoseAnswerWasLostIsTakenUp(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		vk.lost["POST "+segments] = true
		answered(t, &v1.ReplaceAdAudienceResponse{Issue: issueOf(down)}, replace(t, executor, "", crowd(100)...))
		assert.Len(t, vk.segments, 1)
		clear(vk.lost)
		id := made(t, executor, 130)
		assert.Len(t, vk.segments, 1)
		vk.process()
		reads(t, executor, id, ready, unspecified)
		assert.Equal(t, vk.held(t, id, 1), vk.standing())
	})
}

func TestAnAudienceDeletedAtVKTakesItsListsAlong(t *testing.T) {
	t.Run("a reading", func(t *testing.T) {
		eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
			id := made(t, executor, 100)
			clear(vk.segments)
			reads(t, executor, id, missing, unspecified)
			assert.Empty(t, vk.lists)
		})
	})
	t.Run("a replacement", func(t *testing.T) {
		eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
			id := made(t, executor, 100)
			clear(vk.segments)
			before := vk.made
			answered(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, State: missing}, replace(t, executor, id, crowd(100)...))
			assert.Empty(t, vk.lists)
			assert.Equal(t, before, vk.made)
		})
	})
	for _, id := range []string{"not-an-id", "-1", "0", "99999999999999999999"} {
		t.Run("an ID of nothing: "+id, func(t *testing.T) {
			eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
				reads(t, executor, id, missing, unspecified)
				// No audience is asked for.
				assert.Equal(t, []string{"GET " + lists}, vk.calls)
			})
		})
	}
	t.Run("its list was taken out", func(t *testing.T) {
		eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
			id := made(t, executor, 100)
			vk.segment(t, id).sources = map[int]int{500: 0}
			reads(t, executor, id, failed, unspecified)
		})
	})
}

func TestADeletionLeavesNoList(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		vk.segment(t, id).used = true
		assert.Equal(t, setup, remove(t, executor, id))
		assert.Len(t, vk.lists, 1)
		vk.segment(t, id).used = false
		vk.process()
		replaced(t, id, 100, replace(t, executor, id, crowd(100)...))
		// A look-alike audience is built from the first list.
		first := vk.held(t, id, 2)[0]
		vk.lists[first].lookalike = true
		assert.Equal(t, setup, remove(t, executor, id))
		assert.Empty(t, vk.segments)
		assert.Equal(t, []int{first}, vk.standing())
		vk.lists[first].lookalike = false
		assert.Equal(t, unspecified, remove(t, executor, id))
		assert.Empty(t, vk.lists)
		// A second deletion finds nothing to delete.
		assert.Equal(t, unspecified, remove(t, executor, id))
	})
}

func TestAListThatVKDeletesIsNotDeletedAgain(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		vk.lists[vk.held(t, id, 1)[0]].status = "deleting"
		vk.calls = nil
		assert.Equal(t, unspecified, remove(t, executor, id))
		assert.Equal(t, []string{"DELETE " + segments + "/N", "GET " + lists}, vk.calls)
	})
}

func TestAListThatALookalikeHoldsIsNamed(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		first := vk.held(t, id, 1)[0]
		replaced(t, id, 100, replace(t, executor, id, crowd(100)...))
		vk.process()
		vk.lists[first].lookalike = true
		reads(t, executor, id, ready, setup)
		assert.NotContains(t, vk.held(t, id, 1), first)
		// It does not hide that the next list is still processed.
		replaced(t, id, 100, replace(t, executor, id, crowd(100)...))
		reads(t, executor, id, processing, setup)
	})
}

func TestAListThatIsNotListedYetIsTheNewest(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		vk.process()
		replaced(t, id, 100, replace(t, executor, id, crowd(100)...))
		vk.lists[vk.held(t, id, 2)[1]].unlisted = true
		reads(t, executor, id, processing, unspecified)
		vk.held(t, id, 2)
	})
}

func TestEveryPageOfListsIsRead(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		for id := range 120 {
			vk.lists[-id-1] = &storedList{name: "Another", status: "ready"}
		}
		id := made(t, executor, 100)
		assert.Len(t, vk.lists, 121)
		assert.Equal(t, unspecified, remove(t, executor, id))
		assert.Len(t, vk.lists, 120)
		for _, stored := range vk.lists {
			assert.Equal(t, "Another", stored.name)
		}
	})
}

func TestARefusalOfAnAudienceIsNamed(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		want   v1.IssueKind
	}{
		"no answer": {0, down}, "401": {http.StatusUnauthorized, invalid}, "403": {http.StatusForbidden, denied},
		"429": {http.StatusTooManyRequests, throttled}, "500": {http.StatusInternalServerError, down},
	} {
		t.Run(name, func(t *testing.T) {
			eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
				id := made(t, executor, 100)
				vk.refusals = map[string]answer{"POST " + lists: {status: tc.status}}
				answered(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: issueOf(tc.want)}, replace(t, executor, id, crowd(100)...))
				vk.refusals = map[string]answer{"GET " + segments + "/N/relations": {status: tc.status}}
				reads(t, executor, id, unstated, tc.want)
				vk.refusals = map[string]answer{"GET " + lists: {status: tc.status}}
				reads(t, executor, id, unstated, tc.want)
				vk.refusals = map[string]answer{"DELETE " + segments + "/N": {status: tc.status}}
				assert.Equal(t, tc.want, remove(t, executor, id))
			})
		})
	}
}

func TestACallPastItsDeadlineHasNoAnswer(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		ended, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := executor.ReadAdAudience(ended, &v1.ReadAdAudienceRequest{Account: account(token), ExternalId: "1", Name: audienceName})
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, vk.calls)
	})
}

// A page of records that lacks its list would read as the end of them.
func TestAnAnswerWithoutItsListIsNoEnd(t *testing.T) {
	for name, body := range map[string]string{"missing": `{}`, "null": `{"items":null}`} {
		t.Run(name, func(t *testing.T) {
			eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
				id := made(t, executor, 100)
				vk.process()
				for _, call := range []string{"GET " + lists, "GET " + segments + "/N/relations"} {
					vk.refusals = map[string]answer{call: {http.StatusOK, body}}
					reads(t, executor, id, unstated, down)
				}
				before := vk.made
				vk.refusals = map[string]answer{"GET " + segments: {http.StatusOK, body}}
				answered(t, &v1.ReplaceAdAudienceResponse{Issue: issueOf(down)}, replace(t, executor, "", crowd(100)...))
				assert.Equal(t, before, vk.made)
				assert.Equal(t, vk.held(t, id, 1), vk.standing())
			})
		})
	}
}

func TestTheListBeforeIsNoSuccessWhenTheNewestIsGone(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		vk.process()
		replaced(t, id, 100, replace(t, executor, id, crowd(100)...))
		newest := vk.held(t, id, 2)[1]
		for _, status := range []string{"pending_delete", "deleting", "deleted", "deleted_to_notify"} {
			t.Run(status, func(t *testing.T) {
				vk.lists[newest].status = status
				reads(t, executor, id, failed, unspecified)
				vk.held(t, id, 2)
			})
		}
		vk.lists[newest].status = "ready"
		// The owner takes the list out.
		maps.DeleteFunc(vk.segment(t, id).sources, func(_, list int) bool { return list == newest })
		for range 2 {
			reads(t, executor, id, failed, unspecified)
		}
		replaced(t, id, 100, replace(t, executor, id, crowd(100)...))
		vk.process()
		reads(t, executor, id, ready, unspecified)
		assert.Equal(t, vk.held(t, id, 1), vk.standing())
	})
}

func TestAListIsReadyWhenVKSaysSo(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		vk.process()
		replaced(t, id, 100, replace(t, executor, id, crowd(100)...))
		newest := vk.held(t, id, 2)[1]
		for _, status := range []string{"receiving", "received", "mapping", "mapped", "writing"} {
			t.Run(status, func(t *testing.T) {
				vk.lists[newest].status = status
				reads(t, executor, id, processing, unspecified)
				vk.held(t, id, 2)
			})
		}
	})
}

func TestADeletedAudienceWhoseListsStayIsMadeAgain(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		first := vk.held(t, id, 1)[0]
		vk.lists[first].lookalike = true
		for _, external := range []string{id, ""} {
			answered(t, &v1.ReplaceAdAudienceResponse{State: small, Issue: issueOf(setup)}, replace(t, executor, external, crowd(10)...))
		}
		id = made(t, executor, 100)
		vk.lists[first].lookalike = false
		vk.process()
		reads(t, executor, id, ready, unspecified)
		assert.Equal(t, vk.held(t, id, 1), vk.standing())
	})
}

func TestAnAudienceOfTheOwnersIsLeftAlone(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		vk.lists[900] = &storedList{name: "Mine", status: "ready"}
		vk.segments[901] = &storedSegment{name: audienceName, sources: map[int]int{902: 900}}
		answered(t, &v1.ReplaceAdAudienceResponse{State: small}, replace(t, executor, "", crowd(10)...))
		assert.Contains(t, vk.segments, 901)
		assert.NotEqual(t, "901", made(t, executor, 100))
		assert.Len(t, vk.segments, 2)
		assert.Equal(t, map[int]int{902: 900}, vk.segments[901].sources)
	})
}

func TestAnAudienceThatOnlyLooksLikeTheAdaptersIsNotTakenUp(t *testing.T) {
	for name, tc := range map[string]struct{ found, source string }{
		"another name":             {audienceName + " 2", "remarketing_users_list"},
		"a source of another kind": {audienceName, "remarketing_pricelist"},
	} {
		t.Run(name, func(t *testing.T) {
			eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
				vk.lists[900] = &storedList{name: listName, status: "ready"}
				vk.segments[901] = &storedSegment{name: tc.found, sources: map[int]int{902: 900}}
				vk.refusals["GET "+segments] = reply(http.StatusOK, object{"items": list{object{"id": 901, "name": tc.found}}})
				vk.refusals["GET "+segments+"/N/relations"] = reply(http.StatusOK, object{"items": list{
					object{"id": 902, "object_type": tc.source, "params": object{"source_id": 900, "type": "positive"}},
				}})
				assert.NotEqual(t, "901", made(t, executor, 100))
				assert.Equal(t, map[int]int{902: 900}, vk.segments[901].sources)
			})
		})
	}
}

func TestASourceThatNamesNoListIsAnError(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		vk.refusals["GET "+segments+"/N/relations"] = answer{http.StatusOK, `{"items":[{"id":1,"object_type":"remarketing_users_list","params":{}}]}`}
		vk.calls = nil
		_, err := executor.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{Account: account(token), ExternalId: id, Name: audienceName})
		require.ErrorContains(t, err, "failed")
		assert.Equal(t, []string{"GET " + segments + "/N/relations", "GET " + lists}, vk.calls)
	})
}

func TestTheOwnersSourcesAreReadToTheEnd(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		first := vk.held(t, id, 1)[0]
		vk.lists[900] = &storedList{name: "Mine", status: "ready"}
		sources := vk.segment(t, id).sources
		sources[-1] = 900
		for source := range 48 {
			sources[-source-2] = 0
		}
		vk.process()
		// Of the 51 sources those of the adapter come last.
		replaced(t, id, 100, replace(t, executor, id, crowd(100)...))
		vk.process()
		vk.refusals["GET "+lists+"/N"] = answer{status: http.StatusForbidden}
		reads(t, executor, id, ready, unspecified)
		assert.NotContains(t, vk.held(t, id, 50), first)
		// Now the 50 sources come without pages.
		vk.unpaged = true
		reads(t, executor, id, ready, unspecified)
	})
}

func TestWhatIsGoneMeanwhileIsNoFailure(t *testing.T) {
	takeOut := "DELETE " + segments + "/N/relations/N"
	t.Run("another call was faster", func(t *testing.T) {
		eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
			id := made(t, executor, 100)
			replaced(t, id, 100, replace(t, executor, id, crowd(100)...))
			vk.process()
			vk.refusals[takeOut] = answer{status: http.StatusNotFound}
			vk.refusals["DELETE "+lists+"/N"] = answer{status: http.StatusNotFound}
			vk.calls = nil
			reads(t, executor, id, ready, unspecified)
			assert.Contains(t, vk.calls, takeOut)
			assert.Contains(t, vk.calls, "DELETE "+lists+"/N")
		})
	})
	t.Run("the owner made the audience ask for two sources", func(t *testing.T) {
		eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
			id := made(t, executor, 100)
			replaced(t, id, 100, replace(t, executor, id, crowd(100)...))
			vk.process()
			vk.refusals[takeOut] = answer{status: http.StatusBadRequest}
			reads(t, executor, id, processing, setup)
			assert.Len(t, vk.lists, 2)
		})
	})
}

func TestAListWithBadLinesIsTaken(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
				vk.lists[900] = &storedList{name: listName, status: "receiving"}
				vk.refusals["POST "+lists] = reply(status, object{"error": list{object{"line_number": 2, "error_code": "duplicated_user_id"}}, "id": 900})
				assert.Equal(t, []int{900}, vk.held(t, made(t, executor, 100), 1))
			})
		})
	}
}

func TestAnUploadThatNamesNoListIsNoList(t *testing.T) {
	t.Run("only bad lines", func(t *testing.T) {
		eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
			vk.refusals["POST "+lists] = answer{http.StatusOK, `{"error":[]}`}
			answered(t, &v1.ReplaceAdAudienceResponse{Issue: issueOf(down)}, replace(t, executor, "", crowd(100)...))
			assert.Empty(t, vk.segments)
		})
	})
	for name, call := range map[string]string{"no list": "POST " + lists, "no audience": "POST " + segments} {
		t.Run(name, func(t *testing.T) {
			target := &v1.AdAudienceTarget{Account: account(token), Name: audienceName}
			t.Run("adapter", func(t *testing.T) {
				vk := newRemarketing(t)
				vk.refusals[call] = answer{http.StatusOK, `{}`}
				_, err := vkads.New(&http.Client{Transport: vk}).AdAudiences.ReplaceAdAudience(t.Context(), target, listOf(crowd(100)...))
				require.EqualError(t, err, "invalid VK Ads response")
			})
			eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
				vk.refusals[call] = answer{http.StatusOK, `{}`}
				_, err := executor.ReplaceAdAudience(t.Context(), target, listOf(crowd(100)...))
				require.ErrorContains(t, err, "failed")
				assert.Contains(t, vk.calls, call)
				assert.Empty(t, vk.segments)
				assert.Empty(t, vk.lists)
			})
		})
	}
}

func TestAnAudienceWithoutAMatchCountIsReady(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		vk.refusals["GET "+lists] = reply(http.StatusOK, object{"items": list{object{"id": vk.held(t, id, 1)[0], "name": listName, "status": "ready"}}})
		reads(t, executor, id, ready, unspecified)
	})
}

func TestAListThatBreaksOffChangesNothing(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		broken := errors.New("the list broke off")
		target := &v1.AdAudienceTarget{Account: account(token), Name: audienceName}
		_, err := executor.ReplaceAdAudience(t.Context(), target, func(yield func(*v1.AdAudienceMember, error) bool) {
			for _, member := range crowd(100) {
				if !yield(member, nil) {
					return
				}
			}
			yield(nil, broken)
		})
		require.ErrorIs(t, err, broken)
		assert.Empty(t, vk.calls)
	})
}

// Over gRPC a caller that cancels waits for no answer, so the registry is called by itself. An error of the call is no
// word of VK Ads about the audience.
func TestACallThatIsCancelledIsAnError(t *testing.T) {
	const searched, sources = "GET " + segments, "GET " + segments + "/N/relations"
	replacing := func(id string) func(context.Context, *executor.Registry) error {
		return func(ctx context.Context, registry *executor.Registry) error {
			_, err := registry.ReplaceAdAudience(ctx, &v1.AdAudienceTarget{Account: account(token), ExternalId: id, Name: audienceName}, listOf(crowd(100)...))
			return err
		}
	}
	reading := func(ctx context.Context, registry *executor.Registry) error {
		_, err := registry.ReadAdAudience(ctx, &v1.ReadAdAudienceRequest{Account: account(token), ExternalId: "901", Name: audienceName})
		return err
	}
	for name, tc := range map[string]struct {
		at    string
		ask   func(context.Context, *executor.Registry) error
		calls []string
	}{
		"a search by name":      {searched, replacing(""), []string{searched}},
		"the lists of a search": {"GET " + lists, replacing(""), []string{searched, "GET " + lists}},
		"its sources":           {sources, replacing(""), []string{searched, "GET " + lists, sources}},
		"a source to replace":   {sources, replacing("901"), []string{sources}},
		"an upload":             {"POST " + lists, replacing("901"), []string{sources, "POST " + lists}},
		// A list that no audience took is deleted past the end of its request.
		"a making":       {"POST " + segments, replacing(""), []string{searched, "GET " + lists, sources, "POST " + lists, "POST " + segments, "DELETE " + lists + "/N"}},
		"an attachment":  {"POST " + segments + "/N/relations", replacing("901"), []string{sources, "POST " + lists, "POST " + segments + "/N/relations", "DELETE " + lists + "/N"}},
		"a reading":      {sources, reading, []string{sources}},
		"the lists read": {"GET " + lists, reading, []string{sources, "GET " + lists}},
		"a list read":    {"GET " + lists + "/N", reading, []string{sources, "GET " + lists, "GET " + lists + "/N"}},
		"a deletion": {"DELETE " + segments + "/N", func(ctx context.Context, registry *executor.Registry) error {
			_, err := registry.DeleteAdAudience(ctx, &v1.DeleteAdAudienceRequest{Account: account(token), ExternalId: "901", Name: audienceName})
			return err
		}, []string{"DELETE " + segments + "/N"}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			vk := newRemarketing(t)
			vk.lists[900] = &storedList{name: "Mine", status: "ready"}
			vk.segments[901] = &storedSegment{name: audienceName, sources: map[int]int{902: 900}}
			vk.before = func(call string) {
				if call == tc.at {
					cancel()
				}
			}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(vkads.New(&http.Client{Transport: vk})))
			require.ErrorIs(t, tc.ask(ctx, registry), context.Canceled)
			assert.Equal(t, tc.calls, vk.calls)
			assert.Equal(t, []int{900}, vk.standing())
		})
	}
}

// What a call changed before it was cancelled is answered: a deleted audience does not stand.
func TestACancelledCallStillSaysWhatItChanged(t *testing.T) {
	for name, tc := range map[string]struct {
		at, id string
	}{"its lists were not read": {"GET " + lists, "901"}, "its list was not deleted": {"DELETE " + lists + "/N", "901"}} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			vk := newRemarketing(t)
			vk.lists[900] = &storedList{name: listName, status: "ready"}
			vk.segments[901] = &storedSegment{name: audienceName, sources: map[int]int{902: 900}}
			vk.before = func(call string) {
				if call == tc.at {
					cancel()
				}
			}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(vkads.New(&http.Client{Transport: vk})))
			response, err := registry.ReplaceAdAudience(ctx, &v1.AdAudienceTarget{Account: account(token), ExternalId: tc.id, Name: audienceName}, listOf(crowd(10)...))
			require.NoError(t, err)
			answered(t, &v1.ReplaceAdAudienceResponse{State: small, Issue: issueOf(down)}, response)
			assert.Empty(t, vk.segments)
		})
	}
}

func TestAnAudienceDeletedBeforeALostAnswerIsNotTakenForOneThatStands(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		vk.refusals["GET "+lists] = answer{}
		answered(t, &v1.ReplaceAdAudienceResponse{State: small, Issue: issueOf(down)}, replace(t, executor, id, crowd(10)...))
		assert.Empty(t, vk.segments)
		clear(vk.refusals)
		answered(t, &v1.ReplaceAdAudienceResponse{State: small}, replace(t, executor, "", crowd(10)...))
		assert.Empty(t, vk.lists)
	})
}
