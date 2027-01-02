package telegramads_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/telegramads"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

func number(i int) string { return fmt.Sprintf("+1415%07d", i) }

func crowd(count int) []*v1.AdAudienceMember {
	members := make([]*v1.AdAudienceMember, count)
	for i := range members {
		members[i] = &v1.AdAudienceMember{Phone: number(i)}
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

func targetOf(id, name string) *v1.AdAudienceTarget {
	return &v1.AdAudienceTarget{Account: account(accountID, credentials()), ExternalId: id, Name: name}
}

func replaceNamed(t *testing.T, executor adExecutor, id, name string, members ...*v1.AdAudienceMember) *v1.ReplaceAdAudienceResponse {
	t.Helper()
	response, err := executor.ReplaceAdAudience(t.Context(), targetOf(id, name), listOf(members...))
	require.NoError(t, err)
	return response
}

func replace(t *testing.T, executor adExecutor, id string, members ...*v1.AdAudienceMember) *v1.ReplaceAdAudienceResponse {
	t.Helper()
	return replaceNamed(t, executor, id, audienceName, members...)
}

// named is the audience that a list of count people was made into under a name.
func named(t *testing.T, executor adExecutor, name string, count int) string {
	t.Helper()
	response := replaceNamed(t, executor, "", name, crowd(count)...)
	require.NotEmpty(t, response.GetExternalId())
	answered(t, &v1.ReplaceAdAudienceResponse{ExternalId: response.GetExternalId(), State: ready, MembersSent: int64(count)}, response)
	return response.GetExternalId()
}

func made(t *testing.T, executor adExecutor, count int) string {
	t.Helper()
	return named(t, executor, audienceName, count)
}

// answered asserts the whole answer to a replacement.
func answered(t *testing.T, want, got *v1.ReplaceAdAudienceResponse) {
	t.Helper()
	assert.Empty(t, cmp.Diff(want, got, protocmp.Transform()))
}

// replaced asserts that the audience holds the count people of a new list.
func replaced(t *testing.T, executor adExecutor, id string, count int) {
	t.Helper()
	answered(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, State: ready, MembersSent: int64(count)}, replace(t, executor, id, crowd(count)...))
}

// refused asserts that a replacement met an issue and names the audience it was about, and says no more.
func refused(t *testing.T, id string, kind v1.IssueKind, got *v1.ReplaceAdAudienceResponse) {
	t.Helper()
	assert.Equal(t, kind, got.GetIssue().GetKind())
	assert.Equal(t, id, got.GetExternalId())
	assert.Equal(t, unstated, got.GetState())
	assert.Zero(t, got.GetMembersSent())
}

func read(t *testing.T, executor adExecutor, id string) *v1.ReadAdAudienceResponse {
	t.Helper()
	response, err := executor.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{Account: account(accountID, credentials()), ExternalId: id, Name: audienceName})
	require.NoError(t, err)
	return response
}

// reads asserts what a reading of the audience says: its state, or why there is none.
func reads(t *testing.T, executor adExecutor, id string, state v1.AdAudienceState, kind v1.IssueKind) {
	t.Helper()
	reading := read(t, executor, id)
	assert.Equal(t, state, reading.GetState())
	assert.Equal(t, kind, reading.GetIssue().GetKind())
}

func remove(t *testing.T, executor adExecutor, id string) v1.IssueKind {
	t.Helper()
	response, err := executor.DeleteAdAudience(t.Context(), &v1.DeleteAdAudienceRequest{Account: account(accountID, credentials()), ExternalId: id, Name: audienceName})
	require.NoError(t, err)
	return response.GetIssue().GetKind()
}

