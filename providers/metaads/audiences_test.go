package metaads_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/metaads"
)

func crowd(count int) []*v1.AdAudienceMember {
	members := make([]*v1.AdAudienceMember, count)
	for i := range members {
		members[i] = &v1.AdAudienceMember{Email: fmt.Sprintf("person-%d@example.com", i)}
	}
	return members
}

func list(members ...*v1.AdAudienceMember) integrations.AdAudienceList {
	return func(yield func(*v1.AdAudienceMember, error) bool) {
		for _, member := range members {
			if !yield(member, nil) {
				return
			}
		}
	}
}

func replace(t *testing.T, executor adExecutor, id string, members ...*v1.AdAudienceMember) *v1.ReplaceAdAudienceResponse {
	t.Helper()
	response, err := executor.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{
		Account:    &v1.Account{ProviderId: metaads.ID, SettingsVersion: metaads.SettingsVersion, Id: accountID, Access: integrations.ByCredentials(credentials())},
		ExternalId: id, Name: audienceName,
	}, list(members...))
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func made(t *testing.T, executor adExecutor, count int) string {
	t.Helper()
	response := replace(t, executor, "", crowd(count)...)
	if response.GetState() != processing || response.GetIssue().GetKind() != unspecified || response.GetExternalId() == "" {
		t.Fatalf("made %v", response)
	}
	return response.GetExternalId()
}

