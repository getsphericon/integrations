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
)

func number(i int) string { return fmt.Sprintf("+1415%07d", i) }

func crowd(count int) []*v1.AdAudienceMember {
	members := make([]*v1.AdAudienceMember, count)
	for i := range members {
		members[i] = &v1.AdAudienceMember{Phone: number(i)}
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

func replaceNamed(t *testing.T, executor adExecutor, id, name string, members ...*v1.AdAudienceMember) *v1.ReplaceAdAudienceResponse {
	t.Helper()
	response, err := executor.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{
		Account:    &v1.Account{ProviderId: telegramads.ID, SettingsVersion: telegramads.SettingsVersion, Id: accountID, Access: integrations.ByCredentials(credentials())},
		ExternalId: id, Name: name,
	}, list(members...))
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func replace(t *testing.T, executor adExecutor, id string, members ...*v1.AdAudienceMember) *v1.ReplaceAdAudienceResponse {
	t.Helper()
	return replaceNamed(t, executor, id, audienceName, members...)
}

func made(t *testing.T, executor adExecutor, count int) string {
	t.Helper()
	response := replace(t, executor, "", crowd(count)...)
	if response.GetState() != ready || response.GetIssue().GetKind() != unspecified || response.GetExternalId() == "" {
		t.Fatalf("made %v", response)
	}
	return response.GetExternalId()
}

func read(t *testing.T, executor adExecutor, id string) *v1.ReadAdAudienceResponse {
	t.Helper()
	response, err := executor.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{
		Account:    &v1.Account{ProviderId: telegramads.ID, SettingsVersion: telegramads.SettingsVersion, Id: accountID, Access: integrations.ByCredentials(credentials())},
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
		Account:    &v1.Account{ProviderId: telegramads.ID, SettingsVersion: telegramads.SettingsVersion, Id: accountID, Access: integrations.ByCredentials(credentials())},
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

func TestAListBecomesAnAudienceOfPhoneHashes(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		response := replace(t, executor, "",
			&v1.AdAudienceMember{Email: "ann@example.com", Phone: "+14155550100"},
			&v1.AdAudienceMember{Phone: "+79999999999"},
			&v1.AdAudienceMember{Email: "bob@example.com"},
			&v1.AdAudienceMember{Email: "carol@example.com", Phone: "555-0100"})
		if response.GetMembersSent() != 2 || response.GetState() != ready {
			t.Fatalf("made %v", response)
		}
		held := m.only()
		// The digits with the country code, and no plus.
		want := []string{hashed("14155550100"), hashed("79999999999")}
		slices.Sort(want)
		if got := slices.Sorted(maps.Keys(held.phones)); held.title != audienceName || !slices.Equal(got, want) {
			t.Errorf("%q holds %v", held.title, got)
		}
		if state := read(t, executor, response.GetExternalId()).GetState(); state != ready {
			t.Errorf("reads %v", state)
		}
		// Another list takes the place of this one under the same ID, which ads name.
		if next := replace(t, executor, response.GetExternalId(), crowd(3)...); next.GetExternalId() != response.GetExternalId() || next.GetState() != ready {
			t.Fatalf("replaced %v", next)
		}
		if phones := m.only().phones; len(phones) != 3 || phones[hashed("79999999999")] || m.count(createCall) != 1 {
			t.Errorf("holds %v", phones)
		}
	})
}

func TestALongListGoesInBatches(t *testing.T) {
	for count, want := range map[int][]int{10_000: {10_000}, 10_001: {10_000, 1}, 25_001: {10_000, 10_000, 5001}} {
		eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
			id := made(t, executor, 1)
			response := replace(t, executor, id, crowd(count)...)
			if response.GetMembersSent() != int64(count) || !slices.Equal(m.batches, want) || len(m.only().phones) != count {
				t.Fatalf("made %v in batches of %v", response, m.batches)
			}
		})
	}
}

func TestAnAudienceOfAnEmptyListIsEmptiedAndKept(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		nobody := &v1.AdAudienceMember{Email: "ann@example.com"}
		if short := replace(t, executor, "", nobody); short.GetState() != small || short.GetExternalId() != "" || m.made != 0 {
			t.Errorf("made %v of nobody", short)
		}
		id := made(t, executor, 3)
		m.only().ads = 1
		for _, external := range []string{id, ""} {
			replace(t, executor, id, crowd(3)...)
			short := replace(t, executor, external, nobody)
			if short.GetState() != small || short.GetExternalId() != id || short.GetIssue().GetKind() != unspecified || len(m.only().phones) != 0 {
				t.Errorf("answers %v, holds %v", short, m.only().phones)
			}
		}
		if state := read(t, executor, id).GetState(); state != small {
			t.Errorf("reads %v", state)
		}
		m.refusals[editCall] = code("ACCESS_DENIED")
		if kept := replace(t, executor, id); kept.GetIssue().GetKind() != denied || kept.GetExternalId() != id {
			t.Errorf("answers %v", kept)
		}
	})
}