func hashed(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func TestAListBecomesAnAudienceOfPhoneHashes(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		response := replace(t, executor, "",
			&v1.AdAudienceMember{Email: "ann@example.com", Phone: "+14155550100"},
			&v1.AdAudienceMember{Phone: "+79999999999"},
			&v1.AdAudienceMember{Email: "bob@example.com"},
			&v1.AdAudienceMember{Email: "carol@example.com", Phone: "555-0100"})
		id := response.GetExternalId()
		answered(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, State: ready, MembersSent: 2}, response)
		held := m.stored(t, id)
		assert.Equal(t, audienceName, held.title)
		// The digits with the country code, and no plus.
		assert.Equal(t, map[string]bool{hashed("14155550100"): true, hashed("79999999999"): true}, held.phones)
		reads(t, executor, id, ready, unspecified)
		// Another list takes the place of this one under the same ID, which ads name.
		replaced(t, executor, id, 3)
		assert.Equal(t, map[string]bool{hashed("14150000000"): true, hashed("14150000001"): true, hashed("14150000002"): true}, m.only(t).phones)
		assert.Equal(t, 1, m.count(createCall))
	})
}

func TestALongListGoesInBatches(t *testing.T) {
	for count, want := range map[int][]int{10_000: {10_000}, 10_001: {10_000, 1}, 25_001: {10_000, 10_000, 5001}} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
				id := made(t, executor, 1)
				replaced(t, executor, id, count)
				assert.Equal(t, want, m.batches)
				assert.Len(t, m.only(t).phones, count)
			})
		})
	}
}

func TestAnAudienceOfAnEmptyListIsEmptiedAndKept(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		nobody := &v1.AdAudienceMember{Email: "ann@example.com"}
		answered(t, &v1.ReplaceAdAudienceResponse{State: small}, replace(t, executor, "", nobody))
		assert.Zero(t, m.made)
		id := made(t, executor, 3)
		m.only(t).ads = 1
		for _, external := range []string{id, ""} {
			replaced(t, executor, id, 3)
			answered(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, State: small}, replace(t, executor, external, nobody))
			assert.Empty(t, m.only(t).phones)
		}
		reads(t, executor, id, small, unspecified)
		m.refusals[editCall] = code("ACCESS_DENIED")
		refused(t, id, denied, replace(t, executor, id))
	})
}

// A size of 0 after a list was sent is not yet counted, as far as the replacement knows.
func TestASizeOfZeroAfterAListIsStillProcessing(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		id := made(t, executor, 1)
		m.edit = func(int) (*answer, bool) {
			return new(ok(object{"audience_id": m.made + 2000, "title": audienceName, "size": 0})), false
		}
		answered(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, State: processing, MembersSent: 1}, replace(t, executor, id, crowd(1)...))
	})
}

func TestAnAudienceIsFoundByItsTitle(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		for i := range 25 {
			m.add(fmt.Sprintf("%s %d", audienceName, i))
		}
		m.add("buyers fixture")
		id := strconv.FormatInt(m.add(audienceName), 10)
		// Should Telegram answer a part of the list, the rest is asked for.
		m.pageSize = 10
		answered(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, State: ready, MembersSent: 1}, replace(t, executor, "", crowd(1)...))
		assert.Equal(t, []string{listCall, listCall, listCall, editCall}, m.calls)
	})
}

func TestALongNameIsCutToATitleOfItsOwn(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		long := strings.Repeat("Покупатели ", 10)
		first, second := named(t, executor, long+"1", 1), named(t, executor, long+"2", 1)
		assert.NotEqual(t, first, second)
		assert.Len(t, m.audiences, 2)
		// The same name finds its audience again.
		assert.Equal(t, first, named(t, executor, long+"1", 2))
		assert.Len(t, m.audiences, 2)
		// 50 bytes are left beside the mark: two words of 21 bytes, and four letters of two bytes.
		assert.Equal(t, long[:42]+"Поку"+" #"+hashed(long + "1")[:12], m.stored(t, first).title)
		// Bytes count, not characters, and no letter is cut in half.
		cyrillic := "a" + strings.Repeat("ы", 33)
		assert.Equal(t, "a"+strings.Repeat("ы", 24)+" #"+hashed(cyrillic)[:12], m.stored(t, named(t, executor, cyrillic, 1)).title)
		exact := strings.Repeat("ы", 32)
		assert.Equal(t, exact, m.stored(t, named(t, executor, exact, 1)).title)
	})
}