func read(t *testing.T, executor adExecutor, id string) *v1.ReadAdAudienceResponse {
	t.Helper()
	response, err := executor.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{
		Account:    &v1.Account{ProviderId: metaads.ID, SettingsVersion: metaads.SettingsVersion, Id: accountID, Access: integrations.ByCredentials(credentials())},
		ExternalId: id, Name: audienceName,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func remove(t *testing.T, executor adExecutor, id string) v1.IssueKind {
	t.Helper()
	response, err := executor.DeleteAdAudience(t.Context(), &v1.DeleteAdAudienceRequest{
		Account:    &v1.Account{ProviderId: metaads.ID, SettingsVersion: metaads.SettingsVersion, Id: accountID, Access: integrations.ByCredentials(credentials())},
		ExternalId: id, Name: audienceName,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response.GetIssue().GetKind()
}

func hashed(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func TestAListBecomesAnAudienceOfHashes(t *testing.T) {
	eachMeta(t, func(t *testing.T, executor adExecutor, m *meta) {
		response := replace(t, executor, "",
			&v1.AdAudienceMember{Email: " Ann@Example.com ", Phone: "+14155550100"},
			&v1.AdAudienceMember{Phone: "+14155550101"},
			&v1.AdAudienceMember{Email: "bob@example.com", Phone: "555-0100"},
			&v1.AdAudienceMember{Email: "no address", Phone: "12"})
		if response.GetMembersSent() != 3 || response.GetState() != processing {
			t.Fatalf("made %v", response)
		}
		held := m.only()
		want := [][]string{
			{hashed("ann@example.com"), hashed("14155550100")}, {"", hashed("14155550101")}, {hashed("bob@example.com"), ""},
		}
		if held.name != audienceName || !slices.EqualFunc(held.rows, want, slices.Equal) {
			t.Errorf("%q holds %v", held.name, held.rows)
		}
		if state := read(t, executor, response.GetExternalId()).GetState(); state != ready {
			t.Errorf("reads %v", state)
		}
		// Another list takes the place of this one, in a session of its own.
		if next := replace(t, executor, response.GetExternalId(), crowd(2)...); next.GetExternalId() != response.GetExternalId() || next.GetState() != processing {
			t.Fatalf("replaced %v", next)
		}
		if rows := m.only().rows; len(rows) != 2 || rows[0][0] != hashed("person-0@example.com") || m.sessions[0] == m.sessions[1] {
			t.Errorf("holds %v after the sessions %v", rows, m.sessions)
		}
	})
}

func TestALongListGoesInBatchesOfOneSession(t *testing.T) {
	for count, want := range map[int][]int{10_000: {10_000}, 10_001: {10_000, 1}, 25_001: {10_000, 10_000, 5001}} {
		eachMeta(t, func(t *testing.T, executor adExecutor, m *meta) {
			response := replace(t, executor, "", crowd(count)...)
			if response.GetMembersSent() != int64(count) || !slices.Equal(m.batches, want) || len(m.sessions) != 1 {
				t.Fatalf("made %v in batches of %v", response, m.batches)
			}
			rows := m.only().rows
			for _, i := range []int{0, count / 2, count - 1} {
				if rows[i][0] != hashed(fmt.Sprintf("person-%d@example.com", i)) {
					t.Errorf("row %d is %v", i, rows[i])
				}
			}
		})
	}
}

func TestNobodyStaysInAnAudienceOfAnEmptyList(t *testing.T) {
	eachMeta(t, func(t *testing.T, executor adExecutor, m *meta) {
		nobody := &v1.AdAudienceMember{Email: "no address"}
		if short := replace(t, executor, "", nobody); short.GetState() != small || short.GetExternalId() != "" || m.made != 0 {
			t.Errorf("made %v of nobody", short)
		}
		id := made(t, executor, 1)
		m.audiences[id].lookalike = true
		if kept := replace(t, executor, id); kept.GetIssue().GetKind() != setup || kept.GetExternalId() != id {
			t.Errorf("an audience a look-alike is built on answers %v", kept)
		}
		if issue := remove(t, executor, id); issue != setup {
			t.Errorf("its deletion answers %v", issue)
		}
		m.audiences[id].lookalike = false
		for range 2 {
			if short := replace(t, executor, id, nobody); short.GetState() != small || short.GetExternalId() != "" || len(m.audiences) != 0 {
				t.Errorf("answers %v, %d audiences stand", short, len(m.audiences))
			}
		}
		// The caller that lost the ID of its audience has it deleted by its name.
		made(t, executor, 1)
		if short := replace(t, executor, ""); short.GetState() != small || len(m.audiences) != 0 {
			t.Errorf("answers %v, %d audiences stand", short, len(m.audiences))
		}
	})
}

func TestAMakingWhoseAnswerWasLostIsFoundByItsNameOnAnyPage(t *testing.T) {
	eachMeta(t, func(t *testing.T, executor adExecutor, m *meta) {
		for i := range 250 {
			m.add(fmt.Sprintf("%s %d", audienceName, i))
		}
		m.lost[createCall] = true
		if lost := replace(t, executor, "", crowd(1)...); lost.GetIssue().GetKind() != down || lost.GetExternalId() != "" {
			t.Fatalf("answers %v", lost)
		}
		clear(m.lost)
		m.calls = nil
		id := made(t, executor, 2)
		if len(m.audiences) != 251 || m.count(createCall) != 0 || m.count(listCall) != 3 || len(m.audiences[id].rows) != 2 {
			t.Errorf("%d audiences stand after %v", len(m.audiences), m.calls)
		}
	})
}

func TestAReplacementCutHalfwayIsSentAgain(t *testing.T) {
	eachMeta(t, func(t *testing.T, executor adExecutor, m *meta) {
		id := made(t, executor, 3)
		m.refusals[uploadCall], m.refusedFrom = graph(500, 2, 0), 2
		if cut := replace(t, executor, id, crowd(15_000)...); cut.GetIssue().GetKind() != down || cut.GetExternalId() != id {
			t.Fatalf("answers %v", cut)
		}
		if state := read(t, executor, id).GetState(); state != processing || len(m.only().rows) != 3 {
			t.Errorf("reads %v while the session is open", state)
		}
		clear(m.refusals)
		m.calls = nil
		if busy := replace(t, executor, id, crowd(4)...); busy.GetIssue().GetKind() != down || m.count(uploadCall) != 0 {
			t.Errorf("answers %v beside an open session after %v", busy, m.calls)
		}
		// Meta ends the session with what had arrived.
		m.commit(m.only())
		if rows := len(m.only().rows); rows != 10_000 {
			t.Errorf("holds %d rows", rows)
		}
		if again := replace(t, executor, id, crowd(4)...); again.GetIssue().GetKind() != unspecified || len(m.only().rows) != 4 {
			t.Errorf("answers %v", again)
		}
		// The answer to the last batch is lost: the list is taken, and the caller cannot know it.
		m.lost[uploadCall] = true
		if lost := replace(t, executor, id, crowd(5)...); lost.GetIssue().GetKind() != down || len(m.only().rows) != 5 {
			t.Errorf("answers %v", lost)
		}
	})
}

func TestAnAudienceThatCouldNotBeFilledIsNotLeft(t *testing.T) {
	eachMeta(t, func(t *testing.T, executor adExecutor, m *meta) {
		for _, from := range []int{1, 2} {
			m.refusals[uploadCall], m.refusedFrom = graph(400, 80003, 2446079), from
			if refused := replace(t, executor, "", crowd(10_001)...); refused.GetIssue().GetKind() != throttled || refused.GetExternalId() != "" || len(m.audiences) != 0 {
				t.Errorf("answers %v, %d audiences stand", refused, len(m.audiences))
			}
		}
		// When the deletion fails too, the next replacement takes the audience up.
		m.refusedFrom = 0
		m.refusals[deleteCall] = answer{}
		if refused := replace(t, executor, "", crowd(1)...); refused.GetIssue().GetKind() != throttled || len(m.audiences) != 1 {
			t.Errorf("answers %v, %d audiences stand", refused, len(m.audiences))
		}
		clear(m.refusals)
		made(t, executor, 1)
		m.only()
	})
}

func TestAnAudienceFoundByItsNameOutlivesAFailedFill(t *testing.T) {
	eachMeta(t, func(t *testing.T, executor adExecutor, m *meta) {
		m.add(audienceName)
		m.refusals[uploadCall] = graph(500, 1, 0)
		if refused := replace(t, executor, "", crowd(1)...); refused.GetIssue().GetKind() != down || len(m.audiences) != 1 {
			t.Errorf("answers %v, %d audiences stand", refused, len(m.audiences))
		}
	})
}

func TestAnAudienceIsDeletedPastTheDeadlineOfItsRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	m := newMeta(t)
	m.before = func(call string) {
		if call == uploadCall {
			cancel()
		}
	}
	_, err := metaads.New(&http.Client{Transport: m}).AdAudiences.ReplaceAdAudience(ctx, &v1.AdAudienceTarget{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, Name: audienceName}, list(crowd(1)...))
	if !errors.Is(err, context.Canceled) || m.made != 1 || len(m.audiences) != 0 {
		t.Errorf("%v, %d audiences stand of %d made", err, len(m.audiences), m.made)
	}
}

func TestAListThatBreaksOffChangesNothing(t *testing.T) {
	eachMeta(t, func(t *testing.T, executor adExecutor, m *meta) {
		broken := errors.New("the list broke off")
		_, err := executor.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{
			Account: &v1.Account{ProviderId: metaads.ID, SettingsVersion: metaads.SettingsVersion, Id: accountID, Access: integrations.ByCredentials(credentials())}, Name: audienceName,
		}, func(yield func(*v1.AdAudienceMember, error) bool) {
			for _, member := range crowd(2000) {
				yield(member, nil)
			}
			yield(nil, broken)
		})
		if !errors.Is(err, broken) || len(m.calls) != 0 {
			t.Errorf("%v after %v", err, m.calls)
		}
	})
}

func TestAListTooLongForOneCallIsNotSent(t *testing.T) {
	defer metaads.LimitLists(3)()
	eachMeta(t, func(t *testing.T, executor adExecutor, m *meta) {
		// The remote caller may find the stream closed before it has sent everyone.
		if long := replace(t, executor, "7", crowd(4)...); long.GetIssue().GetKind() != unsupported || long.GetExternalId() != "7" || len(m.calls) != 0 {
			t.Errorf("answers %v after %v", long, m.calls)
		}
		made(t, executor, 3)
	})
}

func TestADeletedAudienceIsMissing(t *testing.T) {
	eachMeta(t, func(t *testing.T, executor adExecutor, m *meta) {
		for _, id := range []string{"999", "not-an-id", "1/usersreplace"} {
			if response := replace(t, executor, id, crowd(1)...); response.GetExternalId() != id {
				t.Errorf("%s is replaced under another ID: %v", id, response)
			}
			if reading := read(t, executor, id); reading.GetState() != missing || reading.GetIssue().GetKind() != unspecified {
				t.Errorf("%s reads %v", id, reading)
			}
			if response := replace(t, executor, id, crowd(1)...); response.GetState() != missing || response.GetIssue().GetKind() != unspecified {
				t.Errorf("%s is replaced: %v", id, response)
			}
			if issue := remove(t, executor, id); issue != unspecified {
				t.Errorf("%s is deleted: %v", id, issue)
			}
			if short := replace(t, executor, id); short.GetState() != small || short.GetIssue().GetKind() != unspecified {
				t.Errorf("%s is emptied: %v", id, short)
			}
		}
		if m.count(createCall) != 0 {
			t.Error("made another in its place")
		}

		// The same codes for an audience the account lists are a token that may not see it.
		id := made(t, executor, 1)
		m.refusals[readCall], m.refusals[deleteCall] = graph(400, 100, 33), graph(400, 100, 33)
		if reading := read(t, executor, id); reading.GetIssue().GetKind() != denied || reading.GetState() != 0 {
			t.Errorf("reads %v", reading)
		}
		if issue := remove(t, executor, id); issue != denied {
			t.Errorf("a deletion answers %v", issue)
		}
		// And nothing says the audience is gone while the account's audiences cannot be listed.
		m.refusals[listCall] = graph(400, 17, 0)
		if reading := read(t, executor, "999"); reading.GetIssue().GetKind() != throttled || reading.GetState() != 0 {
			t.Errorf("reads %v", reading)
		}
		m.refusals[deleteCall] = graph(400, 803, 0)
		if issue := remove(t, executor, "999"); issue != throttled {
			t.Errorf("a deletion answers %v", issue)
		}
	})
}

func TestARefusalOfAnAudienceIsNamed(t *testing.T) {
	for name, tc := range map[string]struct {
		answer answer
		want   v1.IssueKind
	}{
		"expired":                {graph(400, 190, 463), invalid},
		"session":                {graph(400, 102, 0), invalid},
		"unauthorized":           {answer{status: 401}, invalid},
		"no permission":          {graph(403, 200, 0), denied},
		"no permission at all":   {graph(400, 10, 0), denied},
		"the account not linked": {graph(400, 200, 1870050), denied},
		"permissions error":      {graph(400, 294, 0), denied},
		"no write access":        {graph(400, 2654, 1713092), denied},
		"forbidden":              {answer{status: 403, body: "<html>"}, denied},
		"terms":                  {graph(400, 200, 1870090), setup},
		"terms again":            {graph(400, 200, 1870034), setup},
		"flagged":                {graph(400, 2650, 1713230), setup},
		"in use":                 {graph(400, 100, 2656), setup},
		"application limit":      {graph(400, 4, 0), throttled},
		"user limit":             {graph(400, 17, 0), throttled},
		"page limit":             {graph(400, 32, 0), throttled},
		"reached limit":          {graph(400, 341, 0), throttled},
		"blocked for a while":    {graph(400, 368, 0), down},
		"custom limit":           {graph(400, 613, 0), throttled},
		"business limit":         {graph(400, 80003, 2446079), throttled},
		"too many":               {answer{status: 429}, throttled},
		"busy":                   {graph(400, 2650, 1870145), down},
		"timed out":              {graph(400, 2650, 1870158), down},
		"session finished":       {graph(400, 2650, 1870159), down},
		"too long":               {graph(400, 2650, 1870144), unsupported},
		"an invalid request":     {graph(400, 100, 0), setup},
		"down":                   {answer{status: 502, body: "<html>"}, down},
		"no answer":              {answer{}, down},
	} {
		t.Run(name, func(t *testing.T) {
			eachMeta(t, func(t *testing.T, executor adExecutor, m *meta) {
				id := made(t, executor, 1)
				for call, run := range map[string]func() v1.IssueKind{
					uploadCall: func() v1.IssueKind { return replace(t, executor, id, crowd(1)...).GetIssue().GetKind() },
					readCall:   func() v1.IssueKind { return read(t, executor, id).GetIssue().GetKind() },
					deleteCall: func() v1.IssueKind { return remove(t, executor, id) },
					listCall:   func() v1.IssueKind { return replace(t, executor, "", crowd(1)...).GetIssue().GetKind() },
				} {
					m.refusals = map[string]answer{call: tc.answer}
					if got := run(); got != tc.want {
						t.Errorf("%s answers %v", call, got)
					}
				}
				clear(m.audiences)
				m.refusals = map[string]answer{createCall: tc.answer}
				if got := replace(t, executor, "", crowd(1)...); got.GetIssue().GetKind() != tc.want || got.GetExternalId() != "" {
					t.Errorf("a making answers %v", got)
				}
			})
		})
	}
}

func TestTheStateIsWhatMetaSaysOfTheAudience(t *testing.T) {
	eachMeta(t, func(t *testing.T, executor adExecutor, m *meta) {
		id := made(t, executor, 1)
		for _, tc := range []struct {
			operation, delivery int
			want                v1.AdAudienceState
		}{
			{200, 200, ready}, {200, 300, small}, {200, 400, failed}, {200, 411, failed}, {200, 0, processing}, {200, 250, processing},
			{411, 200, ready}, {412, 200, ready}, {411, 300, small},
			{414, 200, processing}, {414, 300, processing}, {414, 400, processing},
			{415, 200, failed}, {471, 200, failed}, {500, 200, failed},
			{0, 200, processing}, {299, 200, processing}, {999, 400, processing},
		} {
			m.audiences[id].operation, m.audiences[id].delivery = tc.operation, tc.delivery
			if reading := read(t, executor, id); reading.GetState() != tc.want || reading.GetIssue().GetKind() != unspecified {
				t.Errorf("%d and %d read %v", tc.operation, tc.delivery, reading)
			}
		}
		m.refusals[readCall] = answer{200, `{"id":"1"}`}
		if reading := read(t, executor, id); reading.GetState() != processing {
			t.Errorf("an audience of no status reads %v", reading)
		}
		// A failed replacement is repaired by the next.
		clear(m.refusals)
		m.audiences[id].operation = 415
		if again := replace(t, executor, id, crowd(2)...); again.GetIssue().GetKind() != unspecified || len(m.only().rows) != 2 {
			t.Errorf("answers %v", again)
		}
	})
}

func TestOnlyACustomAudienceOfExactlyTheNameIsTaken(t *testing.T) {
	eachMeta(t, func(t *testing.T, executor adExecutor, m *meta) {
		others := []string{m.add("buyers fixture"), m.add(audienceName + " 2"), m.add("Buyers")}
		website := m.add(audienceName)
		m.audiences[website].subtype = "WEBSITE"
		id := made(t, executor, 1)
		if id == website || slices.Contains(others, id) || len(m.audiences) != 5 {
			t.Errorf("took %s of %d audiences", id, len(m.audiences))
		}
		if short := replace(t, executor, ""); short.GetState() != small || len(m.audiences) != 4 || m.audiences[website] == nil {
			t.Errorf("answers %v, %d audiences stand", short, len(m.audiences))
		}
	})
}

func TestAnAudienceDeletedSinceItWasListedIsMadeAgain(t *testing.T) {
	eachMeta(t, func(t *testing.T, executor adExecutor, m *meta) {
		gone := m.add(audienceName)
		m.before = func(call string) {
			if call == readCall {
				delete(m.audiences, gone)
			}
		}
		if id := made(t, executor, 1); id == gone || m.count(createCall) != 1 {
			t.Errorf("made %s after %v", id, m.calls)
		}
	})
}

func TestAListOfAudiencesThatDoesNotEndIsNoAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		cursor func(page int) string
		pages  int
	}{
		"a repeated cursor": {func(int) string { return "1" }, 2},
		"no last page":      {strconv.Itoa, 100},
	} {
		t.Run(name, func(t *testing.T) {
			pages := 0
			client := &http.Client{Transport: transport(func(req *http.Request) (*http.Response, error) {
				pages++
				body := `{"data":[],"paging":{"cursors":{"after":"` + tc.cursor(pages) + `"},"next":"more"}}`
				status := http.StatusOK
				if req.URL.Path != "/v27.0/act_"+accountID+"/customaudiences" {
					pages--
					status, body = http.StatusBadRequest, `{"error":{"code":100,"error_subcode":33}}`
				}
				if pages > 200 {
					return nil, errors.New("asked without end")
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}
			adapter := metaads.New(client)
			if response, err := adapter.AdAudiences.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, Name: audienceName}, list(crowd(1)...)); err == nil || pages != tc.pages {
				t.Errorf("answers %v after %d pages", response, pages)
			}
			pages = 0
			if response, err := adapter.AdAudiences.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, ExternalId: "7"}); err == nil || pages != tc.pages {
				t.Errorf("reads %v after %d pages", response, pages)
			}
		})
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestABatchWhoseAnswerDoesNotComeIsSentAgain(t *testing.T) {
	unavailable := graph(500, 2, 0)
	for name, tc := range map[string]struct {
		reply *answer
		lose  bool
		times int
		sent  int
		want  v1.IssueKind
	}{
		"a lost answer":            {nil, true, 1, 2, unspecified},
		"two lost answers":         {nil, true, 2, 3, unspecified},
		"three lost answers":       {nil, true, 3, 3, down},
		"unavailable twice":        {&unavailable, false, 2, 3, unspecified},
		"a cut answer":             {&answer{200, `{"audience_id":`}, false, 1, 2, unspecified},
		"a throttle":               {new(graph(400, 80003, 2446079)), false, 1, 1, throttled},
		"a refusal":                {new(graph(400, 200, 0)), false, 1, 1, denied},
		"a word about the session": {new(graph(400, 2650, 1870158)), false, 1, 1, down},
	} {
		t.Run(name, func(t *testing.T) {
			eachMeta(t, func(t *testing.T, executor adExecutor, m *meta) {
				id := made(t, executor, 1)
				sent := map[int]int{}
				m.upload = func(batch int) (*answer, bool) {
					sent[batch]++
					if batch == 2 && sent[batch] <= tc.times {
						return tc.reply, tc.lose
					}
					return nil, false
				}
				response := replace(t, executor, id, crowd(20_001)...)
				last := 1
				if tc.want != unspecified {
					last = 0
				}
				if response.GetIssue().GetKind() != tc.want || sent[1] != 1 || sent[2] != tc.sent || sent[3] != last {
					t.Fatalf("answers %v after %v", response, sent)
				}
				if tc.want == unspecified && len(m.only().rows) != 20_001 {
					t.Errorf("holds %d rows", len(m.only().rows))
				}
			})
		})
	}
}

func TestARequestWithoutAnAnswerEndsOfItsOwn(t *testing.T) {
	defer metaads.Hurry(time.Millisecond, 50*time.Millisecond)()
	eachMeta(t, func(t *testing.T, executor adExecutor, m *meta) {
		id := made(t, executor, 1)
		stalled := 0
		m.stall = func(call string) bool {
			if call == uploadCall {
				stalled++
			}
			return call == uploadCall && stalled == 1
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		response, err := executor.ReplaceAdAudience(ctx, &v1.AdAudienceTarget{
			Account: &v1.Account{ProviderId: metaads.ID, SettingsVersion: metaads.SettingsVersion, Id: accountID, Access: integrations.ByCredentials(credentials())}, ExternalId: id, Name: audienceName,
		}, list(crowd(2)...))
		if err != nil || response.GetIssue().GetKind() != unspecified || stalled != 2 {
			t.Errorf("answers %v, %v after %d requests", response, err, stalled)
		}
	})
}

func TestThePauseBeforeABatchIsSentAgainEndsWithTheCall(t *testing.T) {
	defer metaads.Hurry(time.Hour, time.Minute)()
	m := newMeta(t)
	id := m.add(audienceName)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	m.upload = func(int) (*answer, bool) { return &answer{status: http.StatusBadGateway}, false }
	_, err := metaads.New(&http.Client{Transport: m}).AdAudiences.ReplaceAdAudience(ctx, &v1.AdAudienceTarget{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, ExternalId: id}, list(crowd(1)...))
	if !errors.Is(err, context.DeadlineExceeded) || m.count(uploadCall) != 1 {
		t.Errorf("%v after %d requests", err, m.count(uploadCall))
	}
}
