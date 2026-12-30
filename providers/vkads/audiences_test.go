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
	"github.com/getsphericon/integrations/providers/vkads"
)

const (
	ready      = v1.AdAudienceState_AD_AUDIENCE_STATE_READY
	processing = v1.AdAudienceState_AD_AUDIENCE_STATE_PROCESSING
	small      = v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL
	failed     = v1.AdAudienceState_AD_AUDIENCE_STATE_FAILED
	missing    = v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING

	audienceName = "Buyers fixture"
	segments     = "/api/v2/remarketing/segments"
	lists        = "/api/v3/remarketing/users_lists"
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
	// before runs when a call comes in.
	before func(call string)
}

type answer struct {
	status int
	body   string
}

var numbers = regexp.MustCompile("/[0-9]+")

func (r *remarketing) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "ads.vk.ru" || req.Header.Get("Authorization") != "Bearer example-token" {
		r.t.Errorf("a request to %s with %q", req.URL, req.Header.Get("Authorization"))
	}
	call := req.Method + " " + numbers.ReplaceAllString(strings.TrimSuffix(req.URL.Path, ".json"), "/N")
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
	var ids []int
	for _, number := range numbers.FindAllString(path, -1) {
		id, _ := strconv.Atoi(number[1:])
		ids = append(ids, id)
	}
	page := func(items []map[string]any) answer {
		limit, _ := strconv.Atoi(req.URL.Query().Get("limit"))
		offset, _ := strconv.Atoi(req.URL.Query().Get("offset"))
		return reply(http.StatusOK, map[string]any{"count": len(items), "items": items[min(offset, len(items)):min(offset+limit, len(items))]})
	}
	switch call := req.Method + " " + numbers.ReplaceAllString(path, "/N"); call {
	case "GET " + lists:
		items := []map[string]any{}
		for _, id := range slices.Sorted(maps.Keys(r.lists)) {
			if !r.lists[id].unlisted {
				items = append(items, r.describe(id))
			}
		}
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
		items := []map[string]any{}
		for id, segment := range r.segments {
			if segment.name == req.URL.Query().Get("_name") {
				items = append(items, map[string]any{"id": id, "name": segment.name})
			}
		}
		return page(items)
	case "POST " + segments:
		var body struct {
			Name      string
			Condition int `json:"pass_condition"`
			Relations []relation
		}
		r.decode(req, &body)
		if body.Condition != 1 {
			r.t.Errorf("an audience of %d sources at once", body.Condition)
		}
		id := r.next()
		r.segments[id] = &storedSegment{name: body.Name, sources: map[int]int{}}
		r.add(id, body.Relations)
		return reply(http.StatusOK, map[string]any{"id": id, "name": body.Name})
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
		if fields := req.URL.Query().Get("fields"); fields != "id,object_type,params" {
			r.t.Errorf("asks for the fields %q", fields)
		}
		items := []map[string]any{}
		for _, id := range slices.Sorted(maps.Keys(segment.sources)) {
			item := map[string]any{"id": id, "object_type": "remarketing_counter", "params": map[string]any{"goal_id": "buy", "type": "positive"}}
			if list := segment.sources[id]; list != 0 {
				item["object_type"], item["params"] = "remarketing_users_list", map[string]any{"source_id": list, "type": "positive"}
			}
			items = append(items, item)
		}
		if r.unpaged {
			return reply(http.StatusOK, map[string]any{"items": items})
		}
		return page(items)
	case "POST " + segments + "/N/relations":
		var body struct{ Items []relation }
		r.decode(req, &body)
		r.add(ids[0], body.Items)
		return reply(http.StatusOK, map[string]any{"items": []any{}})
	case "DELETE " + segments + "/N/relations/N":
		if len(segment.sources) == 1 {
			return answer{status: http.StatusBadRequest}
		}
		delete(segment.sources, ids[1])
		return answer{status: http.StatusNoContent}
	}
	r.t.Errorf("an unknown request: %s %s", req.Method, req.URL.Path)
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
		if relation.Type != "remarketing_users_list" || relation.Params.Type != "positive" || r.lists[relation.Params.Source] == nil {
			r.t.Errorf("a source %+v", relation)
		}
		r.segments[segment].sources[r.next()] = relation.Params.Source
	}
}