func TestAMakingWhoseAnswerWasLostMakesOneAudience(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		m.lost[createCall] = true
		refused(t, "", down, replace(t, executor, "", crowd(1)...))
		assert.Len(t, m.audiences, 1)
		require.Len(t, m.keysSent, 3)
		key := m.keysSent[0]
		assert.Equal(t, []string{key, key, key}, m.keysSent)
		clear(m.lost)
		made(t, executor, 1)
		m.only(t)
		assert.Len(t, m.keysSent, 3)
		// Another call draws another key.
		clear(m.audiences)
		made(t, executor, 1)
		require.Len(t, m.keysSent, 4)
		assert.NotEqual(t, key, m.keysSent[3])
	})
}

func TestAnAudienceIsMadeOfTheFirstBatch(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		m.refusals[editCall] = code("ACCESS_DENIED")
		cut := replace(t, executor, "", crowd(10_001)...)
		assert.NotEmpty(t, cut.GetExternalId())
		refused(t, cut.GetExternalId(), denied, cut)
		assert.Equal(t, []int{10_000}, m.created)
		assert.Len(t, m.stored(t, cut.GetExternalId()).phones, 10_000)
		clear(m.refusals)
		clear(m.audiences)
		made(t, executor, 3)
		assert.Equal(t, []int{3}, m.batches)
		assert.Len(t, m.only(t).phones, 3)
		clear(m.audiences)
		m.refusals[createCall] = code("ADD_PHONES_REQUIRED")
		refused(t, "", rejected, replace(t, executor, "", crowd(1)...))
	})
}

// Over gRPC the caller's own deadline ends the call before the answer comes, so the registry is called by itself.
func TestACallThatRunsOutOfTimeNamesTheAudience(t *testing.T) {
	m := newTelegram(t)
	id := strconv.FormatInt(m.add(audienceName), 10)
	m.stall = func(call string) bool { return call == editCall }
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(telegramads.New(&http.Client{Transport: m})))
	t.Run("its time ended", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		response, err := registry.ReplaceAdAudience(ctx, targetOf(id, audienceName), listOf(crowd(1)...))
		require.NoError(t, err)
		refused(t, id, down, response)
	})
	t.Run("the caller cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(100*time.Millisecond, cancel)
		_, err := registry.ReplaceAdAudience(ctx, targetOf(id, audienceName), listOf(crowd(1)...))
		require.ErrorIs(t, err, context.Canceled)
	})
}

// The adapter is called by itself: a list this long takes gRPC too much time.
func TestAListOfAMillionIsTheLongest(t *testing.T) {
	for count, want := range map[int]v1.IssueKind{1_000_000: denied, 1_000_001: unsupported} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			m := newTelegram(t)
			id := strconv.FormatInt(m.add(audienceName), 10)
			m.refusals[editCall] = code("ACCESS_DENIED")
			response, err := telegramads.New(&http.Client{Transport: m}).AdAudiences.ReplaceAdAudience(t.Context(), targetOf(id, audienceName),
				func(yield func(*v1.AdAudienceMember, error) bool) {
					for i := range count {
						if !yield(&v1.AdAudienceMember{Phone: number(i)}, nil) {
							return
						}
					}
				})
			require.NoError(t, err)
			refused(t, id, want, response)
		})
	}
}

