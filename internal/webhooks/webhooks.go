// Package webhooks brings the webhooks a service has for the address of a subscription to what the
// subscription asks for. An address is one subscription's own, so whatever delivers to it is the
// subscription's too: a webhook an answer was lost for, a second one, one an earlier release made. The
// package keeps one of each event, replaces and removes the others and answers alike for every service.
// An adapter gives the calls of its service and says of each webhook whether it is as it should be. It may
// list only the kinds of webhook it makes, where the service filters by them.
package webhooks

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"google.golang.org/protobuf/proto"
)

// maxPages bounds a list whose service never ends it.
const maxPages = 100

// answerReserve is the time the writes leave for the answer, which may carry a secret that only it has.
const answerReserve = time.Second

var errList = errors.New("the list of webhooks cannot be read")

// Subscription is what the service should have.
type Subscription struct {
	// Address is where the caller receives, without the secret.
	Address string
	Active  bool
	// Events are those that take a webhook each. It is empty for a service whose webhook has a list of
	// events: one is kept then.
	Events []string
	// Token is a query parameter that carries the secret of the address to a service that signs nothing.
	Token Token
}

// Token is a parameter added to the address.
type Token struct{ Name, Secret string }

// State is how a webhook stands to what the subscription asks for.
type State int

const (
	// Right needs no change.
	Right State = iota
	// Outdated is set right by Update. An adapter of a service that does not show a webhook's secret
	// gives it to every webhook, so that the secret is written again.
	Outdated
	// Unfit can only be replaced.
	Unfit
)

// Hook is a webhook of the service.
type Hook struct {
	// ID is what the calls of the service name it by. Leave it empty when what the service gave cannot be one:
	// a webhook of the address without an ID fails the list.
	ID      string
	Address string
	// Event is the one it delivers, empty when Subscription.Events is.
	Event string
	State State
	// Settings are the verification settings that the service made for it, where the list or the answer
	// to its creation shows them.
	Settings map[string]string
}

// Service is the calls of one service with the credentials of one account. Each gives the answer as it
// came: this package reads a refusal, and an answer of 404 or 410 for a webhook that is gone.
type Service struct {
	// List reads the page at cursor, which is empty for the first, and names the next, empty after the
	// last. It gives the webhooks of other addresses too, and one that is not the subscription's without an
	// Address: they tell that the list advances. What it gives beside an issue can still be removed. See
	// Pages for pages with numbers.
	List func(ctx context.Context, cursor string) ([]Hook, string, exchange.Answer, error)
	// Create makes a webhook of the Address and the Event it is given, and returns its ID and Settings
	// where a later step needs them.
	Create func(context.Context, Hook) (Hook, exchange.Answer, error)
	// Update sets an Outdated webhook right.
	Update func(context.Context, Hook) (exchange.Answer, error)
	Delete func(context.Context, Hook) (exchange.Answer, error)
	// Settings reads the verification settings of a webhook, for a service that shows them by themselves.
	// Empty ones mean that the webhook has none.
	Settings func(ctx context.Context, id string) (map[string]string, exchange.Answer, error)
	// DeleteFirst is for a service that cannot have the old webhook and the new one of an address at once,
	// or cannot tell them apart when it deletes. Events between the two are lost, so for any other the new
	// one is made first. Write the reason beside it.
	DeleteFirst bool
}

// Pages is the List of a service that numbers its pages from one.
func Pages(page func(ctx context.Context, number int) (hooks []Hook, more bool, answer exchange.Answer, err error)) func(context.Context, string) ([]Hook, string, exchange.Answer, error) {
	return func(ctx context.Context, cursor string) ([]Hook, string, exchange.Answer, error) {
		number := 1
		if cursor != "" {
			var err error
			if number, err = strconv.Atoi(cursor); err != nil {
				return nil, "", exchange.Answer{}, errList
			}
		}
		hooks, more, answer, err := page(ctx, number)
		next := ""
		if more {
			next = strconv.Itoa(number + 1)
		}
		return hooks, next, answer, err
	}
}

// Reconcile makes the service have what want asks for. An error means that nothing was changed. Once a
// change may have been made, every failure is an issue, beside the settings that are known by then.
func Reconcile(ctx context.Context, want Subscription, service Service) (*v1.TopicSubscriptionResponse, error) {
	r := reconciliation{want: want, service: service, answer: &v1.TopicSubscriptionResponse{}}
	unread, err := r.list(ctx)
	if err != nil {
		return nil, err
	}
	// Without the rest of the list a webhook made now could be a second one. What was read can be removed.
	if want.Active && unread != nil {
		r.answer.Issue = unread
		return r.answer, nil
	}
	ctx, cancel := until(ctx, func(left time.Duration) time.Duration { return left - min(answerReserve, left/4) })
	defer cancel()
	if r.answer.Issue = r.write(ctx); r.answer.Issue == nil {
		r.answer.Issue = unread
	}
	return r.answer, nil
}