// A size of 0 after a list was sent is not yet counted, as far as the replacement knows.
func TestASizeOfZeroAfterAListIsStillProcessing(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		id := made(t, executor, 1)
		m.edit = func(int) (*answer, bool) {
			return new(ok(map[string]any{"audience_id": m.made + 2000, "title": audienceName, "size": 0})), false
		}
		if response := replace(t, executor, id, crowd(1)...); response.GetState() != processing || response.GetExternalId() != id {
			t.Errorf("answers %v", response)
		}
	})
}

func TestAnAudienceIsFoundByItsTitle(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		for i := range 25 {
			m.add(fmt.Sprintf("%s %d", audienceName, i))
		}
		m.add("buyers fixture")
		id := m.add(audienceName)
		// Should Telegram answer a part of the list, the rest is asked for.
		m.pageSize = 10
		if response := replace(t, executor, "", crowd(1)...); response.GetExternalId() != strconv.FormatInt(id, 10) || m.count(createCall) != 0 || m.count(listCall) != 3 {
			t.Errorf("answers %v after %v", response, m.calls)
		}
	})
}

func TestALongNameIsCutToATitleOfItsOwn(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		long := strings.Repeat("Покупатели ", 10)
		first := replaceNamed(t, executor, "", long+"1", crowd(1)...)
		second := replaceNamed(t, executor, "", long+"2", crowd(1)...)
		if first.GetExternalId() == second.GetExternalId() || len(m.audiences) != 2 {
			t.Fatalf("two names share an audience: %v, %v", first, second)
		}
		// The same name finds its audience again.
		if again := replaceNamed(t, executor, "", long+"1", crowd(2)...); again.GetExternalId() != first.GetExternalId() || len(m.audiences) != 2 {
			t.Errorf("answers %v", again)
		}
		// 50 bytes are left beside the mark: two words of 21 bytes, and four letters of two bytes.
		sum := sha256.Sum256([]byte(long + "1"))
		parsed, _ := strconv.ParseInt(first.GetExternalId(), 10, 64)
		if want := long[:42] + "Поку" + " #" + hex.EncodeToString(sum[:])[:12]; m.audiences[parsed].title != want {
			t.Errorf("titled %q, not %q", m.audiences[parsed].title, want)
		}
		// Bytes count, not characters, and no letter is cut in half.
		cyrillic := replaceNamed(t, executor, "", "a"+strings.Repeat("ы", 33), crowd(1)...)
		parsed, _ = strconv.ParseInt(cyrillic.GetExternalId(), 10, 64)
		if title := m.audiences[parsed].title; len(title) != 63 || !strings.HasPrefix(title, "a"+strings.Repeat("ы", 24)+" #") {
			t.Errorf("titled %q", title)
		}
		exact := strings.Repeat("ы", 32)
		id := replaceNamed(t, executor, "", exact, crowd(1)...).GetExternalId()
		if parsed, _ = strconv.ParseInt(id, 10, 64); m.audiences[parsed].title != exact {
			t.Errorf("titled %q", m.audiences[parsed].title)
		}
	})
}

func TestAMakingWhoseAnswerWasLostMakesOneAudience(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		m.lost[createCall] = true
		if lost := replace(t, executor, "", crowd(1)...); lost.GetIssue().GetKind() != down || lost.GetExternalId() != "" {
			t.Fatalf("answers %v", lost)
		}
		if len(m.audiences) != 1 || m.count(createCall) != 3 || m.keysSent[0] != m.keysSent[2] {
			t.Errorf("%d audiences stand after %v", len(m.audiences), m.keysSent)
		}
		clear(m.lost)
		made(t, executor, 1)
		m.only()
		// Another call draws another key.
		clear(m.audiences)
		made(t, executor, 1)
		if m.keysSent[len(m.keysSent)-1] == m.keysSent[0] {
			t.Error("a key is used again")
		}
	})
}

