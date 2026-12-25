package eventbrite

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// The webhook actions, which the reference of one is the kind of.
const (
	orderPlaced   = "order.placed"
	orderRefunded = "order.refunded"
	// An order paid after it was placed is told by an update, which is read as a placing.
	orderUpdated    = "order.updated"
	attendeeUpdated = "attendee.updated"
	checkedIn       = "attendee.checked_in"
	// Eventbrite is reported to name a check-in by the barcode.
	barcodeCheckedIn = "barcode.checked_in"

	tokenParameter = "token"
)

var (
	webhookActions = []string{orderPlaced, orderRefunded, orderUpdated, attendeeUpdated, checkedIn}
	// The address a delivery names. It is never fetched: only the ids in it are taken.
	objectURL = regexp.MustCompile(
		`^https://www\.eventbriteapi\.com/v3/(?:orders/([0-9]{1,19})|events/([0-9]{1,19})/attendees/([0-9]{1,19}))/?$`)
	attendeeReference = regexp.MustCompile(`^([0-9]{1,19})/([0-9]{1,19})$`)
)

func outcome(value v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: value}
}

// VerifyCallback checks the token of the address, which stands in for the signature Eventbrite does not
// send, and names the record to read. Nothing else of the body is believed.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	want := req.GetSettings()[secretSetting]
	var got string
	if target, err := url.Parse(req.GetUrl()); err == nil {
		got = target.Query().Get(tokenParameter)
	}
	if want == "" || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	var delivery struct {
		APIURL string `json:"api_url"`
		Config struct{ Action string }
	}
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &delivery) != nil || delivery.Config.Action == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	kind := delivery.Config.Action
	if kind == barcodeCheckedIn {
		kind = checkedIn
	}
	// The test delivery of a new webhook among them.
	if !slices.Contains(webhookActions, kind) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	// The delivery id below keeps the action Eventbrite named.
	action := kind
	if kind == orderUpdated {
		kind = orderPlaced
	}
	ids := objectURL.FindStringSubmatch(delivery.APIURL)
	ofOrder := kind == orderPlaced || kind == orderRefunded
	if ids == nil || ofOrder != (ids[1] != "") {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	id := ids[1]
	if !ofOrder {
		id = ids[2] + "/" + ids[3]
	}
	delivered := "eventbrite-" + action + "-" + id
	// An order is placed once. The other changes of a record send the same bytes each time, so only their
	// arrival tells them apart, and the events' own ids cover one accepted twice.
	if action != orderPlaced {
		delivered += "-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	return &v1.VerifyCallbackResponse{
		Outcome:         v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Acknowledgement: &v1.CallbackChallenge{StatusCode: http.StatusOK},
		Result: &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
			NotificationReferences: []*v1.NotificationReference{{Kind: kind, Id: id, DeliveryId: delivered}},
		}},
	}, nil
}

func operations(items []*v1.EventSourceResult, reason string) *v1.ResolveNotificationResponse {
	if len(items) == 0 {
		items = []*v1.EventSourceResult{{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}}}
	}
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{
		Operations: &v1.NotificationOperations{Items: items},
	}}
}

// read gets one record. When it was not read, the resolve's whole answer comes back instead.
func (a *Adapter) read(ctx context.Context, token, path, expand string, into any) (*v1.ResolveNotificationResponse, error) {
	got, err := a.call(ctx, token, http.MethodGet, path, url.Values{"expand": {expand}}, nil, into)
	switch {
	case err != nil:
		return nil, err
	case got.issue() == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED:
		return nil, nil
	// A record of another account, or a deleted one, is refused each time it is asked for.
	case got.issue() == v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED:
		return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{
			Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND,
		}}, nil
	}
	return &v1.ResolveNotificationResponse{Issue: got.issue()}, nil
}

