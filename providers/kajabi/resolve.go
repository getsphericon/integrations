package kajabi

import (
	"cmp"
	"context"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/billing"
)

type customer struct {
	Name  string
	Email string
}

type purchase struct {
	Status        string
	PaymentType   string `json:"payment_type"`
	Amount        *int64 `json:"amount_in_cents"`
	Currency      string
	Plan          string `json:"plan_name"`
	Quantity      int64
	Replaced      string `json:"replaced_purchase_id"`
	PaymentsMade  *int64 `json:"multipay_payments_made"`
	PaymentsTotal int64  `json:"payment_plan_total_payments"`
	TrialEndsAt   string `json:"trial_end_at"`
	Coupon        string `json:"coupon_code"`
	CreatedAt     string `json:"created_at"`
}

// recurring tells a subscription or a payment plan.
func (p purchase) recurring() bool {
	return p.PaymentType == "subscription" || p.PaymentsTotal > 0 || p.PaymentsMade != nil
}

// The reads can be behind the webhooks, so a purchase not completed yet is read again for this long.
// The caller's attempts end a little later.
const readDelay = 5 * time.Minute

type transaction struct {
	Action    string
	State     string
	Amount    int64 `json:"amount_in_cents"`
	Currency  string
	CreatedAt string `json:"created_at"`
}

// resolution is one read of the record a reference names.
type resolution struct {
	a     *Adapter
	ctx   context.Context
	token string
	site  string
	// stop is what to answer when a read ends the resolution.
	stop *v1.ResolveNotificationResponse
	err  error
}

var notFound = v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND

// read gets the path and tells whether to go on.
func (r *resolution) read(path string, query url.Values, output any) bool {
	status, issue, err := r.a.read(r.ctx, r.token, path, query, output)
	switch {
	case err != nil:
		r.err = err
	case status == 404:
		r.stop = &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: notFound}}
	case issue != nil:
		r.stop = &v1.ResolveNotificationResponse{Issue: issue}
	default:
		return true
	}
	return false
}

func (r *resolution) ignore(reason string) { r.stop = billing.Ignore(reason) }

// elsewhere tells whether the record names another site than the account's. One that names none is
// not another's.
func (r *resolution) elsewhere(record resource) bool {
	site := record.related("site")
	return site != "" && site != r.site
}

// person reads the customer, who must not be of another site and must have an email address. A
// customer's record that names no site is asked of its contact.
func (r *resolution) person(id string) (customer, bool) {
	var found document
	var person customer
	if !recordID.MatchString(id) {
		r.ignore("the record names no customer")
		return person, false
	}
	if !r.read("/v1/customers/"+id, nil, &found) {
		return person, false
	}
	if found.Data.attributes(&person) != nil {
		r.err = errResponse
		return person, false
	}
	other := r.elsewhere(found.Data)
	if contact := found.Data.related("contact"); found.Data.related("site") == "" && recordID.MatchString(contact) {
		var of document
		if !r.read("/v1/contacts/"+contact, nil, &of) && !r.gone() {
			return person, false
		}
		other = r.elsewhere(of.Data)
	}
	switch {
	case other:
		r.ignore("the customer belongs to another site")
	case person.Email == "":
		r.ignore("the customer has no email address")
	default:
		return person, true
	}
	return person, false
}

// gone tells that the last read found nothing, and lets the resolution go on.
func (r *resolution) gone() bool {
	if r.stop.GetIgnored() != notFound {
		return false
	}
	r.stop = nil
	return true
}

// offer adds the offer's id and title. One that is gone is left without a title.
func (r *resolution) offer(id string, properties map[string]any) bool {
	if !recordID.MatchString(id) {
		return true
	}
	properties["offerId"] = id
	var found document
	var offer struct {
		Title string
	}
	if !r.read("/v1/offers/"+id, nil, &found) {
		return r.gone()
	}
	if r.elsewhere(found.Data) {
		r.ignore("the offer belongs to another site")
		return false
	}
	if found.Data.attributes(&offer) == nil && offer.Title != "" {
		properties["offerName"] = offer.Title
	}
	return true
}

