package webhooks_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/webhooks"
	"github.com/samber/lo"
)

const (
	address = "https://example.com/hooks/1"

	done      = v1.IssueKind_ISSUE_KIND_UNSPECIFIED
	setup     = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	later     = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	throttled = v1.IssueKind_ISSUE_KIND_THROTTLED
	denied    = v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
	badKey    = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
	refused   = v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED
)

var errLost = errors.New("no answer")

// desk is a service in memory. It logs each change it is asked for.
type desk struct {
	hooks []webhooks.Hook
	made  int
	log   []string
	// pageSize splits the list, one page when zero.
	pageSize int
	// limit is how many webhooks it holds, without one when zero.
	limit int
	// room is how many may deliver as asked, without a bound when zero.
	room int
	// joins makes a second webhook of an address the same as the first.
	joins bool
	// shows makes the secret readable by itself; written keeps it to the answer of the creation.
	shows, written bool
	deleteFirst    bool
	// fails answers the named call in place of the service. Its key is that of the log, or "list".
	fails map[string]failure
}

type failure struct {
	status int
	kind   v1.IssueKind
	err    error
	// after does what was asked and loses the answer.
	after bool
}

func (f failure) answer() (exchange.Answer, error) {
	if f.err != nil {
		return exchange.Answer{}, f.err
	}
	return exchange.Answer{Status: f.status, Issue: &v1.Issue{Kind: f.kind}}, nil
}

func (d *desk) change(call string, do func() exchange.Answer) (exchange.Answer, error) {
	d.log = append(d.log, call)
	fail, ok := d.fails[call]
	if ok && !fail.after {
		return fail.answer()
	}
	answer := do()
	if ok {
		return fail.answer()
	}
	return answer, nil
}

func (d *desk) at(id string) int {
	return slices.IndexFunc(d.hooks, func(hook webhooks.Hook) bool { return hook.ID == id })
}

func missing() exchange.Answer {
	return exchange.Answer{Status: http.StatusNotFound, Issue: &v1.Issue{Kind: refused}}
}

func secretOf(id string) map[string]string { return map[string]string{"secret": "of " + id} }

func (d *desk) service() webhooks.Service {
	service := webhooks.Service{
		DeleteFirst: d.deleteFirst,
		List: webhooks.Pages(func(_ context.Context, number int) ([]webhooks.Hook, bool, exchange.Answer, error) {
			if fail, ok := d.fails[fmt.Sprintf("list %d", number)]; ok {
				answer, err := fail.answer()
				return nil, false, answer, err
			}
			size := d.pageSize
			if size == 0 {
				size = len(d.hooks) + 1
			}
			from := min((number-1)*size, len(d.hooks))
			to := min(from+size, len(d.hooks))
			return slices.Clone(d.hooks[from:to]), to < len(d.hooks), exchange.Answer{Status: http.StatusOK}, nil
		}),
		Create: func(_ context.Context, hook webhooks.Hook) (webhooks.Hook, exchange.Answer, error) {
			answer, err := d.change("create "+hook.Event, func() exchange.Answer {
				if d.limit != 0 && len(d.hooks) >= d.limit {
					return exchange.Answer{Status: http.StatusBadRequest, Issue: &v1.Issue{Kind: refused}}
				}
				if i := slices.IndexFunc(d.hooks, func(h webhooks.Hook) bool { return h.Address == hook.Address }); d.joins && i >= 0 {
					d.hooks[i].State = webhooks.Right
					hook = d.hooks[i]
					return exchange.Answer{Status: http.StatusOK}
				}
				d.made++
				hook.ID = fmt.Sprintf("new%d", d.made)
				d.hooks = append(d.hooks, hook)
				return exchange.Answer{Status: http.StatusCreated}
			})
			if d.written && answer.Issue == nil && err == nil {
				hook.Settings = secretOf(hook.ID)
			}
			return hook, answer, err
		},
		Update: func(_ context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			return d.change("update "+hook.ID, func() exchange.Answer {
				i := d.at(hook.ID)
				if i < 0 {
					return missing()
				}
				if d.room != 0 && len(d.hooks) > d.room {
					return exchange.Answer{Status: http.StatusBadRequest, Issue: &v1.Issue{Kind: refused}}
				}
				d.hooks[i].State = webhooks.Right
				return exchange.Answer{Status: http.StatusOK}
			})
		},
		Delete: func(_ context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			return d.change("delete "+hook.ID, func() exchange.Answer {
				i := d.at(hook.ID)
				if i < 0 {
					return missing()
				}
				d.hooks = slices.Delete(d.hooks, i, i+1)
				return exchange.Answer{Status: http.StatusNoContent}
			})
		},
	}
	if d.shows {
		service.Settings = func(_ context.Context, id string) (map[string]string, exchange.Answer, error) {
			if fail, ok := d.fails["secret "+id]; ok {
				answer, err := fail.answer()
				return nil, answer, err
			}
			return secretOf(id), exchange.Answer{Status: http.StatusOK}, nil
		}
	}
	return service
}