func TestABatchWhoseAnswerDoesNotComeIsSentAgain(t *testing.T) {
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
		"unavailable twice":        {&answer{502, "<html>"}, false, 2, 3, unspecified},
		"a failure of the service": {&answer{500, ""}, false, 1, 2, unspecified},
		"a page of a refusal":      {&answer{400, "<html>"}, false, 1, 1, rejected},
		// The same request brings the same answer.
		"an answer too large":        {&answer{200, strings.Repeat(" ", 16<<20+1)}, false, 1, 1, rejected},
		"a cut answer":               {&answer{200, `{"ok":true,"result":`}, false, 1, 2, unspecified},
		"three cut answers":          {&answer{200, `{"ok":true,"result":`}, false, 3, 3, down},
		"an answer of another form":  {new(ok("edited")), false, 1, 2, unspecified},
		"the first still runs":       {new(code("IDEMPOTENT_REQUEST_IN_PROGRESS")), false, 1, 2, unspecified},
		"a flood wait":               {new(code("FLOOD_WAIT_60")), false, 4, 5, unspecified},
		"a wait named by the limit":  {&answer{429, ""}, false, 1, 2, unspecified},
		"a long flood wait":          {new(code("FLOOD_WAIT_61")), false, 1, 1, throttled},
		"a flood without end":        {new(code("FLOOD_WAIT_1")), false, 100, 11, throttled},
		"a flood of no length":       {new(code("FLOOD_WAIT_soon")), false, 1, 1, throttled},
		"a flood of negative length": {new(code("FLOOD_WAIT_-5")), false, 1, 1, throttled},
		"a refusal":                  {new(code("ACCESS_DENIED")), false, 1, 1, denied},
		"an unknown code":            {new(code("SOMETHING_ODD")), false, 1, 1, down},
		"too many numbers":           {new(code("ADD_PHONES_TOO_MANY")), false, 1, 1, rejected},
	} {
		t.Run(name, func(t *testing.T) {
			eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
				id := made(t, executor, 1)
				sent := map[int]int{}
				m.edit = func(batch int) (*answer, bool) {
					sent[batch]++
					if batch == 2 && sent[batch] <= tc.times {
						return tc.reply, tc.lose
					}
					return nil, false
				}
				response := replace(t, executor, id, crowd(20_001)...)
				assert.Equal(t, 1, sent[1])
				assert.Equal(t, tc.sent, sent[2])
				if tc.want != unspecified {
					refused(t, id, tc.want, response)
					assert.Zero(t, sent[3])
					return
				}
				answered(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, State: ready, MembersSent: 20_001}, response)
				assert.Equal(t, 1, sent[3])
				// A repeat of a lost answer must not count the batch twice against the one that resets.
				assert.Len(t, m.only(t).phones, 20_001)
			})
		})
	}
}

func TestAReplacementCutHalfwayLeavesAPartAndIsSentAgain(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		m.edit = func(batch int) (*answer, bool) {
			if batch == 2 {
				return new(code("FLOOD_WAIT_3600")), false
			}
			return nil, false
		}
		// A new audience keeps its ID, so that it can be deleted.
		cut := replace(t, executor, "", crowd(15_000)...)
		id := cut.GetExternalId()
		assert.Len(t, m.stored(t, id).phones, 10_000)
		answered(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: issueOf(throttled, 3600)}, cut)
		m.edit = nil
		assert.Equal(t, id, made(t, executor, 15_000))
		assert.Len(t, m.only(t).phones, 15_000)
	})
}

func TestAWaitThatOutlastsTheCallIsNotWaited(t *testing.T) {
	defer telegramads.Hurry(time.Millisecond, time.Second, time.Minute)()
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		id := strconv.FormatInt(m.add(audienceName), 10)
		m.refusals[editCall] = code("FLOOD_WAIT_30")
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		response, err := executor.ReplaceAdAudience(ctx, targetOf(id, audienceName), listOf(crowd(1)...))
		require.NoError(t, err)
		answered(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: issueOf(throttled, 30)}, response)
		assert.Equal(t, 1, m.count(editCall))
	})
}

// The adapter is called by itself, with a context without a deadline, which only its cancel ends: an executor sets one.
func TestAPauseEndsWithTheCall(t *testing.T) {
	defer telegramads.Hurry(time.Millisecond, time.Second, time.Minute)()
	m := newTelegram(t)
	id := strconv.FormatInt(m.add(audienceName), 10)
	m.refusals[editCall] = code("FLOOD_WAIT_30")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	time.AfterFunc(100*time.Millisecond, cancel)
	_, err := telegramads.New(&http.Client{Transport: m}).AdAudiences.ReplaceAdAudience(ctx, targetOf(id, audienceName), listOf(crowd(1)...))
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, m.count(editCall))
}

func TestARequestWithoutAnAnswerEndsOfItsOwn(t *testing.T) {
	defer telegramads.Hurry(time.Millisecond, time.Millisecond, 50*time.Millisecond)()
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		id := made(t, executor, 1)
		stalled := 0
		m.stall = func(call string) bool {
			if call == editCall {
				stalled++
			}
			return call == editCall && stalled == 1
		}
		replaced(t, executor, id, 2)
		assert.Equal(t, 2, stalled)
	})
}