func (r *remarketing) describe(id int) map[string]any {
	list := r.lists[id]
	return map[string]any{"id": id, "name": list.name, "status": list.status, "type": list.kind, "matched_ids_count": list.matched, "error": nil}
}

func (r *remarketing) decode(req *http.Request, body any) {
	if req.Header.Get("Content-Type") != "application/json" || json.NewDecoder(req.Body).Decode(body) != nil {
		r.t.Errorf("a body that cannot be read: %s", req.Header.Get("Content-Type"))
	}
}

func (r *remarketing) received(req *http.Request) *storedList {
	length := req.ContentLength
	body, err := io.ReadAll(req.Body)
	if err != nil || int64(len(body)) != length {
		r.t.Errorf("sent %d bytes and announced %d, %v", len(body), length, err)
	}
	req.Body = io.NopCloser(strings.NewReader(string(body)))
	file, _, err := req.FormFile("file")
	if err != nil {
		r.t.Fatal(err)
	}
	rows, err := csv.NewReader(file).ReadAll()
	if err != nil {
		r.t.Fatal(err)
	}
	return &storedList{name: req.FormValue("name"), kind: req.FormValue("type"), status: "receiving", rows: rows, matched: len(rows) - 1}
}

func reply(status int, value any) answer {
	body, _ := json.Marshal(value)
	return answer{status: status, body: string(body)}
}

// process makes every list ready.
func (r *remarketing) process() {
	for _, list := range r.lists {
		list.status = "ready"
	}
}

// held are the lists the audience is made of.
func (r *remarketing) held(id string) []int {
	number, _ := strconv.Atoi(id)
	if r.segments[number] == nil {
		return nil
	}
	return slices.Sorted(maps.Values(r.segments[number].sources))
}

func eachAudience(t *testing.T, run func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing)) {
	t.Helper()
	for _, remote := range []bool{false, true} {
		t.Run(map[bool]string{false: "embedded", true: "grpc"}[remote], func(t *testing.T) {
			vk := &remarketing{
				t: t, lists: map[int]*storedList{}, segments: map[int]*storedSegment{}, refusals: map[string]answer{}, lost: map[string]bool{},
			}
			registry := executor.NewRegistry()
			if err := registry.Register(vkads.New(&http.Client{Transport: vk})); err != nil {
				t.Fatal(err)
			}
			var executor integrations.AdAudienceExecutor = registry
			if remote {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, vk)
		})
	}
}

func crowd(count int) []*v1.AdAudienceMember {
	members := make([]*v1.AdAudienceMember, count)
	for i := range members {
		members[i] = &v1.AdAudienceMember{Email: fmt.Sprintf("person-%d@example.com", i)}
	}
	return members
}