// digits: MGA has a minor unit that is not a hundredth in use, and payment services count it in whole units.
var digits = billing.Digits{"MGA": 0}

// setAmounts gives the properties a sum in the currency's main unit under the names. Kajabi states sums in
// cents and does not say how it counts a currency without them, so such a sum is left out.
func setAmounts(properties map[string]any, cents int64, currency string, names ...string) {
	if places, _ := digits.Of(currency); places != 2 {
		return
	}
	for _, name := range names {
		digits.Set(properties, name, cents, currency)
	}
}

// ResolveNotification reads the record a delivery named. What it records is what Kajabi says now,
// and an occurrence is dated by the record's own time.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	kind, id := req.GetReference().GetKind(), req.GetReference().GetId()
	course, person, isCourse := strings.Cut(id, ":")
	switch {
	case (kind == purchaseEvent || kind == paymentEvent) && recordID.MatchString(id):
	case (kind == startedEvent || kind == completedEvent) && isCourse && recordID.MatchString(course) && recordID.MatchString(person):
	default:
		return nil, errResponse
	}
	token, issue, err := a.authorize(ctx, req.GetAccount().GetCredentials().GetValues())
	if err == nil && issue == nil {
		issue, err = a.bound(ctx, token, req.GetAccount().GetId())
	}
	if err != nil || issue != nil {
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	}
	r := &resolution{a: a, ctx: ctx, token: token, site: req.GetAccount().GetId()}
	var fact billing.Fact
	switch kind {
	case purchaseEvent:
		fact = r.purchase(id)
	case paymentEvent:
		fact = r.payment(id)
	default:
		fact = r.progress(kind, course, person)
	}
	if r.err != nil {
		return nil, r.err
	}
	if r.stop != nil {
		return r.stop, nil
	}
	return billing.Record(fact)
}

func (r *resolution) purchase(id string) (fact billing.Fact) {
	var found document
	var p purchase
	if !r.read("/v1/purchases/"+id, nil, &found) {
		return fact
	}
	if found.Data.attributes(&p) != nil {
		r.err = errResponse
		return fact
	}
	at, dated := moment(p.CreatedAt)
	switch {
	case !dated:
		r.err = errResponse
	case p.Status == "initialized" && time.Since(at) < readDelay:
		r.stop = &v1.ResolveNotificationResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}
	case p.Status == "failed" || p.Status == "initialized":
		r.ignore("the purchase was not completed")
	}
	if r.stop != nil || r.err != nil {
		return fact
	}
	person, ok := r.person(found.Data.related("customer"))
	if !ok {
		return fact
	}
	properties := map[string]any{"purchaseId": id}
	if !r.offer(found.Data.related("offer"), properties) {
		return fact
	}
	set := func(name, value string) {
		if value != "" {
			properties[name] = value
		}
	}
	set("currency", p.Currency)
	set("plan", p.Plan)
	set("couponCode", p.Coupon)
	// The list price of what was bought, not the money received, which a payment reports.
	if p.Amount != nil {
		setAmounts(properties, *p.Amount, p.Currency, "unitAmount")
	}
	if p.Quantity > 0 {
		properties["quantity"] = p.Quantity
	}
	// One name for one occurrence, whichever of these a later read would make of the purchase.
	fact = billing.Fact{ID: "purchase:" + id, At: at, Action: "Offer Purchased", Email: person.Email, Name: person.Name, Properties: properties}
	if !p.recurring() {
		return fact
	}
	fact.Action, _ = billing.Action(billing.Started)
	if p.Replaced != "" {
		fact.Action, _ = billing.Action(billing.Changed)
		properties["replacedPurchaseId"] = p.Replaced
	}
	properties["subscriptionId"] = id
	if p.PaymentsTotal > 0 {
		properties["paymentPlanPayments"] = p.PaymentsTotal
	}
	properties["status"] = "active"
	if end, ok := moment(p.TrialEndsAt); ok {
		properties["trialEndsAt"] = end.Format(time.RFC3339)
		if end.After(at) {
			properties["status"] = "trialing"
		}
	}
	return fact
}