func TestAListThatBreaksOffChangesNothing(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		broken := errors.New("the list broke off")
		_, err := executor.ReplaceAdAudience(t.Context(), targetOf("", audienceName), func(yield func(*v1.AdAudienceMember, error) bool) {
			for _, member := range crowd(2000) {
				if !yield(member, nil) {
					return
				}
			}
			yield(nil, broken)
		})
		require.ErrorIs(t, err, broken)
		assert.Empty(t, m.calls)
	})
}

func TestAListTooLongForAnAudienceIsNotSent(t *testing.T) {
	defer telegramads.LimitLists(3)()
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		refused(t, "7", unsupported, replace(t, executor, "7", crowd(5)...))
		assert.Empty(t, m.calls)
		made(t, executor, 3)
	})
}

func TestADeletedAudienceIsMissing(t *testing.T) {
	for _, id := range []string{"999", "not-an-id", "-1", "0", "99999999999999999999"} {
		t.Run(id, func(t *testing.T) {
			eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
				reads(t, executor, id, missing, unspecified)
				answered(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, State: missing}, replace(t, executor, id, crowd(1)...))
				assert.Equal(t, unspecified, remove(t, executor, id))
				answered(t, &v1.ReplaceAdAudienceResponse{State: small}, replace(t, executor, id))
				// What is no ID is not asked for.
				var calls []string
				if id == "999" {
					calls = []string{readCall, readCall, readCall, readCall}
				}
				assert.Equal(t, calls, m.calls)
			})
		})
	}
}

// Should Telegram refuse to read an audience that is not there, the list says whether it is.
func TestARefusedReadingIsSettledByTheList(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		id := made(t, executor, 1)
		m.refusals[readCall] = code("AUDIENCE_ID_INVALID")
		reads(t, executor, "999", missing, unspecified)
		assert.Equal(t, unspecified, remove(t, executor, "999"))
		// But never the code alone.
		reads(t, executor, id, unstated, rejected)
		m.refusals[readCall] = code("SOMETHING_ODD")
		m.refusals[listCall] = code("FLOOD_WAIT_9")
		reads(t, executor, "999", unstated, throttled)
		// An audience that was not read is not said to be missing.
		m.calls = nil
		refused(t, id, throttled, replace(t, executor, id, crowd(1)...))
		assert.Equal(t, []string{readCall, listCall}, m.calls)
		// A status under 500 says no more than 200 does.
		delete(m.refusals, listCall)
		m.refusals[readCall] = failure(400, "AUDIENCE_ID_INVALID")
		reads(t, executor, "999", missing, unspecified)
		// An answer about another audience has not this one.
		m.refusals[readCall] = ok(list{object{"audience_id": 2001, "size": 50, "ads_count": 0}})
		reads(t, executor, "999", missing, unspecified)
	})
}

func TestAnAudienceIsDeleted(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		id := made(t, executor, 2)
		assert.Equal(t, unspecified, remove(t, executor, id))
		assert.Empty(t, m.audiences)
		assert.Equal(t, unspecified, remove(t, executor, id))
		assert.Equal(t, 1, m.count(deleteCall))
		// Telegram does not count the ads of this one.
		id = made(t, executor, 2)
		m.only(t).noCount = true
		assert.Equal(t, unspecified, remove(t, executor, id))
		assert.Empty(t, m.audiences)
	})
}