func replace(t *testing.T, executor integrations.AdAudienceExecutor, id string, members ...*v1.AdAudienceMember) *v1.ReplaceAdAudienceResponse {
	t.Helper()
	response, err := executor.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{
		ProviderId: vkads.ID, SettingsVersion: vkads.SettingsVersion, AccountId: "example-client", Oauth: oauth("example-token"),
		ExternalId: id, Name: audienceName,
	}, func(yield func(*v1.AdAudienceMember, error) bool) {
		for _, member := range members {
			if !yield(member, nil) {
				return
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func made(t *testing.T, executor integrations.AdAudienceExecutor, count int) string {
	t.Helper()
	response := replace(t, executor, "", crowd(count)...)
	if response.GetState() != processing || response.GetIssue().GetKind() != unspecified || response.GetExternalId() == "" {
		t.Fatalf("made %v", response)
	}
	return response.GetExternalId()
}

func read(t *testing.T, executor integrations.AdAudienceExecutor, id string) *v1.ReadAdAudienceResponse {
	t.Helper()
	response, err := executor.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{
		ProviderId: vkads.ID, SettingsVersion: vkads.SettingsVersion, AccountId: "example-client", Oauth: oauth("example-token"),
		ExternalId: id, Name: audienceName,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func remove(t *testing.T, executor integrations.AdAudienceExecutor, id string) v1.IssueKind {
	t.Helper()
	response, err := executor.DeleteAdAudience(t.Context(), &v1.DeleteAdAudienceRequest{
		ProviderId: vkads.ID, SettingsVersion: vkads.SettingsVersion, AccountId: "example-client", Oauth: oauth("example-token"),
		ExternalId: id, Name: audienceName,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response.GetIssue().GetKind()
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
		if response.GetMembersSent() != 102 || response.GetState() != processing {
			t.Fatalf("made %v", response)
		}
		held := vk.held(response.GetExternalId())
		if len(held) != 1 {
			t.Fatalf("the audience holds the lists %v", held)
		}
		list := vk.lists[held[0]]
		if list.kind != "human" || !strings.HasPrefix(list.name, audienceName+" #sync-") {
			t.Errorf("a list %q of the type %q", list.name, list.kind)
		}
		want := [][]string{{"email", "phone"}, {hashed("person-0@example.com"), ""}}
		if !slices.EqualFunc(list.rows[:2], want, slices.Equal) {
			t.Errorf("starts with %v", list.rows[:2])
		}
		want = [][]string{{hashed("ann@example.com"), hashed("14155550100")}, {"", hashed("14155550101")}}
		if !slices.EqualFunc(list.rows[101:], want, slices.Equal) {
			t.Errorf("ends with %v", list.rows[101:])
		}
		if state := read(t, executor, response.GetExternalId()).GetState(); state != processing {
			t.Errorf("reads %v before VK Ads has processed it", state)
		}
		vk.process()
		if state := read(t, executor, response.GetExternalId()).GetState(); state != ready {
			t.Errorf("reads %v", state)
		}
		list.matched = 0
		if state := read(t, executor, response.GetExternalId()).GetState(); state != small {
			t.Errorf("reads %v when nobody was recognized", state)
		}
	})
}

func TestTheListBeforeStaysUntilTheNewOneIsProcessed(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 120)
		vk.process()
		first := vk.held(id)[0]

		// The owner's own: a list, and sources of the same audience.
		vk.lists[900] = &storedList{name: audienceName, status: "ready"}
		for i, suffix := range []string{" #mine", " #2", " #1766739999", " #sync-2"} {
			vk.lists[910+i] = &storedList{name: audienceName + suffix, status: "ready"}
		}
		number, _ := strconv.Atoi(id)
		vk.segments[number].sources[902], vk.segments[number].sources[903] = 900, 0

		if next := replace(t, executor, id, crowd(110)...); next.GetExternalId() != id || next.GetState() != processing {
			t.Fatalf("replaced %v", next)
		}
		if state := read(t, executor, id).GetState(); state != processing || !slices.Contains(vk.held(id), first) {
			t.Errorf("reads %v and holds %v while the new list is processed", state, vk.held(id))
		}
		// A third list supersedes the second, which was never ready.
		replace(t, executor, id, crowd(105)...)
		third := vk.made - 1
		read(t, executor, id)
		if held := vk.held(id); !slices.Equal(held, []int{0, first, third, 900}) {
			t.Errorf("holds %v", held)
		}
		vk.process()
		if state := read(t, executor, id).GetState(); state != ready {
			t.Errorf("reads %v", state)
		}
		if held := vk.held(id); !slices.Equal(held, []int{0, third, 900}) || len(vk.lists[third].rows) != 106 {
			t.Errorf("holds %v", held)
		}
		if standing := slices.Sorted(maps.Keys(vk.lists)); !slices.Equal(standing, []int{third, 900, 910, 911, 912, 913}) {
			t.Errorf("the lists %v stand", standing)
		}
	})
}

func TestNobodyStaysInAnAudienceTheListIsTooShortFor(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		if short := replace(t, executor, "", crowd(99)...); short.GetState() != small || short.GetExternalId() != "" || vk.made != 0 {
			t.Errorf("made %v of 99 people", short)
		}
		id := made(t, executor, 100)
		number, _ := strconv.Atoi(id)
		vk.segments[number].used = true
		if kept := replace(t, executor, id, crowd(10)...); kept.GetIssue().GetKind() != setup || kept.GetExternalId() != id {
			t.Errorf("an audience in use answers %v", kept)
		}
		vk.segments[number].used = false
		if short := replace(t, executor, id, crowd(10)...); short.GetState() != small || short.GetExternalId() != "" {
			t.Errorf("answers %v", short)
		}
		if len(vk.segments) != 0 || len(vk.lists) != 0 {
			t.Errorf("%d audiences and %d lists stand", len(vk.segments), len(vk.lists))
		}

		// VK Ads may ask for more people than its help says.
		id = made(t, executor, 150)
		vk.refusals["POST "+lists] = answer{http.StatusBadRequest, `{"error":{"fields":{"file":[{"code":"not_enough_ids"}]}}}`}
		if short := replace(t, executor, id, crowd(150)...); short.GetState() != small || len(vk.segments) != 0 || len(vk.lists) != 0 {
			t.Errorf("answers %v, %d audiences and %d lists stand", short, len(vk.segments), len(vk.lists))
		}
		vk.refusals["POST "+lists] = answer{http.StatusBadRequest, `{"error":{"fields":{"file":[{"code":"invalid_csv_header"}]}}}`}
		if refused := replace(t, executor, "", crowd(150)...); refused.GetIssue().GetKind() != rejected {
			t.Errorf("a refused file answers %v", refused)
		}
	})
}

func TestAListNoAudienceTookIsDeleted(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		vk.refusals["POST "+segments] = answer{status: http.StatusTooManyRequests}
		if refused := replace(t, executor, "", crowd(100)...); refused.GetIssue().GetKind() != throttled || len(vk.lists) != 0 {
			t.Errorf("answers %v, %d lists stand", refused, len(vk.lists))
		}
		delete(vk.refusals, "POST "+segments)
		id := made(t, executor, 100)
		vk.process()

		attach, discard := "POST "+segments+"/N/relations", "DELETE "+lists+"/N"
		vk.refusals[attach], vk.refusals[discard] = answer{status: http.StatusInternalServerError}, answer{}
		if refused := replace(t, executor, id, crowd(100)...); refused.GetIssue().GetKind() != down || refused.GetExternalId() != id || len(vk.lists) != 2 {
			t.Errorf("answers %v, %d lists stand", refused, len(vk.lists))
		}
		// VK does not say what it answers for a list still in processing, so the caller comes back.
		vk.refusals[attach] = answer{status: http.StatusBadRequest}
		delete(vk.refusals, discard)
		if refused := replace(t, executor, id, crowd(100)...); refused.GetIssue().GetKind() != down || len(vk.lists) != 2 {
			t.Errorf("a refused list answers %v, %d lists stand", refused, len(vk.lists))
		}
		// The list left behind goes once another has taken its place.
		clear(vk.refusals)
		vk.process()
		if state := read(t, executor, id).GetState(); state != failed {
			t.Errorf("reads %v while the newest list is in no audience", state)
		}
		replace(t, executor, id, crowd(100)...)
		vk.process()
		if state := read(t, executor, id).GetState(); state != ready || len(vk.lists) != 1 {
			t.Errorf("reads %v, %d lists stand", state, len(vk.lists))
		}
	})
}

