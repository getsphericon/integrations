package metaads_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/metaads"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func addressOf(i int) string { return fmt.Sprintf("person-%d@example.com", i) }

func crowd(count int) []*v1.AdAudienceMember {
	members := make([]*v1.AdAudienceMember, count)
	for i := range members {
		members[i] = &v1.AdAudienceMember{Email: addressOf(i)}
	}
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

func (a *ads) target(external string) *v1.AdAudienceTarget {
	return &v1.AdAudienceTarget{Account: a.account(a.saved), ExternalId: external, Name: audienceName}
}

func (a *ads) replace(external string, members ...*v1.AdAudienceMember) *v1.ReplaceAdAudienceResponse {
	a.t.Helper()
	response, err := a.executor.ReplaceAdAudience(a.t.Context(), a.target(external), listOf(members...))
	require.NoError(a.t, err)
	return response
}

// replaced is the answer of a replacement that Meta took.
func replaced(id string, people int64) *v1.ReplaceAdAudienceResponse {
	return &v1.ReplaceAdAudienceResponse{ExternalId: id, State: processing, MembersSent: people}
}

func (a *ads) made(count int) string {
	a.t.Helper()
	response := a.replace("", crowd(count)...)
	require.NotEmpty(a.t, response.GetExternalId(), response)
	same(a.t, replaced(response.GetExternalId(), int64(count)), response)
	return response.GetExternalId()
}

func (a *ads) readRequest(external string) *v1.ReadAdAudienceRequest {
	return &v1.ReadAdAudienceRequest{Account: a.account(a.saved), ExternalId: external, Name: audienceName}
}

func (a *ads) read(external string) *v1.ReadAdAudienceResponse {
	a.t.Helper()
	response, err := a.executor.ReadAdAudience(a.t.Context(), a.readRequest(external))
	require.NoError(a.t, err)
	return response
}

func (a *ads) remove(external string) *v1.DeleteAdAudienceResponse {
	a.t.Helper()
	response, err := a.executor.DeleteAdAudience(a.t.Context(), &v1.DeleteAdAudienceRequest{
		Account: a.account(a.saved), ExternalId: external, Name: audienceName,
	})
	require.NoError(a.t, err)
	return response
}

func hashed(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// holds wants the audience to have the people of a crowd and no others.
func holds(t *testing.T, held *stored, count int) {
	t.Helper()
	require.Len(t, held.rows, count)
	for i, row := range held.rows {
		require.Equal(t, []string{hashed(addressOf(i)), ""}, row, "row %d", i)
	}
}

func TestAListBecomesAnAudienceOfHashes(t *testing.T) {
	each(t, func(t *testing.T, a *ads) {
		response := a.replace("",
			&v1.AdAudienceMember{Email: " Ann@Example.com ", Phone: "+14155550100"},
			&v1.AdAudienceMember{Phone: "+14155550101"},
			&v1.AdAudienceMember{Email: "bob@example.com", Phone: "555-0100"},
			&v1.AdAudienceMember{Email: "no address", Phone: "12"})
		same(t, replaced("2001", 3), response)
		held := a.meta.only()
		assert.Equal(t, audienceName, held.name)
		assert.Equal(t, [][]string{
			{hashed("ann@example.com"), hashed("14155550100")}, {"", hashed("14155550101")}, {hashed("bob@example.com"), ""},
		}, held.rows)
		same(t, &v1.ReadAdAudienceResponse{State: ready}, a.read("2001"))
		// Another list takes the place of this one, in a session of its own.
		same(t, replaced("2001", 2), a.replace("2001", crowd(2)...))
		holds(t, a.meta.only(), 2)
		require.Len(t, a.meta.sessions, 2)
		assert.NotEqual(t, a.meta.sessions[0], a.meta.sessions[1])
	})
}

func TestALongListGoesInBatchesOfOneSession(t *testing.T) {
	for count, want := range map[int][]int{10_000: {10_000}, 10_001: {10_000, 1}, 25_001: {10_000, 10_000, 5001}} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			each(t, func(t *testing.T, a *ads) {
				a.made(count)
				assert.Equal(t, want, a.meta.batches)
				assert.Len(t, a.meta.sessions, 1)
				holds(t, a.meta.only(), count)
			})
		})
	}
}

