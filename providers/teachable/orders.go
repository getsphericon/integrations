package teachable

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/billing"
)

var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)

// transaction is one charge as the API lists it, with sums in the smallest unit of its currency.
type transaction struct {
	ID            int64
	UserID        int64  `json:"user_id"`
	PricingPlanID int64  `json:"pricing_plan_id"`
	CreatedAt     string `json:"created_at"`
	PurchasedAt   string `json:"purchased_at"`
	FinalPrice    int64  `json:"final_price"`
	Tax           int64  `json:"tax_charge"`
	Currency      string
	Status        string
	Refunded      int64  `json:"amount_refunded"`
	RefundedAt    string `json:"refunded_at"`
}

type transactionPage struct {
	Transactions []transaction
	Meta         struct {
		NumberOfPages int `json:"number_of_pages"`
	}
}

// paid tells whether money was received, whatever was returned afterwards.
func (t transaction) paid() bool {
	return t.Status == "paid" && t.FinalPrice+t.Tax > 0 && t.FinalPrice >= 0
}

func digits(currency string) int {
	switch currency {
	case "BIF", "CLP", "DJF", "GNF", "ISK", "JPY", "KMF", "KRW", "PYG", "RWF", "UGX", "VND", "VUV", "XAF", "XOF", "XPF":
		return 0
	case "BHD", "IQD", "JOD", "KWD", "LYD", "OMR", "TND":
		return 3
	}
	return 2
}

func moment(value string) (time.Time, bool) {
	at, err := time.Parse(time.RFC3339Nano, value)
	return at.UTC(), err == nil
}

// purchased is when the charge was paid: the later of its two times, as a charge of a recurring plan
// can carry the purchase's time and was made when it was created.
func (t transaction) purchased() (time.Time, bool) {
	at, ok := moment(t.PurchasedAt)
	if created, dated := moment(t.CreatedAt); dated && (!ok || created.After(at)) {
		return created, true
	}
	return at, ok
}

// catalog keeps what one page or one resolution has read of the school, so that a record named by
// several transactions is read once.
type catalog struct {
	a       *Adapter
	key     string
	users   map[int64]*user
	plans   map[int64]*plan
	courses map[int64]string
}

type plan struct {
	Name     string
	CourseID int64 `json:"course_id"`
}

// catalog starts with the user already read to bind the key.
func (a *Adapter) catalog(key string, owner *user) *catalog {
	return &catalog{a: a, key: key, users: map[int64]*user{owner.ID: owner}, plans: map[int64]*plan{}, courses: map[int64]string{}}
}

// record reads one record and tells whether it is there.
func (c *catalog) record(ctx context.Context, path string, output any) (bool, v1.CheckIssue, error) {
	status, issue, err := c.a.get(ctx, c.key, path, nil, output)
	if err == nil && status == http.StatusNotFound {
		return false, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	}
	return issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, issue, err
}

// user is nil when there is none of that id.
func (c *catalog) user(ctx context.Context, id int64) (*user, v1.CheckIssue, error) {
	if found, ok := c.users[id]; ok {
		return found, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	}
	found := new(user)
	present, issue, err := c.record(ctx, "/v1/users/"+strconv.FormatInt(id, 10), found)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return nil, issue, err
	}
	if !present {
		found = nil
	} else if found.ID != id {
		return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
	}
	c.users[id] = found
	return found, issue, nil
}

// line is what was bought: the course of the pricing plan. Teachable tells a plan of a course alone,
// so another is named by the plan's id.
func (c *catalog) line(ctx context.Context, t transaction, buyer *user, price string) (*v1.OrderLine, v1.CheckIssue, error) {
	line := &v1.OrderLine{Quantity: "1", UnitPrice: price}
	if t.PricingPlanID <= 0 {
		return line, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	}
	line.VariantId = strconv.FormatInt(t.PricingPlanID, 10)
	found, ok := c.plans[t.PricingPlanID]
	if !ok {
		var reply struct {
			Plan plan `json:"pricing_plan"`
		}
		present, issue, err := c.record(ctx, "/v1/pricing_plans/"+line.VariantId, &reply)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return nil, issue, err
		}
		if present {
			found = &reply.Plan
		}
		c.plans[t.PricingPlanID] = found
	}
	if found == nil {
		return line, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	}
	line.Name = found.Name
	if found.CourseID <= 0 {
		return line, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	}
	line.ProductId = strconv.FormatInt(found.CourseID, 10)
	name, ok := c.courses[found.CourseID]
	// The buyer's own record names the course, so it is read only when the record does not.
	if at := slices.IndexFunc(buyer.Courses, func(e enrollment) bool { return e.CourseID == found.CourseID }); !ok && at >= 0 {
		name, ok = buyer.Courses[at].CourseName, buyer.Courses[at].CourseName != ""
	}
	if !ok {
		var reply struct{ Course struct{ Name string } }
		_, issue, err := c.record(ctx, "/v1/courses/"+line.ProductId, &reply)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return nil, issue, err
		}
		name = reply.Course.Name
		c.courses[found.CourseID] = name
	}
	if name != "" {
		line.Name = name
	}
	return line, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// unfit is why the contract cannot have the transaction, or unspecified.
func (t transaction) unfit() v1.SkippedRecordReason {
	_, dated := t.purchased()
	switch currency := strings.ToUpper(t.Currency); {
	case t.ID <= 0 || !dated || currency == "" || t.Refunded < 0:
		return v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
	case !currencyCode.MatchString(currency):
		return v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE
	}
	return v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNSPECIFIED
}

// order is a paid transaction that fits, as it stands now.
func (c *catalog) order(ctx context.Context, t transaction, buyer *user) (*v1.Order, v1.CheckIssue, error) {
	paidAt, _ := t.purchased()
	currency := strings.ToUpper(t.Currency)
	decimals := digits(currency)
	line, issue, err := c.line(ctx, t, buyer, string(billing.Decimal(t.FinalPrice, decimals)))
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return nil, issue, err
	}
	updated := paidAt
	refunded, wasDated := moment(t.RefundedAt)
	for _, value := range []string{t.CreatedAt, t.RefundedAt} {
		if at, ok := moment(value); ok && at.After(updated) {
			updated = at
		}
	}
	id := strconv.FormatInt(t.ID, 10)
	order := &v1.Order{
		ExternalId: id, OccurredAt: paidAt.Format(time.RFC3339Nano), UpdatedAt: updated.Format(time.RFC3339Nano),
		Currency: currency, Total: string(billing.Decimal(t.FinalPrice+t.Tax, decimals)), Email: buyer.Email,
		Lines: []*v1.OrderLine{line},
	}
	// The API keeps one running sum of what was returned, so it is one refund that may grow.
	if t.Refunded > 0 {
		if !wasDated {
			refunded = updated
		}
		order.Refunds = []*v1.OrderRefund{{
			ExternalId: id, OccurredAt: refunded.Format(time.RFC3339Nano), Total: string(billing.Decimal(t.Refunded, decimals)),
		}}
	}
	return order, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}