func TestAMakingWhoseAnswerWasLostIsTakenUp(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		vk.lost["POST "+segments] = true
		if lost := replace(t, executor, "", crowd(100)...); lost.GetIssue().GetKind() != down {
			t.Fatalf("answers %v", lost)
		}
		clear(vk.lost)
		id := made(t, executor, 130)
		if len(vk.segments) != 1 {
			t.Errorf("%d audiences stand", len(vk.segments))
		}
		vk.process()
		if state := read(t, executor, id).GetState(); state != ready || len(vk.lists) != 1 {
			t.Errorf("reads %v, %d lists stand", state, len(vk.lists))
		}
	})
}

func TestAnAudienceDeletedAtVKTakesItsListsAlong(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		for name, call := range map[string]func(id string) v1.AdAudienceState{
			"a reading":     func(id string) v1.AdAudienceState { return read(t, executor, id).GetState() },
			"a replacement": func(id string) v1.AdAudienceState { return replace(t, executor, id, crowd(100)...).GetState() },
		} {
			id := made(t, executor, 100)
			clear(vk.segments)
			if state := call(id); state != missing || len(vk.lists) != 0 {
				t.Errorf("%s answers %v, %d lists stand", name, state, len(vk.lists))
			}
		}
		if state := read(t, executor, "not-an-id").GetState(); state != missing {
			t.Errorf("an ID of nothing reads %v", state)
		}
		id := made(t, executor, 100)
		number, _ := strconv.Atoi(id)
		vk.segments[number].sources = map[int]int{500: 0}
		if state := read(t, executor, id).GetState(); state != failed {
			t.Errorf("an audience whose list was taken out reads %v", state)
		}
	})
}