// until bounds a step by a share of the time that is left, when there is a bound.
func until(ctx context.Context, share func(left time.Duration) time.Duration) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, share(time.Until(deadline)))
}

type reconciliation struct {
	want    Subscription
	service Service
	found   []*entry
	answer  *v1.TopicSubscriptionResponse
}

// entry is a webhook of the address. It is removed unless it is kept.
type entry struct {
	Hook
	kept, gone bool
}

// list finds the webhooks of the address. The issue says why the list was not read to its end.
func (r *reconciliation) list(ctx context.Context) (*v1.Issue, error) {
	part, cancel := until(ctx, func(left time.Duration) time.Duration { return left * 2 / 3 })
	defer cancel()
	seen := make(map[string]bool)
	cursor := ""
	for range maxPages {
		hooks, next, answer, err := r.service.List(part, cursor)
		if err != nil && part.Err() != nil && ctx.Err() == nil {
			return unavailable(), nil
		}
		if err != nil {
			return nil, err
		}
		advances := len(hooks) == 0
		for _, hook := range hooks {
			ours, secret := r.want.delivers(hook.Address)
			if ours && hook.ID == "" {
				return nil, errList
			}
			// The pages shift when a webhook is made between two reads, so one may come twice.
			if hook.ID != "" && seen[hook.ID] {
				continue
			}
			seen[hook.ID], advances = true, true
			if !ours {
				continue
			}
			if secret != r.want.Token.Secret {
				hook.State = Unfit
			}
			r.found = append(r.found, &entry{Hook: hook})
		}
		if answer.Issue != nil || next == "" {
			return answer.Issue, nil
		}
		// A service that takes no notice of the page would be read for ever.
		if next == cursor || !advances {
			break
		}
		cursor = next
	}
	return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED}, nil
}

func (r *reconciliation) write(ctx context.Context) *v1.Issue {
	if !r.want.Active {
		return r.clean(ctx, (*entry).stale)
	}
	events := r.want.Events
	if len(events) == 0 {
		events = []string{""}
	}
	kept := make(map[string]*entry)
	for _, hook := range r.found {
		if hook.State == Unfit || !slices.Contains(events, hook.Event) {
			continue
		}
		best := kept[hook.Event]
		if best != nil && best.State <= hook.State {
			continue
		}
		if best != nil {
			best.kept = false
		}
		hook.kept, kept[hook.Event] = true, hook
	}
	if r.service.DeleteFirst {
		if issue := r.clean(ctx, (*entry).stale); issue != nil {
			return issue
		}
	}
	for _, event := range events {
		if issue := r.keep(ctx, event, kept[event]); issue != nil {
			return issue
		}
	}
	return r.clean(ctx, (*entry).stale)
}

// keep leaves a webhook of the event that is as it should be: the present one, when there is one and it
// can be.
func (r *reconciliation) keep(ctx context.Context, event string, present *entry) *v1.Issue {
	if present != nil {
		if issue := r.use(ctx, present); issue != nil || present.kept {
			return issue
		}
	}
	var made Hook
	_, issue := r.change(ctx, func() (answer exchange.Answer, err error) {
		made, answer, err = r.service.Create(ctx, Hook{Address: r.want.address(), Event: event})
		return answer, err
	})
	if issue != nil {
		return issue
	}
	// A service that joins what is made to a webhook of the address answers with that one.
	for _, hook := range r.found {
		hook.kept = hook.kept || (made.ID != "" && hook.ID == made.ID)
	}
	settings, answer, err := r.settings(ctx, made)
	// A service may show the settings of a new webhook only a moment later. The next call reads them.
	if err == nil && (gone(answer) || (answer.Issue == nil && r.service.Settings != nil && len(settings) == 0)) {
		return unavailable()
	}
	if issue := refusal(answer, err); issue != nil {
		return issue
	}
	r.learn(settings)
	return nil
}

// use sets the webhook right. It is kept no more when it is gone, or is removed for want of settings to
// verify its deliveries with.
func (r *reconciliation) use(ctx context.Context, hook *entry) *v1.Issue {
	settings, answer, err := r.settings(ctx, hook.Hook)
	if hook.missing(answer, err) {
		return nil
	}
	if issue := refusal(answer, err); issue != nil {
		return issue
	}
	if r.service.Settings != nil && len(settings) == 0 {
		// Removed before another is made, so that a service that never shows them does not fill up.
		hook.kept = false
		return r.remove(ctx, hook)
	}
	// The webhook may be in use already, so they are answered also when the change of it fails.
	r.learn(settings)
	if hook.State == Right {
		return nil
	}
	answer, issue := r.change(ctx, func() (exchange.Answer, error) { return r.service.Update(ctx, hook.Hook) })
	if hook.missing(answer, nil) {
		return nil
	}
	if issue == nil {
		hook.State = Right
	}
	return issue
}