func TestNobodyStaysInAnAudienceOfAnEmptyList(t *testing.T) {
	nobody := &v1.AdAudienceMember{Email: "no address"}
	gone := &v1.ReplaceAdAudienceResponse{State: small}
	eachOf(t, map[string]func(t *testing.T, a *ads){
		"that was not made": func(t *testing.T, a *ads) {
			same(t, gone, a.replace("", nobody))
			assert.Equal(t, []string{listCall}, a.meta.calls)
		},
		"by its ID": func(t *testing.T, a *ads) {
			same(t, gone, a.replace(a.made(1), nobody))
			assert.Empty(t, a.meta.audiences)
		},
		"that is gone": func(t *testing.T, a *ads) {
			same(t, gone, a.replace("999", nobody))
			assert.Equal(t, []string{deleteCall, listCall}, a.meta.calls)
		},
		// The caller that lost the ID of its audience has it deleted by its name.
		"by its name": func(t *testing.T, a *ads) {
			a.made(1)
			same(t, gone, a.replace(""))
			assert.Empty(t, a.meta.audiences)
		},
		"unless a look-alike is built on it": func(t *testing.T, a *ads) {
			id := a.made(1)
			a.meta.only().lookalike = true
			refusal := &v1.Issue{Kind: setup, ErrorCode: 2656}
			same(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: refusal}, a.replace(id))
			same(t, &v1.DeleteAdAudienceResponse{Issue: refusal}, a.remove(id))
			holds(t, a.meta.only(), 1)
		},
	})
}

func TestAMakingWhoseAnswerWasLostIsFoundByItsNameOnAnyPage(t *testing.T) {
	each(t, func(t *testing.T, a *ads) {
		for i := range 250 {
			a.meta.add(fmt.Sprintf("%s %d", audienceName, i))
		}
		a.meta.lost[createCall] = true
		same(t, &v1.ReplaceAdAudienceResponse{Issue: &v1.Issue{Kind: down}}, a.replace("", crowd(1)...))
		clear(a.meta.lost)
		a.meta.calls = nil
		id := a.made(2)
		assert.Len(t, a.meta.audiences, 251)
		assert.Equal(t, []string{listCall, listCall, listCall, readCall, uploadCall}, a.meta.calls)
		holds(t, a.meta.audiences[id], 2)
	})
}

func TestAReplacementCutHalfwayIsSentAgain(t *testing.T) {
	each(t, func(t *testing.T, a *ads) {
		id := a.made(3)
		a.meta.refusals[uploadCall], a.meta.refusedFrom = graph(500, 2, 0), 2
		same(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: &v1.Issue{Kind: down, ErrorCode: 2}}, a.replace(id, crowd(15_000)...))
		// The session is open.
		same(t, &v1.ReadAdAudienceResponse{State: processing}, a.read(id))
		holds(t, a.meta.only(), 3)
		clear(a.meta.refusals)
		a.meta.calls = nil
		same(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: &v1.Issue{Kind: down}}, a.replace(id, crowd(4)...))
		assert.Equal(t, []string{readCall}, a.meta.calls)
		// Meta ends the session with what had arrived.
		a.meta.commit(a.meta.only())
		holds(t, a.meta.only(), 10_000)
		same(t, replaced(id, 4), a.replace(id, crowd(4)...))
		holds(t, a.meta.only(), 4)
		// The answer to the last batch is lost: the list is taken, and the caller cannot know it.
		a.meta.lost[uploadCall] = true
		same(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: &v1.Issue{Kind: down}}, a.replace(id, crowd(5)...))
		holds(t, a.meta.only(), 5)
	})
}