func TestADeletionLeavesNoList(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		number, _ := strconv.Atoi(id)
		vk.segments[number].used = true
		if issue := remove(t, executor, id); issue != setup || len(vk.lists) != 1 {
			t.Errorf("an audience in use answers %v", issue)
		}
		vk.segments[number].used = false
		vk.process()
		replace(t, executor, id, crowd(100)...)
		// A look-alike audience is built from the first list.
		first := vk.held(id)[0]
		vk.lists[first].lookalike = true
		if issue := remove(t, executor, id); issue != setup || len(vk.segments) != 0 || len(vk.lists) != 1 {
			t.Errorf("answers %v, %d audiences and %d lists stand", issue, len(vk.segments), len(vk.lists))
		}
		vk.lists[first].lookalike = false
		if issue := remove(t, executor, id); issue != unspecified || len(vk.lists) != 0 {
			t.Errorf("answers %v, %d lists stand", issue, len(vk.lists))
		}
		if issue := remove(t, executor, id); issue != unspecified {
			t.Errorf("a second deletion answers %v", issue)
		}
	})
}

func TestAListThatALookalikeHoldsIsNamed(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		first := vk.held(id)[0]
		replace(t, executor, id, crowd(100)...)
		vk.process()
		vk.lists[first].lookalike = true
		if reading := read(t, executor, id); reading.GetIssue().GetKind() != setup || reading.GetState() != ready || slices.Contains(vk.held(id), first) {
			t.Errorf("reads %v and holds %v", reading, vk.held(id))
		}
		// It does not hide that the next list is still processed.
		replace(t, executor, id, crowd(100)...)
		if reading := read(t, executor, id); reading.GetIssue().GetKind() != setup || reading.GetState() != processing {
			t.Errorf("reads %v while the next list is processed", reading)
		}
	})
}

func TestAListThatIsNotListedYetIsTheNewest(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		vk.process()
		replace(t, executor, id, crowd(100)...)
		vk.lists[vk.held(id)[1]].unlisted = true
		if state := read(t, executor, id).GetState(); state != processing || len(vk.held(id)) != 2 {
			t.Errorf("reads %v and holds %v", state, vk.held(id))
		}
	})
}

func TestEveryPageOfListsIsRead(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		for id := range 120 {
			vk.lists[-id-1] = &storedList{name: "Another", status: "ready"}
		}
		id := made(t, executor, 100)
		if issue := remove(t, executor, id); issue != unspecified || len(vk.lists) != 120 {
			t.Errorf("answers %v, %d lists stand", issue, len(vk.lists))
		}
	})
}

func TestARefusalOfAnAudienceIsNamed(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		for status, want := range map[int]v1.IssueKind{
			0: down, http.StatusUnauthorized: invalid, http.StatusForbidden: denied, http.StatusTooManyRequests: throttled, http.StatusInternalServerError: down,
		} {
			vk.refusals = map[string]answer{"POST " + lists: {status: status}}
			if got := replace(t, executor, id, crowd(100)...); got.GetIssue().GetKind() != want || got.GetExternalId() != id {
				t.Errorf("%d: a replacement answers %v", status, got)
			}
			vk.refusals = map[string]answer{"GET " + segments + "/N/relations": {status: status}}
			if got := read(t, executor, id).GetIssue().GetKind(); got != want {
				t.Errorf("%d: a reading answers %v", status, got)
			}
			vk.refusals = map[string]answer{"DELETE " + segments + "/N": {status: status}}
			if got := remove(t, executor, id); got != want {
				t.Errorf("%d: a deletion answers %v", status, got)
			}
		}
		ended, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := executor.ReadAdAudience(ended, &v1.ReadAdAudienceRequest{
			ProviderId: vkads.ID, SettingsVersion: vkads.SettingsVersion, AccountId: "example-client", Oauth: oauth("example-token"), ExternalId: id, Name: audienceName,
		}); err == nil {
			t.Error("a call past its deadline has an answer")
		}
	})
}