func TestAnAudienceIsMadeOfTheFirstBatch(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		m.refusals[editCall] = code("ACCESS_DENIED")
		cut := replace(t, executor, "", crowd(10_001)...)
		if cut.GetIssue().GetKind() != denied || !slices.Equal(m.created, []int{10_000}) || len(m.only().phones) != 10_000 {
			t.Errorf("answers %v after a creation of %v", cut, m.created)
		}
		clear(m.refusals)
		clear(m.audiences)
		made(t, executor, 3)
		if !slices.Equal(m.batches, []int{3}) || len(m.only().phones) != 3 {
			t.Errorf("filled in %v", m.batches)
		}
		clear(m.audiences)
		m.refusals[createCall] = code("ADD_PHONES_REQUIRED")
		if refused := replace(t, executor, "", crowd(1)...); refused.GetIssue().GetKind() != rejected || refused.GetExternalId() != "" {
			t.Errorf("answers %v", refused)
		}
	})
}

func TestACallThatRunsOutOfTimeNamesTheAudience(t *testing.T) {
	m := newTelegram(t)
	id := strconv.FormatInt(m.add(audienceName), 10)
	m.stall = func(call string) bool { return call == editCall }
	registry := executor.NewRegistry()
	if err := registry.Register(telegramads.New(&http.Client{Transport: m})); err != nil {
		t.Fatal(err)
	}
	target := &v1.AdAudienceTarget{
		Account:    &v1.Account{ProviderId: telegramads.ID, SettingsVersion: telegramads.SettingsVersion, Id: accountID, Access: integrations.ByCredentials(credentials())},
		ExternalId: id, Name: audienceName,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	response, err := registry.ReplaceAdAudience(ctx, target, list(crowd(1)...))
	if err != nil || response.GetIssue().GetKind() != down || response.GetExternalId() != id {
		t.Errorf("answers %v, %v", response, err)
	}
	// A caller that cancels gets an error.
	cancelled, stop := context.WithCancel(t.Context())
	defer stop()
	time.AfterFunc(100*time.Millisecond, stop)
	if response, err := registry.ReplaceAdAudience(cancelled, target, list(crowd(1)...)); !errors.Is(err, context.Canceled) {
		t.Errorf("answers %v, %v", response, err)
	}
}

func TestAListOfAMillionIsTheLongest(t *testing.T) {
	m := newTelegram(t)
	id := strconv.FormatInt(m.add(audienceName), 10)
	m.refusals[editCall] = code("ACCESS_DENIED")
	adapter := telegramads.New(&http.Client{Transport: m})
	for count, want := range map[int]v1.IssueKind{1_000_000: denied, 1_000_001: unsupported} {
		response, err := adapter.AdAudiences.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, ExternalId: id, Name: audienceName},
			func(yield func(*v1.AdAudienceMember, error) bool) {
				for i := range count {
					if !yield(&v1.AdAudienceMember{Phone: number(i)}, nil) {
						return
					}
				}
			})
		if err != nil || response.GetIssue().GetKind() != want {
			t.Errorf("%d people answer %v, %v", count, response, err)
		}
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
		"a lost answer":             {nil, true, 1, 2, unspecified},
		"two lost answers":          {nil, true, 2, 3, unspecified},
		"three lost answers":        {nil, true, 3, 3, down},
		"unavailable twice":         {&answer{502, "<html>"}, false, 2, 3, unspecified},
		"a cut answer":              {&answer{200, `{"ok":true,"result":`}, false, 1, 2, unspecified},
		"three cut answers":         {&answer{200, `{"ok":true,"result":`}, false, 3, 3, down},
		"the first still runs":      {new(code("IDEMPOTENT_REQUEST_IN_PROGRESS")), false, 1, 2, unspecified},
		"a flood wait":              {new(code("FLOOD_WAIT_60")), false, 4, 5, unspecified},
		"a wait named by the limit": {&answer{429, ""}, false, 1, 2, unspecified},
		"a long flood wait":         {new(code("FLOOD_WAIT_61")), false, 1, 1, throttled},
		"a flood without end":       {new(code("FLOOD_WAIT_1")), false, 100, 11, throttled},
		"a flood of no length":      {new(code("FLOOD_WAIT_soon")), false, 1, 1, throttled},
		"a refusal":                 {new(code("ACCESS_DENIED")), false, 1, 1, denied},
		"an unknown code":           {new(code("SOMETHING_ODD")), false, 1, 1, down},
		"too many numbers":          {new(code("ADD_PHONES_TOO_MANY")), false, 1, 1, rejected},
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
				last := 1
				if tc.want != unspecified {
					last = 0
				}
				if response.GetIssue().GetKind() != tc.want || response.GetExternalId() != id || sent[2] != tc.sent || sent[3] != last {
					t.Fatalf("answers %v after %v", response, sent)
				}
				// A repeat of a lost answer must not count the batch twice against the one that resets.
				if tc.want == unspecified && len(m.only().phones) != 20_001 {
					t.Errorf("holds %d numbers", len(m.only().phones))
				}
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
		if cut.GetIssue().GetKind() != throttled || cut.GetExternalId() == "" || cut.GetState() != 0 || len(m.only().phones) != 10_000 {
			t.Fatalf("answers %v", cut)
		}
		m.edit = nil
		if again := replace(t, executor, "", crowd(15_000)...); again.GetExternalId() != cut.GetExternalId() || len(m.only().phones) != 15_000 {
			t.Errorf("answers %v", again)
		}
	})
}