func TestAnAudienceThatCouldNotBeFilledIsNotLeft(t *testing.T) {
	refusal := &v1.ReplaceAdAudienceResponse{Issue: &v1.Issue{Kind: throttled, ErrorCode: 80003}}
	from := func(batch int, calls ...string) func(t *testing.T, a *ads) {
		return func(t *testing.T, a *ads) {
			a.meta.refusals[uploadCall], a.meta.refusedFrom = graph(400, 80003, 2446079), batch
			same(t, refusal, a.replace("", crowd(10_001)...))
			assert.Empty(t, a.meta.audiences)
			assert.Equal(t, calls, a.meta.calls)
		}
	}
	eachOf(t, map[string]func(t *testing.T, a *ads){
		"from the first batch":  from(1, listCall, createCall, uploadCall, deleteCall),
		"from the second batch": from(2, listCall, createCall, uploadCall, uploadCall, deleteCall),
		// The next replacement takes the audience up.
		"unless its deletion fails too": func(t *testing.T, a *ads) {
			a.meta.refusals[uploadCall], a.meta.refusals[deleteCall] = graph(400, 80003, 2446079), answer{}
			same(t, refusal, a.replace("", crowd(1)...))
			assert.Len(t, a.meta.audiences, 1)
			clear(a.meta.refusals)
			a.made(1)
			holds(t, a.meta.only(), 1)
		},
	})
}

func TestAnAudienceFoundByItsNameOutlivesAFailedFill(t *testing.T) {
	each(t, func(t *testing.T, a *ads) {
		id := a.meta.add(audienceName)
		a.meta.refusals[uploadCall] = graph(500, 1, 0)
		same(t, &v1.ReplaceAdAudienceResponse{Issue: &v1.Issue{Kind: down, ErrorCode: 1}}, a.replace("", crowd(1)...))
		assert.Contains(t, a.meta.audiences, id)
		assert.Zero(t, a.meta.count(deleteCall))
	})
}

// Embedded only: a remote caller has its answer before the audience is deleted.
func TestAnAudienceIsDeletedPastTheDeadlineOfItsRequest(t *testing.T) {
	a := embedded(t)
	ctx, cancel := context.WithCancel(t.Context())
	a.meta.before = func(call string) {
		if call == uploadCall {
			cancel()
		}
	}
	_, err := a.executor.ReplaceAdAudience(ctx, a.target(""), listOf(crowd(1)...))
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []string{listCall, createCall, uploadCall, deleteCall}, a.meta.calls)
	assert.Empty(t, a.meta.audiences)
}

func TestAListThatBreaksOffChangesNothing(t *testing.T) {
	each(t, func(t *testing.T, a *ads) {
		broken := errors.New("the list broke off")
		_, err := a.executor.ReplaceAdAudience(t.Context(), a.target(""), func(yield func(*v1.AdAudienceMember, error) bool) {
			for _, member := range crowd(2000) {
				if !yield(member, nil) {
					return
				}
			}
			yield(nil, broken)
		})
		require.ErrorIs(t, err, broken)
		assert.Empty(t, a.meta.calls)
	})
}

func TestAListTooLongForOneCallIsNotSent(t *testing.T) {
	// It is enough to see the first request of a list that is taken.
	throttle := graph(400, 80003, 2446079)
	for name, tc := range map[string]struct {
		count int
		want  *v1.Issue
		calls []string
	}{
		"the longest": {1_000_000, throttle.issue(throttled), []string{readCall, uploadCall}},
		"one more":    {1_000_001, &v1.Issue{Kind: unsupported}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *ads) {
				id := a.meta.add(audienceName)
				a.meta.refusals[uploadCall] = throttle
				response, err := a.executor.ReplaceAdAudience(t.Context(), a.target(id), func(yield func(*v1.AdAudienceMember, error) bool) {
					member := &v1.AdAudienceMember{Email: "ann@example.com", Phone: "+14155550100"}
					for range tc.count {
						// The remote caller may find the stream closed before it has sent everyone.
						if !yield(member, nil) {
							return
						}
					}
				})
				require.NoError(t, err)
				same(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: tc.want}, response)
				assert.Equal(t, tc.calls, a.meta.calls)
			})
		})
	}
}