func TestTheListBeforeIsNoSuccessWhenTheNewestIsGone(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		vk.process()
		replace(t, executor, id, crowd(100)...)
		newest := vk.held(id)[1]
		for _, status := range []string{"pending_delete", "deleting", "deleted", "deleted_to_notify"} {
			vk.lists[newest].status = status
			if reading := read(t, executor, id); reading.GetState() != failed || len(vk.held(id)) != 2 {
				t.Errorf("reads %v once VK Ads says %q", reading, status)
			}
		}
		vk.lists[newest].status = "ready"
		number, _ := strconv.Atoi(id)
		maps.DeleteFunc(vk.segments[number].sources, func(_, list int) bool { return list == newest })
		for range 2 {
			if reading := read(t, executor, id); reading.GetState() != failed {
				t.Errorf("reads %v once the owner took the list out", reading)
			}
		}
		replace(t, executor, id, crowd(100)...)
		vk.process()
		if reading := read(t, executor, id); reading.GetState() != ready || len(vk.lists) != 1 {
			t.Errorf("reads %v, %d lists stand", reading, len(vk.lists))
		}
	})
}

func TestAListIsReadyWhenVKSaysSo(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		vk.process()
		replace(t, executor, id, crowd(100)...)
		newest := vk.held(id)[1]
		for _, status := range []string{"receiving", "received", "mapping", "mapped", "writing"} {
			vk.lists[newest].status = status
			if state := read(t, executor, id).GetState(); state != processing || len(vk.held(id)) != 2 {
				t.Errorf("%q reads %v and leaves the lists %v", status, state, vk.held(id))
			}
		}
	})
}

func TestADeletedAudienceWhoseListsStayIsMadeAgain(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		first := vk.held(id)[0]
		vk.lists[first].lookalike = true
		for name, id := range map[string]string{"an audience": id, "no audience": ""} {
			if short := replace(t, executor, id, crowd(10)...); short.GetState() != small || short.GetIssue().GetKind() != setup || short.GetExternalId() != "" {
				t.Errorf("a short list for %s answers %v", name, short)
			}
		}
		id = made(t, executor, 100)
		vk.lists[first].lookalike = false
		vk.process()
		if reading := read(t, executor, id); reading.GetState() != ready || reading.GetIssue().GetKind() != unspecified || len(vk.lists) != 1 {
			t.Errorf("reads %v, %d lists stand", reading, len(vk.lists))
		}
	})
}

func TestAnAudienceOfTheOwnersIsLeftAlone(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		vk.lists[900] = &storedList{name: "Mine", status: "ready"}
		vk.segments[901] = &storedSegment{name: audienceName, sources: map[int]int{902: 900}}
		if short := replace(t, executor, "", crowd(10)...); short.GetState() != small || vk.segments[901] == nil {
			t.Errorf("a short list answers %v", short)
		}
		if id := made(t, executor, 100); id == "901" || len(vk.segments) != 2 {
			t.Errorf("made %s", id)
		}
	})
}

func TestTheOwnersSourcesAreReadToTheEnd(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		first := vk.held(id)[0]
		number, _ := strconv.Atoi(id)
		vk.lists[900] = &storedList{name: "Mine", status: "ready"}
		vk.segments[number].sources[-1] = 900
		for source := range 48 {
			vk.segments[number].sources[-source-2] = 0
		}
		vk.process()
		// Of the 51 sources those of the adapter come last.
		replace(t, executor, id, crowd(100)...)
		vk.process()
		vk.refusals["GET "+lists+"/N"] = answer{status: http.StatusForbidden}
		if reading := read(t, executor, id); reading.GetState() != ready || slices.Contains(vk.held(id), first) || len(vk.held(id)) != 50 {
			t.Errorf("reads %v and holds %v", reading, vk.held(id))
		}
		vk.unpaged = true
		if reading := read(t, executor, id); reading.GetState() != ready {
			t.Errorf("reads %v of 50 sources that come without pages", reading)
		}
	})
}