func TestAWaitThatOutlastsTheCallIsNotWaited(t *testing.T) {
	defer telegramads.Hurry(time.Millisecond, time.Second, time.Minute)()
	m := newTelegram(t)
	id := strconv.FormatInt(m.add(audienceName), 10)
	m.refusals[editCall] = code("FLOOD_WAIT_30")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	response, err := telegramads.New(&http.Client{Transport: m}).AdAudiences.ReplaceAdAudience(ctx, &v1.AdAudienceTarget{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, ExternalId: id, Name: audienceName}, list(crowd(1)...))
	if err != nil || response.GetIssue().GetKind() != throttled || m.count(editCall) != 1 {
		t.Errorf("answers %v, %v after %d requests", response, err, m.count(editCall))
	}
}

func TestAPauseEndsWithTheCall(t *testing.T) {
	defer telegramads.Hurry(time.Millisecond, time.Second, time.Minute)()
	m := newTelegram(t)
	id := strconv.FormatInt(m.add(audienceName), 10)
	m.refusals[editCall] = code("FLOOD_WAIT_30")
	// A context without a deadline, which only its cancel ends.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	time.AfterFunc(100*time.Millisecond, cancel)
	_, err := telegramads.New(&http.Client{Transport: m}).AdAudiences.ReplaceAdAudience(ctx, &v1.AdAudienceTarget{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, ExternalId: id, Name: audienceName}, list(crowd(1)...))
	if !errors.Is(err, context.Canceled) || m.count(editCall) != 1 {
		t.Errorf("%v after %d requests", err, m.count(editCall))
	}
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
		if response := replace(t, executor, id, crowd(2)...); response.GetIssue().GetKind() != unspecified || stalled != 2 {
			t.Errorf("answers %v after %d requests", response, stalled)
		}
	})
}

func TestAListThatBreaksOffChangesNothing(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		broken := errors.New("the list broke off")
		_, err := executor.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{
			Account: &v1.Account{ProviderId: telegramads.ID, SettingsVersion: telegramads.SettingsVersion, Id: accountID, Access: integrations.ByCredentials(credentials())}, Name: audienceName,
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

func TestAListTooLongForAnAudienceIsNotSent(t *testing.T) {
	defer telegramads.LimitLists(3)()
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		if long := replace(t, executor, "7", crowd(4)...); long.GetIssue().GetKind() != unsupported || long.GetExternalId() != "7" || len(m.calls) != 0 {
			t.Errorf("answers %v after %v", long, m.calls)
		}
		made(t, executor, 3)
	})
}