func TestAnAudienceInUseIsEmptied(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		id := made(t, executor, 2)
		held := m.only(t)
		held.ads = 1
		assert.Equal(t, setup, remove(t, executor, id))
		assert.Empty(t, m.only(t).phones)
		assert.Zero(t, m.count(deleteCall))
		// An ad that began to use it after the first reading.
		replaced(t, executor, id, 2)
		held.ads = 0
		m.deleting = func() { held.ads = 1 }
		assert.Equal(t, setup, remove(t, executor, id))
		assert.Empty(t, m.only(t).phones)
		assert.Equal(t, 1, m.count(deleteCall))
		// The people stay when it cannot be emptied, and the answer says why.
		m.deleting = nil
		replaced(t, executor, id, 2)
		held.ads = 1
		m.refusals[editCall] = code("FLOOD_WAIT_900")
		assert.Equal(t, throttled, remove(t, executor, id))
		assert.Len(t, m.only(t).phones, 2)
		m.refusals[editCall] = code("RESET_PHONES_REQUIRED")
		assert.Equal(t, rejected, remove(t, executor, id))
		assert.Len(t, m.only(t).phones, 2)
	})
}

func TestTheSecondReadingSettlesARefusedDeletion(t *testing.T) {
	for name, tc := range map[string]struct {
		then    func(m *telegram, held *stored)
		want    v1.IssueKind
		numbers int
	}{
		"no ad uses it":  {func(*telegram, *stored) {}, down, 2},
		"an ad uses it":  {func(_ *telegram, held *stored) { held.ads = 1 }, setup, 0},
		"no count":       {func(_ *telegram, held *stored) { held.noCount = true }, setup, 0},
		"it is gone":     {func(m *telegram, _ *stored) { clear(m.audiences) }, unspecified, 0},
		"it is not read": {func(m *telegram, _ *stored) { m.refusals[readCall] = code("FLOOD_WAIT_9") }, throttled, 2},
	} {
		t.Run(name, func(t *testing.T) {
			eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
				id := made(t, executor, 2)
				held := m.only(t)
				m.refusals[deleteCall] = code("SOMETHING_ODD")
				m.deleting = func() { tc.then(m, held) }
				m.calls = nil
				assert.Equal(t, tc.want, remove(t, executor, id))
				numbers := 0
				for held := range maps.Values(m.audiences) {
					numbers += len(held.phones)
				}
				assert.Equal(t, tc.numbers, numbers)
				assert.Equal(t, []string{readCall, deleteCall, readCall}, slices.DeleteFunc(m.calls, func(call string) bool { return call == editCall }))
			})
		})
	}
}

// Only a code that may be about the audience has it read again.
func TestARefusedDeletionIsReadAgainByItsCode(t *testing.T) {
	for name, tc := range map[string]struct {
		reply answer
		want  v1.IssueKind
		reads int
	}{
		"an unknown code":          {code("SOMETHING_ODD"), setup, 2},
		"an invalid request":       {code("AUDIENCE_ID_INVALID"), setup, 2},
		"a missing parameter":      {code("AUDIENCE_ID_REQUIRED"), setup, 2},
		"a status of the request":  {failure(400, "SOMETHING_ODD"), setup, 2},
		"a failure of the service": {failure(500, "SOMETHING_ODD"), down, 1},
		"a status without a code":  {answer{400, `{"ok":false}`}, rejected, 1},
		"still running":            {code("IDEMPOTENT_REQUEST_IN_PROGRESS"), down, 1},
		"too many requests":        {failure(429, "SOMETHING_ODD"), throttled, 1},
		"not a main account":       {code("MAIN_ACCOUNT_REQUIRED"), denied, 1},
		"forbidden":                {answer{status: 403}, denied, 1},
		"disabled":                 {code("RETARGETING_DISABLED"), setup, 1},
	} {
		t.Run(name, func(t *testing.T) {
			eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
				id := made(t, executor, 2)
				held := m.only(t)
				m.calls = nil
				m.refusals[deleteCall] = tc.reply
				m.deleting = func() { held.ads = 1 }
				assert.Equal(t, tc.want, remove(t, executor, id))
				assert.Equal(t, tc.reads, m.count(readCall))
				// Only a reading that finds it in use empties it.
				numbers := 2
				if tc.reads == 2 {
					numbers = 0
				}
				assert.Len(t, held.phones, numbers)
			})
		})
	}
}