func TestADeletedAudienceIsMissing(t *testing.T) {
	for name, tc := range map[string]struct {
		id string
		// What is asked about an audience, and then about the others of the account.
		read, deleted []string
	}{
		"deleted":                   {"999", []string{readCall, listCall}, []string{deleteCall, listCall}},
		"of an ID that is none":     {"not-an-id", nil, nil},
		"of an ID that is a path":   {"1/usersreplace", nil, nil},
		"of an ID with a parameter": {"1?fields=name", nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *ads) {
				a.meta.add("Another")
				asks := func(calls []string) {
					t.Helper()
					assert.Equal(t, calls, a.meta.calls)
					a.meta.calls = nil
				}
				same(t, &v1.ReadAdAudienceResponse{State: missing}, a.read(tc.id))
				asks(tc.read)
				// No other is made in its place.
				same(t, &v1.ReplaceAdAudienceResponse{ExternalId: tc.id, State: missing}, a.replace(tc.id, crowd(1)...))
				asks(tc.read)
				same(t, &v1.DeleteAdAudienceResponse{}, a.remove(tc.id))
				asks(tc.deleted)
				same(t, &v1.ReplaceAdAudienceResponse{State: small}, a.replace(tc.id))
				asks(tc.deleted)
			})
		})
	}
}

func TestAnAudienceIsMissingOnlyWhenTheAccountDoesNotListIt(t *testing.T) {
	for name, unseen := range map[string]answer{"100 with 33": graph(400, 100, 33), "803": graph(400, 803, 0)} {
		t.Run(name, func(t *testing.T) {
			eachOf(t, map[string]func(t *testing.T, a *ads){
				// The same codes for an audience the account lists are a token that may not see it.
				"listed": func(t *testing.T, a *ads) {
					id := a.made(1)
					a.meta.refusals = map[string]answer{readCall: unseen, deleteCall: unseen}
					same(t, &v1.ReadAdAudienceResponse{Issue: unseen.issue(denied)}, a.read(id))
					same(t, &v1.DeleteAdAudienceResponse{Issue: unseen.issue(denied)}, a.remove(id))
				},
				"not listed": func(t *testing.T, a *ads) {
					a.meta.refusals = map[string]answer{readCall: unseen, deleteCall: unseen}
					same(t, &v1.ReadAdAudienceResponse{State: missing}, a.read("999"))
					same(t, &v1.DeleteAdAudienceResponse{}, a.remove("999"))
				},
				"not listed for a failure": func(t *testing.T, a *ads) {
					limit := graph(400, 17, 0)
					a.meta.refusals = map[string]answer{readCall: unseen, deleteCall: unseen, listCall: limit}
					same(t, &v1.ReadAdAudienceResponse{Issue: limit.issue(throttled)}, a.read("999"))
					same(t, &v1.DeleteAdAudienceResponse{Issue: limit.issue(throttled)}, a.remove("999"))
				},
			})
		})
	}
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
		"the last permission":    {graph(400, 299, 0), denied},
		"permissions error":      {graph(400, 294, 0), denied},
		"no write access":        {graph(400, 2654, 1713092), denied},
		"forbidden":              {answer{status: 403, body: "<html>"}, denied},
		"terms":                  {graph(400, 200, 1870090), setup},
		"terms again":            {graph(400, 200, 1870034), setup},
		"terms as a code":        {graph(400, 1870090, 0), setup},
		"flagged":                {graph(400, 2650, 1713230), setup},
		"in use":                 {graph(400, 100, 2656), setup},
		"application limit":      {graph(400, 4, 0), throttled},
		"user limit":             {graph(400, 17, 0), throttled},
		"page limit":             {graph(400, 32, 0), throttled},
		"reached limit":          {graph(400, 341, 0), throttled},
		"blocked for a while":    {graph(400, 368, 0), down},
		"an unknown error":       {graph(400, 1, 0), down},
		"a service down":         {graph(400, 2, 0), down},
		"custom limit":           {graph(400, 613, 0), throttled},
		"business limit":         {graph(400, 80003, 2446079), throttled},
		"too many":               {answer{status: 429}, throttled},
		"busy":                   {graph(400, 2650, 1870145), down},
		"timed out":              {graph(400, 2650, 1870158), down},
		"session finished":       {graph(400, 2650, 1870159), down},
		"too long":               {graph(400, 2650, 1870144), unsupported},
		"an invalid request":     {graph(400, 100, 0), setup},
		"a code of no meaning":   {graph(400, 300, 0), rejected},
		"a code past the limits": {graph(400, 80100, 0), rejected},
		"down":                   {answer{status: 502, body: "<html>"}, down},
		"no answer":              {answer{}, down},
	} {
		t.Run(name, func(t *testing.T) {
			issue := tc.answer.issue(tc.want)
			// refused makes one call with an audience that stands, and refuses it.
			refused := func(call string, run func(t *testing.T, a *ads, id string)) func(t *testing.T, a *ads) {
				return func(t *testing.T, a *ads) {
					id := a.made(1)
					a.meta.refusals[call] = tc.answer
					run(t, a, id)
				}
			}
			eachOf(t, map[string]func(t *testing.T, a *ads){
				"an upload": refused(uploadCall, func(t *testing.T, a *ads, id string) {
					same(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: issue}, a.replace(id, crowd(1)...))
				}),
				"a reading": refused(readCall, func(t *testing.T, a *ads, id string) {
					same(t, &v1.ReadAdAudienceResponse{Issue: issue}, a.read(id))
				}),
				"a deletion": refused(deleteCall, func(t *testing.T, a *ads, id string) {
					same(t, &v1.DeleteAdAudienceResponse{Issue: issue}, a.remove(id))
				}),
				"a listing": refused(listCall, func(t *testing.T, a *ads, _ string) {
					same(t, &v1.ReplaceAdAudienceResponse{Issue: issue}, a.replace("", crowd(1)...))
				}),
				"a making": func(t *testing.T, a *ads) {
					a.meta.refusals[createCall] = tc.answer
					same(t, &v1.ReplaceAdAudienceResponse{Issue: issue}, a.replace("", crowd(1)...))
					assert.Equal(t, []string{listCall, createCall}, a.meta.calls)
				},
			})
		})
	}
}