func TestADeletedAudienceIsMissing(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		for _, id := range []string{"999", "not-an-id", "-1"} {
			if reading := read(t, executor, id); reading.GetState() != missing || reading.GetIssue().GetKind() != unspecified {
				t.Errorf("%s reads %v", id, reading)
			}
			if response := replace(t, executor, id, crowd(1)...); response.GetState() != missing || response.GetExternalId() != id {
				t.Errorf("%s is replaced: %v", id, response)
			}
			if issue := remove(t, executor, id); issue != unspecified {
				t.Errorf("%s is deleted: %v", id, issue)
			}
			if short := replace(t, executor, id); short.GetState() != small || short.GetExternalId() != "" || short.GetIssue().GetKind() != unspecified {
				t.Errorf("%s is emptied: %v", id, short)
			}
		}
		if m.count(createCall) != 0 || m.count(editCall) != 0 {
			t.Errorf("changed something: %v", m.calls)
		}

		// Should Telegram refuse to read an audience that is not there, the list says whether it is.
		id := made(t, executor, 1)
		m.refusals[readCall] = code("AUDIENCE_ID_INVALID")
		if reading := read(t, executor, "999"); reading.GetState() != missing {
			t.Errorf("reads %v", reading)
		}
		if issue := remove(t, executor, "999"); issue != unspecified {
			t.Errorf("a deletion answers %v", issue)
		}
		// But never the code alone.
		if reading := read(t, executor, id); reading.GetState() != 0 || reading.GetIssue().GetKind() != rejected {
			t.Errorf("reads %v", reading)
		}
		m.refusals[readCall] = code("SOMETHING_ODD")
		m.refusals[listCall] = code("FLOOD_WAIT_9")
		if reading := read(t, executor, "999"); reading.GetState() != 0 || reading.GetIssue().GetKind() != throttled {
			t.Errorf("reads %v", reading)
		}
		// A status under 500 says no more than 200 does.
		delete(m.refusals, listCall)
		m.refusals[readCall] = answer{400, code("AUDIENCE_ID_INVALID").body}
		if reading := read(t, executor, "999"); reading.GetState() != missing {
			t.Errorf("reads %v", reading)
		}
	})
}

func TestAnAudienceIsDeleted(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		id := made(t, executor, 2)
		if issue := remove(t, executor, id); issue != unspecified || len(m.audiences) != 0 {
			t.Errorf("answers %v, %d audiences stand", issue, len(m.audiences))
		}
		if issue := remove(t, executor, id); issue != unspecified {
			t.Errorf("again answers %v", issue)
		}
	})
}

func TestAnAudienceInUseIsEmptied(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		id := made(t, executor, 2)
		m.only().ads = 1
		if issue := remove(t, executor, id); issue != setup || len(m.only().phones) != 0 || m.count(deleteCall) != 0 {
			t.Errorf("answers %v after %v", issue, m.calls)
		}
		// An ad that began to use it after the first reading.
		replace(t, executor, id, crowd(2)...)
		m.only().ads = 0
		m.deleting = func() { m.only().ads = 1 }
		if issue := remove(t, executor, id); issue != setup || len(m.only().phones) != 0 || m.count(deleteCall) != 1 {
			t.Errorf("answers %v, holds %v", issue, m.only().phones)
		}
		// The people stay when it cannot be emptied, and the answer says why.
		m.deleting = nil
		replace(t, executor, id, crowd(2)...)
		m.only().ads = 1
		m.refusals[editCall] = code("FLOOD_WAIT_900")
		if issue := remove(t, executor, id); issue != throttled || len(m.only().phones) != 2 {
			t.Errorf("answers %v", issue)
		}
		m.refusals[editCall] = code("RESET_PHONES_REQUIRED")
		if issue := remove(t, executor, id); issue != rejected || len(m.only().phones) != 2 {
			t.Errorf("a refused emptying answers %v", issue)
		}
	})
}

func TestTheSecondReadingSettlesARefusedDeletion(t *testing.T) {
	for name, tc := range map[string]struct {
		then    func(m *telegram)
		want    v1.IssueKind
		numbers int
	}{
		"no ad uses it":  {func(*telegram) {}, down, 2},
		"an ad uses it":  {func(m *telegram) { m.only().ads = 1 }, setup, 0},
		"no count":       {func(m *telegram) { m.only().noCount = true }, setup, 0},
		"it is gone":     {func(m *telegram) { clear(m.audiences) }, unspecified, 0},
		"it is not read": {func(m *telegram) { m.refusals[readCall] = code("FLOOD_WAIT_9") }, throttled, 2},
	} {
		t.Run(name, func(t *testing.T) {
			eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
				id := made(t, executor, 2)
				m.refusals[deleteCall] = code("SOMETHING_ODD")
				m.deleting = func() { tc.then(m) }
				issue := remove(t, executor, id)
				numbers := 0
				for _, held := range m.audiences {
					numbers += len(held.phones)
				}
				if issue != tc.want || numbers != tc.numbers {
					t.Errorf("answers %v, holds %d numbers after %v", issue, numbers, m.calls)
				}
			})
		})
	}
}