// order reads an order and its tickets, each with the order and its event.
func (a *Adapter) order(ctx context.Context, token, id string) (order, *v1.ResolveNotificationResponse, error) {
	var found order
	answer, err := a.read(ctx, token, "/orders/"+id+"/", "attendees,event", &found)
	if answer != nil || err != nil {
		return order{}, answer, err
	}
	if found.ID != id {
		return order{}, nil, errResponse
	}
	of := found
	of.Attendees = nil
	for i := range found.Attendees {
		found.Attendees[i].Order, found.Attendees[i].Event, found.Attendees[i].OrderID = &of, found.Event, id
	}
	// The same ticket speaks for an address on every read.
	slices.SortFunc(found.Attendees, func(a, b attendee) int { return strings.Compare(a.ID, b.ID) })
	return found, nil, nil
}

// elsewhere tells whether the event belongs to another organization of the token.
func elsewhere(of *event, account string) bool {
	return of != nil && of.OrganizationID != "" && of.OrganizationID != account
}

// eachAddress gives the tickets of each address of an order.
func eachAddress(tickets []attendee) [][]attendee {
	var all [][]attendee
	at := map[string]int{}
	for _, one := range tickets {
		if one.address() == "" {
			continue
		}
		key := strings.ToLower(one.address())
		i, ok := at[key]
		if !ok {
			i, at[key] = len(all), len(all)
			all = append(all, nil)
		}
		all[i] = append(all[i], one)
	}
	return all
}