func TestWhatIsGoneMeanwhileIsNoFailure(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		gone := made(t, executor, 100)
		replace(t, executor, gone, crowd(100)...)
		vk.process()
		vk.refusals["DELETE "+segments+"/N/relations/N"] = answer{status: http.StatusNotFound}
		vk.refusals["DELETE "+lists+"/N"] = answer{status: http.StatusNotFound}
		if reading := read(t, executor, gone); reading.GetState() != ready || reading.GetIssue().GetKind() != unspecified {
			t.Errorf("reads %v when another call was faster", reading)
		}
		clear(vk.refusals)
		remove(t, executor, gone)
		// The owner made the audience ask for two sources.
		id := made(t, executor, 100)
		replace(t, executor, id, crowd(100)...)
		vk.process()
		vk.refusals["DELETE "+segments+"/N/relations/N"] = answer{status: http.StatusBadRequest}
		if reading := read(t, executor, id); reading.GetState() != processing || reading.GetIssue().GetKind() != setup || len(vk.lists) != 2 {
			t.Errorf("a source that cannot be taken out reads %v", reading)
		}
	})
}

func TestAListWithBadLinesIsTaken(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		vk.lists[900] = &storedList{name: audienceName + " #sync-1766739999", status: "receiving"}
		for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
			vk.refusals["POST "+lists] = answer{status, `{"error":[{"line_number":2,"error_code":"duplicated_user_id"}],"id":900}`}
			if taken := replace(t, executor, "", crowd(100)...); taken.GetIssue().GetKind() != unspecified || !slices.Equal(vk.held(taken.GetExternalId()), []int{900}) {
				t.Errorf("%d answers %v", status, taken)
			}
			clear(vk.segments)
		}
		vk.refusals["POST "+lists] = answer{http.StatusOK, `{"error":[]}`}
		if taken := replace(t, executor, "", crowd(100)...); taken.GetIssue().GetKind() != down || taken.GetExternalId() != "" {
			t.Errorf("an upload that names no list answers %v", taken)
		}
	})
}

func TestAnAudienceWithoutAMatchCountIsReady(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		vk.refusals["GET "+lists] = answer{http.StatusOK, fmt.Sprintf(`{"items":[{"id":%d,"name":"%s #sync-1766739999","status":"ready"}]}`, vk.held(id)[0], audienceName)}
		if reading := read(t, executor, id); reading.GetState() != ready {
			t.Errorf("reads %v", reading)
		}
	})
}

func TestAListIsDeletedPastTheDeadlineOfItsRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	vk := &remarketing{t: t, lists: map[int]*storedList{}, segments: map[int]*storedSegment{}}
	vk.before = func(call string) {
		if call == "POST "+segments {
			cancel()
		}
	}
	_, err := vkads.New(&http.Client{Transport: vk}).AdAudiences.ReplaceAdAudience(ctx, &v1.AdAudienceTarget{Oauth: oauth("example-token"), Name: audienceName},
		func(yield func(*v1.AdAudienceMember, error) bool) {
			for _, member := range crowd(100) {
				if !yield(member, nil) {
					return
				}
			}
		})
	if !errors.Is(err, context.Canceled) || vk.made != 1 || len(vk.lists) != 0 {
		t.Errorf("%v, %d lists stand of %d made", err, len(vk.lists), vk.made)
	}
}

func TestAnAudienceDeletedBeforeALostAnswerIsNotTakenForOneThatStands(t *testing.T) {
	eachAudience(t, func(t *testing.T, executor integrations.AdAudienceExecutor, vk *remarketing) {
		id := made(t, executor, 100)
		vk.refusals["GET "+lists] = answer{}
		short := replace(t, executor, id, crowd(10)...)
		if short.GetState() != small || short.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || short.GetExternalId() != "" || len(vk.segments) != 0 {
			t.Errorf("answers %v", short)
		}
		clear(vk.refusals)
		if again := replace(t, executor, "", crowd(10)...); again.GetState() != small || again.GetIssue().GetKind() != unspecified || len(vk.lists) != 0 {
			t.Errorf("answers %v, %d lists stand", again, len(vk.lists))
		}
	})
}