// Only a code that may be about the audience has it read again.
func TestARefusedDeletionIsReadAgainByItsCode(t *testing.T) {
	coded := func(status int, name string) answer { return answer{status, code(name).body} }
	for name, tc := range map[string]struct {
		reply answer
		want  v1.IssueKind
		reads int
	}{
		"an unknown code":          {code("SOMETHING_ODD"), setup, 2},
		"an invalid request":       {code("AUDIENCE_ID_INVALID"), setup, 2},
		"a missing parameter":      {code("AUDIENCE_ID_REQUIRED"), setup, 2},
		"a status of the request":  {coded(400, "SOMETHING_ODD"), setup, 2},
		"a failure of the service": {coded(500, "SOMETHING_ODD"), down, 1},
		"a status without a code":  {answer{400, `{"ok":false}`}, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, 1},
		"still running":            {code("IDEMPOTENT_REQUEST_IN_PROGRESS"), down, 1},
		"too many requests":        {coded(429, "SOMETHING_ODD"), throttled, 1},
		"not a main account":       {code("MAIN_ACCOUNT_REQUIRED"), denied, 1},
		"forbidden":                {answer{status: 403}, denied, 1},
		"disabled":                 {code("RETARGETING_DISABLED"), setup, 1},
	} {
		t.Run(name, func(t *testing.T) {
			eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
				id := made(t, executor, 2)
				m.calls = nil
				m.refusals[deleteCall] = tc.reply
				m.deleting = func() { m.only().ads = 1 }
				if issue := remove(t, executor, id); issue != tc.want || m.count(readCall) != tc.reads {
					t.Errorf("answers %v after %v", issue, m.calls)
				}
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
				m.refusals[deleteCall] = tc.reply
				if issue := remove(t, executor, id); issue != tc.want || len(m.only().phones) != 2 || m.count(deleteCall) != 1 {
					t.Errorf("answers %v after %v", issue, m.calls)
				}
			})
		})
	}
}

func TestAnAnswerThatDoesNotSayWhatWasAskedIsNoAnswer(t *testing.T) {
	m := newTelegram(t)
	adapter := telegramads.New(&http.Client{Transport: m})
	id := strconv.FormatInt(m.add(audienceName), 10)
	parsed, _ := strconv.ParseInt(id, 10, 64)
	for _, reply := range []answer{ok(nil), ok(map[string]any{}), ok(map[string]any{"audience_id": 1, "size": 1}), ok(map[string]any{"audience_id": parsed})} {
		m.refusals = map[string]answer{editCall: reply}
		response, err := adapter.AdAudiences.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, ExternalId: id, Name: audienceName}, list(crowd(1)...))
		if err != nil || response.GetIssue().GetKind() != down || response.GetExternalId() != id || response.GetState() != 0 {
			t.Errorf("%s answers %v, %v", reply.body, response, err)
		}
	}
	m.refusals = map[string]answer{readCall: ok([]any{map[string]any{"audience_id": parsed, "ads_count": 0}})}
	if response, err := adapter.AdAudiences.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, ExternalId: id}); err == nil {
		t.Errorf("an audience of no size is read: %v", response)
	}
	for _, none := range []int{0, -1} {
		m.refusals = map[string]answer{createCall: ok(map[string]any{"audience_id": none, "size": 1})}
		if response, err := adapter.AdAudiences.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, Name: "Other"}, list(crowd(1)...)); err == nil {
			t.Errorf("an audience %d is made: %v", none, response)
		}
		m.refusals = map[string]answer{listCall: ok(map[string]any{"total_count": 1, "audiences": []any{map[string]any{"audience_id": none, "title": "Other"}}})}
		if response, err := adapter.AdAudiences.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, Name: "Other"}, list(crowd(1)...)); err == nil {
			t.Errorf("an audience %d is found: %v", none, response)
		}
	}
	m.refusals = map[string]answer{readCall: ok(nil)}
	if response, err := adapter.AdAudiences.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, ExternalId: id}); err == nil {
		t.Errorf("null is read: %v", response)
	}
	m.refusals = map[string]answer{deleteCall: ok(false)}
	if response, err := adapter.AdAudiences.DeleteAdAudience(t.Context(), &v1.DeleteAdAudienceRequest{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, ExternalId: id}); err == nil {
		t.Errorf("false is a deletion: %v", response)
	}
	// A list that never comes to its total leaves nothing said to be missing.
	m.refusals = map[string]answer{listCall: ok(map[string]any{"total_count": 5, "audiences": []any{}})}
	if response, err := adapter.AdAudiences.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, Name: "Other"}, list(crowd(1)...)); err == nil {
		t.Errorf("answers %v", response)
	}
}