// change asks for a change once more after a refusal that another webhook may cause: the service takes no
// second one of the address, or has no room for one more. Only a spare one makes way, since the refusal may
// have another cause.
func (r *reconciliation) change(ctx context.Context, ask func() (exchange.Answer, error)) (exchange.Answer, *v1.Issue) {
	answer, err := ask()
	issue := refusal(answer, err)
	unpaid := answer.Status == http.StatusPaymentRequired
	redirected := answer.Status >= 300 && answer.Status < 400
	if issue.GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED || unpaid || redirected || gone(answer) ||
		!slices.ContainsFunc(r.found, r.spare) {
		return answer, issue
	}
	if issue := r.clean(ctx, r.spare); issue != nil {
		return exchange.Answer{}, issue
	}
	answer, err = ask()
	return answer, refusal(answer, err)
}

func (e *entry) stale() bool { return !e.kept && !e.gone }

// spare says whether the webhook is to go and could not take the place of the kept one.
func (r *reconciliation) spare(hook *entry) bool {
	wanted := hook.Event == "" || slices.Contains(r.want.Events, hook.Event)
	return hook.stale() && (hook.State == Unfit || !wanted || slices.ContainsFunc(r.found, func(other *entry) bool {
		return other.kept && other.State == Right && other.Event == hook.Event
	}))
}

// missing notes the webhook that the service no longer has.
func (e *entry) missing(answer exchange.Answer, err error) bool {
	if err == nil && gone(answer) {
		e.kept, e.gone = false, true
	}
	return e.gone
}

func (r *reconciliation) settings(ctx context.Context, hook Hook) (map[string]string, exchange.Answer, error) {
	if r.service.Settings == nil || len(hook.Settings) != 0 {
		return hook.Settings, exchange.Answer{}, nil
	}
	return r.service.Settings(ctx, hook.ID)
}

func (r *reconciliation) learn(settings map[string]string) {
	if len(settings) == 0 {
		return
	}
	if r.answer.VerificationSettings == nil {
		r.answer.VerificationSettings = make(map[string]string)
	}
	maps.Copy(r.answer.VerificationSettings, settings)
}

// clean removes the webhooks that are to go, the last one first: an id can be a place in the list. One
// that the service refuses to remove leaves none of the others at work.
func (r *reconciliation) clean(ctx context.Context, goes func(*entry) bool) *v1.Issue {
	var refused *v1.Issue
	for _, hook := range slices.Backward(r.found) {
		if !goes(hook) {
			continue
		}
		issue := r.remove(ctx, hook)
		switch issue.GetKind() {
		case v1.IssueKind_ISSUE_KIND_UNSPECIFIED:
		case v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_THROTTLED:
			return issue
		default:
			refused = issue
		}
	}
	return refused
}

func (r *reconciliation) remove(ctx context.Context, hook *entry) *v1.Issue {
	answer, err := r.service.Delete(ctx, hook.Hook)
	if issue := refusal(answer, err); issue != nil && !hook.missing(answer, err) {
		return issue
	}
	hook.gone = true
	return nil
}

// delivers says whether the address is the subscription's and gives the secret it carries.
func (s Subscription) delivers(address string) (ours bool, secret string) {
	if s.Token.Name == "" {
		return address == s.Address, ""
	}
	// A service may write an address it was given another way.
	place, secret := s.split(address)
	own, _ := s.split(s.Address)
	return place == own, secret
}

func (s Subscription) split(address string) (place, secret string) {
	parsed, err := url.Parse(address)
	if err != nil {
		return address, ""
	}
	query := parsed.Query()
	secret = query.Get(s.Token.Name)
	query.Del(s.Token.Name)
	host := strings.TrimSuffix(strings.ToLower(parsed.Host), ":443")
	return parsed.Scheme + "://" + host + strings.TrimSuffix(parsed.EscapedPath(), "/") + "?" + query.Encode(), secret
}

// address is where the service is told to deliver.
func (s Subscription) address() string {
	if s.Token.Name == "" {
		return s.Address
	}
	parsed, err := url.Parse(s.Address)
	if err != nil {
		return s.Address
	}
	query := parsed.Query()
	query.Set(s.Token.Name, s.Token.Secret)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

// gone says that the service no longer has the webhook. An adapter whose service answers 404 while it is out
// of order, or before it is ready, names that with an issue of TEMPORARILY_UNAVAILABLE.
func gone(answer exchange.Answer) bool {
	return (answer.Status == http.StatusNotFound || answer.Status == http.StatusGone) &&
		answer.Issue.GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
}

func unavailable() *v1.Issue {
	return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
}

// refusal is why the service did not do what follows the list. The credentials have just read it, so they
// are good: what they may not do is change it. A request the service takes for wrong names something of
// the account to set right: an address it does not deliver to, too many webhooks, or one in the way that
// the list does not show.
func refusal(answer exchange.Answer, err error) *v1.Issue {
	if err != nil {
		return unavailable()
	}
	issue := proto.CloneOf(answer.Issue)
	switch issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS:
		issue.Kind = v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
	case v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED:
		switch answer.Status {
		case http.StatusBadRequest, http.StatusConflict, http.StatusUnprocessableEntity:
			issue.Kind = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
		}
	}
	return issue
}