func TestADeletionThatWasNotAnsweredChangesNothingElse(t *testing.T) {
	for name, tc := range map[string]struct {
		reply answer
		want  v1.IssueKind
	}{
		"no answer": {answer{}, down},
		"down":      {answer{status: 500}, down},
		"a flood":   {code("FLOOD_WAIT_5"), throttled},
		"the token": {code("ACCESS_TOKEN_INVALID"), invalid},
		"disabled":  {code("RETARGETING_DISABLED"), setup},
	} {
		t.Run(name, func(t *testing.T) {
			eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
				id := made(t, executor, 2)
				m.calls = nil
				m.refusals[deleteCall] = tc.reply
				assert.Equal(t, tc.want, remove(t, executor, id))
				assert.Len(t, m.only(t).phones, 2)
				assert.Equal(t, []string{readCall, deleteCall}, m.calls)
			})
		})
	}
}

func TestAnAnswerToAChangeThatIsNotAboutTheAudienceIsNoAnswer(t *testing.T) {
	for name, result := range map[string]func(id int64) any{
		"null":             func(int64) any { return nil },
		"nothing":          func(int64) any { return object{} },
		"another audience": func(int64) any { return object{"audience_id": 1, "size": 1} },
		"no size":          func(id int64) any { return object{"audience_id": id} },
	} {
		t.Run(name, func(t *testing.T) {
			eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
				id := m.add(audienceName)
				m.refusals[editCall] = ok(result(id))
				external := strconv.FormatInt(id, 10)
				refused(t, external, down, replace(t, executor, external, crowd(1)...))
				assert.Equal(t, []string{readCall, editCall}, m.calls)
			})
		})
	}
}

func TestAnAnswerThatDoesNotSayWhatWasAskedIsAnError(t *testing.T) {
	const id = "2001"
	making := func(t *testing.T, executor adExecutor) error {
		_, err := executor.ReplaceAdAudience(t.Context(), targetOf("", "Other"), listOf(crowd(1)...))
		return err
	}
	reading := func(t *testing.T, executor adExecutor) error {
		_, err := executor.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{Account: account(accountID, credentials()), ExternalId: id, Name: audienceName})
		return err
	}
	deletion := func(t *testing.T, executor adExecutor) error {
		_, err := executor.DeleteAdAudience(t.Context(), &v1.DeleteAdAudienceRequest{Account: account(accountID, credentials()), ExternalId: id, Name: audienceName})
		return err
	}
	found := func(id int) answer {
		return ok(object{"total_count": 1, "audiences": list{object{"audience_id": id, "title": "Other"}}})
	}
	for name, tc := range map[string]struct {
		call  string
		reply answer
		ask   func(t *testing.T, executor adExecutor) error
		calls []string
	}{
		"an audience of no size":        {readCall, ok(list{object{"audience_id": 2001, "ads_count": 0}}), reading, []string{readCall}},
		"audiences of null":             {readCall, ok(nil), reading, []string{readCall}},
		"audiences of null, to delete":  {readCall, ok(nil), deletion, []string{readCall}},
		"a deletion of false":           {deleteCall, ok(false), deletion, []string{readCall, deleteCall}},
		"a made audience of no ID":      {createCall, ok(object{"audience_id": 0, "size": 1}), making, []string{listCall, createCall}},
		"a made audience of a wrong ID": {createCall, ok(object{"audience_id": -1, "size": 1}), making, []string{listCall, createCall}},
		"a found audience of no ID":     {listCall, found(0), making, []string{listCall}},
		"a found audience, a wrong ID":  {listCall, found(-1), making, []string{listCall}},
		"a list of null":                {listCall, ok(object{"total_count": 0, "audiences": nil}), making, []string{listCall}},
		"a list of no total":            {listCall, ok(object{"audiences": list{}}), making, []string{listCall}},
		// A list that never comes to its total leaves nothing said to be missing.
		"a list short of its total": {listCall, ok(object{"total_count": 5, "audiences": list{}}), making, []string{listCall}},
	} {
		t.Run(name, func(t *testing.T) {
			eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
				m.add(audienceName)
				m.refusals[tc.call] = tc.reply
				// The executor keeps the adapter's own error to itself.
				require.ErrorContains(t, tc.ask(t, executor), "failed")
				assert.Equal(t, tc.calls, m.calls)
			})
		})
	}
}