// ResolveNotification reads the order or the ticket a webhook named, as it stands now.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	ref := req.GetReference()
	ofOrder := ref.GetKind() == orderPlaced || ref.GetKind() == orderRefunded
	ticket := attendeeReference.FindStringSubmatch(ref.GetId())
	if !slices.Contains(webhookActions, ref.GetKind()) || (ofOrder && !objectID.MatchString(ref.GetId())) || (!ofOrder && ticket == nil) {
		return nil, errResponse
	}
	token, issue, err := a.bound(ctx, req.GetCredentials(), req.GetAccountId())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	}
	const another = "the event is another organization's"
	var items []*v1.EventSourceResult
	if ofOrder {
		found, answer, err := a.order(ctx, token, ref.GetId())
		if answer != nil || err != nil {
			return answer, err
		}
		if elsewhere(found.Event, req.GetAccountId()) {
			return operations(nil, another), nil
		}
		var claims, tracks []*v1.EventSourceResult
		for _, tickets := range eachAddress(found.Attendees) {
			var more []*v1.EventSourceResult
			if ref.GetKind() == orderRefunded {
				more, err = canceledBy(tickets)
			} else if i := slices.IndexFunc(tickets, attendee.takesPart); i >= 0 {
				more, err = tickets[i].operations("purchased", purchased, tickets[i].Created)
			}
			if err != nil {
				return nil, err
			}
			for _, one := range more {
				items = append(items, one)
				if one.GetTrack() != nil {
					tracks = append(tracks, one)
				} else {
					claims = append(claims, one)
				}
			}
		}
		// An order of more addresses than fit with their names is reported without them, and past the
		// bound not at all.
		if len(claims)+len(tracks) > integrations.MaxEventSourceOperations {
			items = tracks[:min(len(tracks), integrations.MaxEventSourceOperations)]
		}
		return operations(items, "the order holds nothing to report of a person named by email"), nil
	}
	var one attendee
	answer, err := a.read(ctx, token, "/events/"+ticket[1]+"/attendees/"+ticket[2]+"/", "order,event", &one)
	if answer != nil || err != nil {
		return answer, err
	}
	if one.ID != ticket[2] || !objectID.MatchString(one.OrderID) {
		return nil, errResponse
	}
	if elsewhere(one.Event, req.GetAccountId()) {
		return operations(nil, another), nil
	}
	if one.address() == "" {
		return operations(nil, "the attendee has no email address"), nil
	}
	switch {
	case ref.GetKind() == checkedIn:
		if at := one.checkIn(); !at.IsZero() && one.takesPart() {
			items, err = one.operations("attended", attended, at)
		}
	case one.takesPart():
		items, err = one.operations("purchased", purchased, one.Created)
	case one.canceled():
		// The address may hold another ticket of the order.
		found, answer, readErr := a.order(ctx, token, one.OrderID)
		if answer != nil || readErr != nil {
			return answer, readErr
		}
		for _, tickets := range eachAddress(found.Attendees) {
			if strings.EqualFold(tickets[0].address(), one.address()) {
				items, err = canceledBy(tickets)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	return operations(items, "the ticket holds nothing to report"), nil
}

type webhook struct {
	ID       string
	Endpoint string `json:"endpoint_url"`
	Actions  []string
}

// subscribed tells whether the webhook sends every action.
func (w webhook) subscribed() bool {
	return !slices.ContainsFunc(webhookActions, func(action string) bool {
		return !slices.Contains(w.Actions, action) && (action != checkedIn || !slices.Contains(w.Actions, barcodeCheckedIn))
	})
}

// webhooksAt lists the webhooks of the organization whose address is prefix and a token.
func (a *Adapter) webhooksAt(ctx context.Context, token, organization, prefix string) ([]webhook, v1.CheckIssue, error) {
	var found []webhook
	for at := ""; ; {
		var page struct {
			Webhooks   []webhook
			Pagination pagination
		}
		got, err := a.call(ctx, token, http.MethodGet, "/organizations/"+organization+"/webhooks/", continued(at), nil, &page)
		if err != nil || got.issue() != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return nil, got.issue(), err
		}
		for _, hook := range page.Webhooks {
			secret, ours := strings.CutPrefix(hook.Endpoint, prefix)
			if !ours || strings.Contains(secret, "&") {
				continue
			}
			if !objectID.MatchString(hook.ID) {
				return nil, 0, errResponse
			}
			found = append(found, hook)
		}
		if at, err = page.Pagination.next(at); err != nil || at == "" {
			return found, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, err
		}
	}
}

// SetTopicSubscription keeps one webhook of the ticket actions at the address with a secret token added,
// or removes every one of the address.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	answered := func(issue v1.CheckIssue) (*v1.TopicSubscriptionResponse, error) {
		return &v1.TopicSubscriptionResponse{Issue: issue}, nil
	}
	if req.GetTopicId() != ticketsTopic {
		return answered(v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED)
	}
	token, issue, err := a.bound(ctx, req.GetCredentials(), req.GetAccountId())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	separator := "?"
	if strings.Contains(req.GetUrl(), "?") {
		separator = "&"
	}
	prefix := req.GetUrl() + separator + tokenParameter + "="
	hooks, issue, err := a.webhooksAt(ctx, token, req.GetAccountId(), prefix)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	secret := req.GetVerificationSettings()[secretSetting]
	if secret == "" {
		secret = rand.Text()
	}
	address := prefix + url.QueryEscape(secret)
	kept := false
	for _, hook := range hooks {
		if req.GetActive() && !kept && hook.Endpoint == address && hook.subscribed() {
			kept = true
			continue
		}
		got, err := a.call(ctx, token, http.MethodDelete, "/webhooks/"+hook.ID+"/", nil, nil, nil)
		if err != nil {
			return nil, err
		}
		if got.status != http.StatusNotFound && got.issue() != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return answered(got.issue())
		}
	}
	if !req.GetActive() {
		return answered(v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED)
	}
	response := &v1.TopicSubscriptionResponse{VerificationSettings: map[string]string{secretSetting: secret}}
	if kept {
		return response, nil
	}
	got, err := a.call(ctx, token, http.MethodPost, "/organizations/"+req.GetAccountId()+"/webhooks/", nil,
		map[string]string{"endpoint_url": address, "actions": strings.Join(webhookActions, ",")}, nil)
	if err != nil {
		return nil, err
	}
	response.Issue = got.issue()
	return response, nil
}