func TestTheStateIsWhatMetaSaysOfTheAudience(t *testing.T) {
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
		t.Run(fmt.Sprintf("%d and %d", tc.operation, tc.delivery), func(t *testing.T) {
			each(t, func(t *testing.T, a *ads) {
				id := a.meta.add(audienceName)
				a.meta.only().operation, a.meta.only().delivery = tc.operation, tc.delivery
				same(t, &v1.ReadAdAudienceResponse{State: tc.want}, a.read(id))
			})
		})
	}
	t.Run("none", func(t *testing.T) {
		each(t, func(t *testing.T, a *ads) {
			a.meta.refusals[readCall] = said(`{"id":"1"}`)
			same(t, &v1.ReadAdAudienceResponse{State: processing}, a.read("1"))
		})
	})
}

func TestAFailedReplacementIsRepairedByTheNext(t *testing.T) {
	each(t, func(t *testing.T, a *ads) {
		id := a.made(1)
		a.meta.only().operation = 415
		same(t, replaced(id, 2), a.replace(id, crowd(2)...))
		holds(t, a.meta.only(), 2)
	})
}

func TestOnlyACustomAudienceOfExactlyTheNameIsTaken(t *testing.T) {
	each(t, func(t *testing.T, a *ads) {
		a.meta.add("buyers fixture")
		a.meta.add(audienceName + " 2")
		a.meta.add("Buyers")
		website := a.meta.add(audienceName)
		a.meta.audiences[website].subtype = "WEBSITE"
		assert.Equal(t, "2005", a.made(1))
		assert.Len(t, a.meta.audiences, 5)
		same(t, &v1.ReplaceAdAudienceResponse{State: small}, a.replace(""))
		assert.Len(t, a.meta.audiences, 4)
		assert.NotContains(t, a.meta.audiences, "2005")
	})
}

func TestAnAudienceDeletedSinceItWasListedIsMadeAgain(t *testing.T) {
	each(t, func(t *testing.T, a *ads) {
		gone := a.meta.add(audienceName)
		a.meta.before = func(call string) {
			if call == readCall {
				delete(a.meta.audiences, gone)
			}
		}
		assert.NotEqual(t, gone, a.made(1))
		assert.Equal(t, []string{listCall, readCall, listCall, createCall, uploadCall}, a.meta.calls)
	})
}