// payment is money received: a charge that succeeded, one-off or recurring.
func (r *resolution) payment(id string) (fact billing.Fact) {
	var found struct {
		Data     resource
		Included []resource
	}
	var t transaction
	if !r.read("/v1/transactions/"+id, url.Values{"include": {"customer,purchases"}}, &found) {
		return fact
	}
	if found.Data.attributes(&t) != nil {
		r.err = errResponse
		return fact
	}
	at, dated := moment(t.CreatedAt)
	switch {
	case t.State != "succeeded" || t.Amount <= 0 || !slices.Contains([]string{"charge", "subscribe", "subscription_charge"}, t.Action):
		r.ignore("the transaction is not money received")
		return fact
	case !dated:
		r.err = errResponse
		return fact
	}
	person, ok := r.person(found.Data.related("customer"))
	if !ok {
		return fact
	}
	// Kajabi documents USD as the currency of a transaction that names none.
	currency := cmp.Or(t.Currency, "USD")
	properties := map[string]any{"invoiceId": id, "currency": currency}
	setAmounts(properties, t.Amount, currency, "total", "amountPaid")
	// Only a payment of one purchase names one offer.
	if purchases := found.Data.relatedMany("purchases"); len(purchases) == 1 {
		properties["purchaseId"] = purchases[0]
		if t.Action != "charge" {
			properties["subscriptionId"] = purchases[0]
		}
		for _, item := range found.Included {
			if item.Type == "purchases" && item.ID == purchases[0] && !r.offer(item.related("offer"), properties) {
				return fact
			}
		}
	}
	action, _ := billing.Action(billing.Paid)
	return billing.Fact{ID: billing.Paid + ":" + id, At: at, Action: action, Email: person.Email, Name: person.Name, Properties: properties}
}

// progress reads the member's progress in the course. A start is dated by the first lesson
// completed and a completion by the last.
func (r *resolution) progress(kind, course, member string) (fact billing.Fact) {
	var found struct {
		Data []resource
	}
	query := url.Values{"filter[product_id]": {course}, "filter[customer_id]": {member}}
	if !r.read("/v1/course_progress", query, &found) {
		return fact
	}
	var progress struct {
		Customer  int64 `json:"customer_id"`
		Done      int64 `json:"completed_lessons"`
		Completed bool
		Lessons   []struct {
			CompletedAt string `json:"completed_at"`
		}
	}
	if len(found.Data) == 0 {
		r.stop = &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: notFound}}
		return fact
	}
	if found.Data[0].attributes(&progress) != nil || strconv.FormatInt(progress.Customer, 10) != member {
		r.err = errResponse
		return fact
	}
	var at time.Time
	for _, lesson := range progress.Lessons {
		done, ok := moment(lesson.CompletedAt)
		if ok && (at.IsZero() || (kind == startedEvent && done.Before(at)) || (kind == completedEvent && done.After(at))) {
			at = done
		}
	}
	switch {
	case at.IsZero() || progress.Done == 0:
		r.ignore("no lesson of the course is completed")
		return fact
	case kind == completedEvent && !progress.Completed:
		r.ignore("the course is not completed")
		return fact
	}
	person, ok := r.person(member)
	if !ok {
		return fact
	}
	var read document
	var values struct {
		Title string
	}
	if !r.read("/v1/courses/"+course, nil, &read) {
		return fact
	}
	if r.elsewhere(read.Data) {
		r.ignore("the course belongs to another site")
		return fact
	}
	properties := map[string]any{"courseId": course}
	if read.Data.attributes(&values) == nil && values.Title != "" {
		properties["courseName"] = values.Title
	}
	action := "Course Started"
	if kind == completedEvent {
		action = "Course Completed"
	}
	return billing.Fact{ID: kind + ":" + course + ":" + member, At: at, Action: action, Email: person.Email, Name: person.Name, Properties: properties}
}