func hook(id string, state webhooks.State) webhooks.Hook {
	return webhooks.Hook{ID: id, Address: address, State: state}
}

func ofEvent(id, event string) webhooks.Hook {
	return webhooks.Hook{ID: id, Address: address, Event: event}
}

func reconcile(t *testing.T, d *desk, want webhooks.Subscription) *v1.TopicSubscriptionResponse {
	t.Helper()
	if want.Address == "" {
		want.Address = address
	}
	response, err := webhooks.Reconcile(t.Context(), want, d.service())
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestReconcile(t *testing.T) {
	const right, outdated, unfit = webhooks.Right, webhooks.Outdated, webhooks.Unfit
	on, off := webhooks.Subscription{Active: true}, webhooks.Subscription{}
	both := webhooks.Subscription{Active: true, Events: []string{"paid", "refunded"}}
	foreign := webhooks.Hook{ID: "foreign", Address: "https://example.com/hooks/10"}
	var many []webhooks.Hook
	var manyIDs []string
	for i := range 101 {
		id := fmt.Sprintf("foreign%d", i)
		many, manyIDs = append(many, webhooks.Hook{ID: id, Address: foreign.Address}), append(manyIDs, id)
	}
	for name, tc := range map[string]struct {
		desk  desk
		want  webhooks.Subscription
		log   []string
		left  []string
		issue v1.IssueKind
		// secret names the webhook whose secret is answered.
		secret string
	}{
		"nothing there":           {desk{}, on, []string{"create "}, []string{"new1"}, done, ""},
		"as it should be":         {desk{hooks: []webhooks.Hook{foreign, hook("a", right)}}, on, nil, []string{"foreign", "a"}, done, ""},
		"set right":               {desk{hooks: []webhooks.Hook{hook("a", outdated)}}, on, []string{"update a"}, []string{"a"}, done, ""},
		"the best of several":     {desk{hooks: []webhooks.Hook{hook("a", outdated), hook("b", unfit), hook("c", right), hook("d", right)}}, on, []string{"delete d", "delete b", "delete a"}, []string{"c"}, done, ""},
		"replaced without a gap":  {desk{hooks: []webhooks.Hook{hook("a", unfit)}}, on, []string{"create ", "delete a"}, []string{"new1"}, done, ""},
		"replaced with a gap":     {desk{hooks: []webhooks.Hook{hook("a", unfit)}, deleteFirst: true}, on, []string{"delete a", "create "}, []string{"new1"}, done, ""},
		"removed":                 {desk{hooks: []webhooks.Hook{hook("a", right), foreign, hook("b", unfit)}}, off, []string{"delete b", "delete a"}, []string{"foreign"}, done, ""},
		"nothing to remove":       {desk{hooks: []webhooks.Hook{foreign}}, off, nil, []string{"foreign"}, done, ""},
		"one of each event":       {desk{hooks: []webhooks.Hook{ofEvent("a", "refunded"), ofEvent("b", "refunded"), ofEvent("c", "shipped")}}, both, []string{"create paid", "delete c", "delete b"}, []string{"a", "new1"}, done, ""},
		"on a later page":         {desk{hooks: []webhooks.Hook{foreign, {ID: "second", Address: foreign.Address}, hook("a", right), hook("b", right)}, pageSize: 1}, on, []string{"delete b"}, []string{"foreign", "second", "a"}, done, ""},
		"no room for another":     {desk{hooks: []webhooks.Hook{hook("a", unfit)}, limit: 1}, on, []string{"create ", "delete a", "create "}, []string{"new1"}, done, ""},
		"no room at all":          {desk{hooks: []webhooks.Hook{foreign}, limit: 1}, on, []string{"create "}, []string{"foreign"}, setup, ""},
		"joined to the present":   {desk{hooks: []webhooks.Hook{hook("a", unfit)}, joins: true}, on, []string{"create "}, []string{"a"}, done, ""},
		"secret of a new one":     {desk{shows: true}, on, []string{"create "}, []string{"new1"}, done, "new1"},
		"secret of a present one": {desk{hooks: []webhooks.Hook{hook("a", right)}, shows: true}, on, nil, []string{"a"}, done, "a"},
		"secret shown only once":  {desk{hooks: []webhooks.Hook{hook("a", unfit)}, written: true}, on, []string{"create ", "delete a"}, []string{"new1"}, done, "new1"},
		"no secret on removal":    {desk{hooks: []webhooks.Hook{hook("a", right)}, shows: true}, off, []string{"delete a"}, nil, done, ""},

		"gone before the update": {desk{hooks: []webhooks.Hook{hook("a", outdated)}, fails: map[string]failure{"update a": {status: 404, kind: refused}}}, on,
			[]string{"update a", "create "}, []string{"a", "new1"}, done, ""},
		"gone before its secret": {desk{hooks: []webhooks.Hook{hook("a", right)}, shows: true, fails: map[string]failure{"secret a": {status: 410, kind: refused}}}, on,
			[]string{"create "}, []string{"a", "new1"}, done, "new1"},
		"gone before the removal": {desk{hooks: []webhooks.Hook{hook("a", right), hook("b", right)}, fails: map[string]failure{"delete b": {status: 410, kind: refused}}}, off,
			[]string{"delete b", "delete a"}, []string{"b"}, done, ""},
		"secret beside a failed removal": {desk{hooks: []webhooks.Hook{hook("a", right), hook("b", right)}, shows: true, fails: map[string]failure{"delete b": {status: 500, kind: later}}}, on,
			[]string{"delete b"}, []string{"a", "b"}, later, "a"},
		"secret beside a failed update": {desk{hooks: []webhooks.Hook{hook("a", outdated)}, shows: true, fails: map[string]failure{"update a": {err: errLost}}}, on,
			[]string{"update a"}, []string{"a"}, later, "a"},
		"secret not shown yet": {desk{shows: true, fails: map[string]failure{"secret new1": {status: 404, kind: refused}}}, on,
			[]string{"create "}, []string{"new1"}, later, ""},
		"creation without an answer": {desk{hooks: []webhooks.Hook{hook("a", unfit)}, fails: map[string]failure{"create ": {err: errLost, after: true}}}, on,
			[]string{"create "}, []string{"a", "new1"}, later, ""},
		"address refused": {desk{fails: map[string]failure{"create ": {status: 422, kind: refused}}}, on, []string{"create "}, nil, setup, ""},
		"one in the way that the list does not show": {desk{fails: map[string]failure{"create ": {status: 409, kind: refused}}}, on, []string{"create "}, nil, setup, ""},
		"a 404 that is not of the webhook":           {desk{hooks: []webhooks.Hook{hook("a", right)}, fails: map[string]failure{"delete a": {status: 404, kind: later}}}, off, []string{"delete a"}, []string{"a"}, later, ""},
		"another refusal":                            {desk{fails: map[string]failure{"create ": {status: 405, kind: refused}}}, on, []string{"create "}, nil, refused, ""},
		"read-only key":                              {desk{fails: map[string]failure{"create ": {status: 401, kind: badKey}}}, on, []string{"create "}, nil, denied, ""},
		"gone, which the service explains": {desk{hooks: []webhooks.Hook{hook("a", right)}, fails: map[string]failure{"delete a": {status: 404, kind: setup}}}, off,
			[]string{"delete a"}, []string{"a"}, done, ""},
		"one that cannot be removed": {desk{hooks: []webhooks.Hook{hook("a", right), hook("b", right)}, fails: map[string]failure{"delete b": {status: 403, kind: denied}}}, off,
			[]string{"delete b", "delete a"}, []string{"b"}, denied, ""},
		"throttled removal": {desk{hooks: []webhooks.Hook{hook("a", right), hook("b", right)}, fails: map[string]failure{"delete b": {status: 429, kind: throttled}}}, off,
			[]string{"delete b"}, []string{"a", "b"}, throttled, ""},

		"no room to turn it on": {desk{hooks: []webhooks.Hook{hook("a", outdated), hook("b", unfit)}, room: 1}, on, []string{"update a", "delete b", "update a"}, []string{"a"}, done, ""},
		"update refused":        {desk{hooks: []webhooks.Hook{hook("a", outdated), hook("b", outdated)}, room: 1}, on, []string{"update a"}, []string{"a", "b"}, setup, ""},
		"no room beside a second one of another event set right": {desk{hooks: []webhooks.Hook{
			{ID: "a", Address: address, Event: "paid", State: outdated}, {ID: "b", Address: address, Event: "paid", State: outdated},
		}, limit: 2}, both, []string{"update a", "create refunded", "delete b", "create refunded"}, []string{"a", "new1"}, done, ""},
		"no room beside a second one of another event": {desk{hooks: []webhooks.Hook{ofEvent("a", "refunded"), ofEvent("b", "refunded")}, limit: 2}, both,
			[]string{"create paid", "delete b", "create paid"}, []string{"a", "new1"}, done, ""},
		"unpaid account": {desk{hooks: []webhooks.Hook{hook("a", unfit)}, fails: map[string]failure{"create ": {status: 402, kind: setup}}}, on,
			[]string{"create "}, []string{"a"}, setup, ""},
		"address elsewhere": {desk{hooks: []webhooks.Hook{hook("a", unfit)}, fails: map[string]failure{"create ": {status: 302, kind: setup}}}, on,
			[]string{"create "}, []string{"a"}, setup, ""},
		"listed on two pages":     {desk{hooks: []webhooks.Hook{foreign, hook("a", right), hook("a", right), hook("c", right)}, pageSize: 2}, on, []string{"delete c"}, []string{"foreign", "a", "a"}, done, ""},
		"pages all the same":      {desk{hooks: []webhooks.Hook{hook("a", right), hook("a", right), hook("a", right)}, pageSize: 1}, on, nil, []string{"a", "a", "a"}, refused, ""},
		"without an id elsewhere": {desk{hooks: []webhooks.Hook{{Address: "https://example.com/other"}, hook("a", right)}}, on, nil, []string{"", "a"}, done, ""},

		"list refused": {desk{fails: map[string]failure{"list 1": {status: 401, kind: badKey}}}, on, nil, nil, badKey, ""},
		"half a list makes nothing": {desk{hooks: []webhooks.Hook{hook("a", unfit), hook("b", right)}, pageSize: 1, fails: map[string]failure{"list 2": {status: 500, kind: later}}}, on,
			nil, []string{"a", "b"}, later, ""},
		"half a list is removed": {desk{hooks: []webhooks.Hook{hook("a", right), hook("b", right)}, pageSize: 1, fails: map[string]failure{"list 2": {status: 500, kind: later}}}, off,
			[]string{"delete a"}, []string{"b"}, later, ""},
		"too long a list": {desk{hooks: many, pageSize: 1}, on, nil, manyIDs, refused, ""},
	} {
		t.Run(name, func(t *testing.T) {
			d := &tc.desk
			response := reconcile(t, d, tc.want)
			left := lo.Map(d.hooks, func(hook webhooks.Hook, _ int) string { return hook.ID })
			if response.GetIssue().GetKind() != tc.issue || (response.GetIssue() == nil) != (tc.issue == done) {
				t.Errorf("issue: want %v, got %v", tc.issue, response.GetIssue())
			}
			if !slices.Equal(d.log, tc.log) {
				t.Errorf("changes: want %q, got %q", tc.log, d.log)
			}
			if !slices.Equal(left, tc.left) {
				t.Errorf("left: want %q, got %q", tc.left, left)
			}
			var secret map[string]string
			if tc.secret != "" {
				secret = secretOf(tc.secret)
			}
			if !maps.Equal(response.GetVerificationSettings(), secret) {
				t.Errorf("secret: want %q, got %q", secret, response.GetVerificationSettings())
			}
		})
	}
}

// Whatever step an answer is lost at, the next call ends with one webhook and its secret.
func TestTheNextCallMakesUpForALostAnswer(t *testing.T) {
	for _, call := range []string{"create ", "update a", "delete b", "secret a", "secret new1", "list 1"} {
		for _, after := range []bool{false, true} {
			for _, first := range []webhooks.State{webhooks.Right, webhooks.Outdated, webhooks.Unfit} {
				d := &desk{shows: true, hooks: []webhooks.Hook{hook("a", first), hook("b", webhooks.Unfit)}}
				d.fails = map[string]failure{call: {err: errLost, after: after}}
				want := webhooks.Subscription{Address: address, Active: true}
				_, _ = webhooks.Reconcile(t.Context(), want, d.service())
				d.fails = nil
				response := reconcile(t, d, want)
				if response.GetIssue() != nil || len(d.hooks) != 1 || response.GetVerificationSettings()["secret"] != "of "+d.hooks[0].ID {
					t.Errorf("%q lost (done: %v), first %v: left %v, answered %v", call, after, first, d.hooks, response)
				}
			}
		}
	}
}

func TestTheSecretInTheAddress(t *testing.T) {
	want := webhooks.Subscription{Active: true, Token: webhooks.Token{Name: "token", Secret: "present"}}
	d := &desk{hooks: []webhooks.Hook{
		{ID: "without", Address: address}, {ID: "earlier", Address: "https://example.com/hooks/1?token=earlier"},
		{ID: "rewritten", Address: "https://EXAMPLE.com:443/hooks/1/?token=present"},
		{ID: "foreign", Address: "https://example.com/hooks/10?token=present"},
		{ID: "another", Address: "https://example.com/hooks/1?shop=2&token=present"},
	}}
	if response := reconcile(t, d, want); response.GetIssue() != nil || strings.Join(d.log, ", ") != "delete earlier, delete without" {
		t.Errorf("answered %v after %q", response, d.log)
	}
	d = &desk{}
	reconcile(t, d, want)
	if got := d.hooks[0].Address; got != "https://example.com/hooks/1?token=present" {
		t.Errorf("made at %q", got)
	}
	// The secret is not needed to remove.
	want.Active, want.Token.Secret = false, ""
	if reconcile(t, d, want); len(d.hooks) != 0 {
		t.Errorf("left %v", d.hooks)
	}
}

func TestAFailedListIsAnError(t *testing.T) {
	for name, d := range map[string]*desk{
		"no answer":            {fails: map[string]failure{"list 1": {err: errLost}}},
		"no id at our address": {hooks: []webhooks.Hook{{Address: address}}},
	} {
		if response, err := webhooks.Reconcile(t.Context(), webhooks.Subscription{Address: address, Active: true}, d.service()); err == nil || len(d.log) != 0 {
			t.Errorf("%s: answered %v after %q", name, response, d.log)
		}
	}
}

// A webhook whose secret is never shown is replaced, not joined by another on every call.
func TestAServiceThatShowsNoSecretDoesNotFillUp(t *testing.T) {
	d := &desk{}
	service := d.service()
	service.Settings = func(context.Context, string) (map[string]string, exchange.Answer, error) {
		return nil, exchange.Answer{Status: http.StatusOK}, nil
	}
	for range 3 {
		response, err := webhooks.Reconcile(t.Context(), webhooks.Subscription{Address: address, Active: true}, service)
		if err != nil || response.GetIssue().GetKind() != later || len(d.hooks) != 1 {
			t.Fatalf("answered %v, %v with %v", response, err, d.hooks)
		}
	}
}

// What was read of a list that takes too long is still removed.
func TestASlowListLeavesTimeToRemove(t *testing.T) {
	d := &desk{hooks: []webhooks.Hook{hook("a", webhooks.Right), hook("b", webhooks.Right)}, pageSize: 1}
	service := d.service()
	list := service.List
	service.List = func(ctx context.Context, cursor string) ([]webhooks.Hook, string, exchange.Answer, error) {
		if cursor != "" {
			<-ctx.Done()
			return nil, "", exchange.Answer{}, ctx.Err()
		}
		return list(ctx, cursor)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	response, err := webhooks.Reconcile(ctx, webhooks.Subscription{Address: address}, service)
	if err != nil || response.GetIssue().GetKind() != later || !slices.Equal(d.log, []string{"delete a"}) {
		t.Errorf("answered %v, %v after %q", response, err, d.log)
	}
}

// A service that never answers a change leaves time to answer with the secret already known.
func TestTheAnswerHasTimeLeft(t *testing.T) {
	d := &desk{shows: true, hooks: []webhooks.Hook{hook("a", webhooks.Outdated)}}
	service := d.service()
	service.Update = func(ctx context.Context, _ webhooks.Hook) (exchange.Answer, error) {
		<-ctx.Done()
		return exchange.Answer{}, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	response, err := webhooks.Reconcile(ctx, webhooks.Subscription{Address: address, Active: true}, service)
	if err != nil || ctx.Err() != nil || response.GetIssue().GetKind() != later || response.GetVerificationSettings()["secret"] != "of a" {
		t.Errorf("answered %v, %v; the context: %v", response, err, ctx.Err())
	}
}