func TestAListOfAudiencesThatDoesNotEndIsNoAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		cursor func(page int) string
		pages  int
	}{
		"a repeated cursor": {func(int) string { return "1" }, 2},
		"no last page":      {strconv.Itoa, 100},
		"a cursor that goes": {func(page int) string {
			if page == 1 {
				return "1"
			}
			return ""
		}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			eachOf(t, map[string]func(t *testing.T, a *ads){
				"a replacement": func(t *testing.T, a *ads) {
					a.meta.cursor = tc.cursor
					_, err := a.executor.ReplaceAdAudience(t.Context(), a.target(""), listOf(crowd(1)...))
					require.ErrorContains(t, err, "failed")
					assert.Equal(t, tc.pages, a.meta.count(listCall))
					assert.Len(t, a.meta.calls, tc.pages)
				},
				"a reading": func(t *testing.T, a *ads) {
					a.meta.cursor = tc.cursor
					_, err := a.executor.ReadAdAudience(t.Context(), a.readRequest("7"))
					require.ErrorContains(t, err, "failed")
					assert.Equal(t, tc.pages, a.meta.count(listCall))
				},
			})
		})
	}
}

func TestABatchWhoseAnswerDoesNotComeIsSentAgain(t *testing.T) {
	unavailable, throttle, refusal, session := graph(500, 2, 0), graph(400, 80003, 2446079), graph(400, 200, 0), graph(400, 2650, 1870158)
	cut := said(`{"audience_id":`)
	for name, tc := range map[string]struct {
		reply *answer
		lose  bool
		times int
		sent  int
		want  *v1.Issue
	}{
		"a lost answer":            {nil, true, 1, 2, nil},
		"two lost answers":         {nil, true, 2, 3, nil},
		"three lost answers":       {nil, true, 3, 3, &v1.Issue{Kind: down}},
		"unavailable twice":        {&unavailable, false, 2, 3, nil},
		"a cut answer":             {&cut, false, 1, 2, nil},
		"a throttle":               {&throttle, false, 1, 1, throttle.issue(throttled)},
		"a refusal":                {&refusal, false, 1, 1, refusal.issue(denied)},
		"a word about the session": {&session, false, 1, 1, session.issue(down)},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *ads) {
				id := a.made(1)
				sent := map[int]int{}
				a.meta.upload = func(batch int) (*answer, bool) {
					sent[batch]++
					if batch == 2 && sent[batch] <= tc.times {
						return tc.reply, tc.lose
					}
					return nil, false
				}
				response := a.replace(id, crowd(20_001)...)
				if tc.want != nil {
					same(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: tc.want}, response)
					assert.Equal(t, map[int]int{1: 1, 2: tc.sent}, sent)
					return
				}
				same(t, replaced(id, 20_001), response)
				assert.Equal(t, map[int]int{1: 1, 2: tc.sent, 3: 1}, sent)
				holds(t, a.meta.only(), 20_001)
			})
		})
	}
}

func TestARequestWithoutAnAnswerEndsOfItsOwn(t *testing.T) {
	t.Cleanup(metaads.Hurry(time.Millisecond, 50*time.Millisecond))
	each(t, func(t *testing.T, a *ads) {
		id := a.made(1)
		stalled := 0
		a.meta.stall = func(call string) bool {
			if call == uploadCall {
				stalled++
			}
			return call == uploadCall && stalled == 1
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		response, err := a.executor.ReplaceAdAudience(ctx, a.target(id), listOf(crowd(2)...))
		require.NoError(t, err)
		same(t, replaced(id, 2), response)
		assert.Equal(t, 2, stalled)
	})
}

// Embedded only: synctest's clock does not run while a gRPC connection waits.
func TestThePauseBeforeABatchIsSentAgain(t *testing.T) {
	t.Cleanup(metaads.Hurry(time.Second, time.Minute))
	t.Run("is twice as long the second time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := embedded(t)
			id := a.meta.add(audienceName)
			a.meta.refusals[uploadCall] = answer{status: http.StatusBadGateway}
			start := time.Now()
			same(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: &v1.Issue{Kind: down}}, a.replace(id, crowd(1)...))
			assert.Equal(t, 3*time.Second, time.Since(start))
			assert.Equal(t, 3, a.meta.count(uploadCall))
		})
	})
	t.Run("ends with the call", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := embedded(t)
			id := a.meta.add(audienceName)
			a.meta.refusals[uploadCall] = answer{status: http.StatusBadGateway}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			start := time.Now()
			_, err := a.executor.ReplaceAdAudience(ctx, a.target(id), listOf(crowd(1)...))
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.Equal(t, 2*time.Second, time.Since(start))
			assert.Equal(t, 2, a.meta.count(uploadCall))
		})
	})
}
