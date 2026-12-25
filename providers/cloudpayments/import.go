package cloudpayments

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/billing"
)

const (
	// pageSize is what CloudPayments lists at a time.
	pageSize = 100
	// refundReads bounds the payments read for their refunds in one call, to stay within its time.
	refundReads = 20
	// since is earlier than any payment there can be: the listing needs a start.
	since = "2010-01-01T00:00:00Z"
	// The type of an operation. The reference shows none for a refund, which is told by the payment it
	// names instead.
	paymentType = 0
	payoutType  = 2
	isoLayout   = "2006-01-02T15:04:05"
)

// transaction is one operation as the API tells it, its times in UTC.
type transaction struct {
	PublicID string      `json:"PublicId"`
	ID       json.Number `json:"TransactionId"`
	Amount   json.Number
	Currency string
	Email    string
	Status   string
	Type     *int
	Test     *bool       `json:"TestMode"`
	Original json.Number `json:"OriginalTransactionId"`
	Created  string      `json:"CreatedDateIso"`
	Auth     string      `json:"AuthDateIso"`
	Confirm  string      `json:"ConfirmDateIso"`
	// CardLastFour is set for a payment made by card.
	CardLastFour string
}

// payment tells whether money was received by the operation. One that does not say it is not a test
// is not taken for real.
func (t transaction) payment() bool {
	return t.Type != nil && *t.Type == paymentType && !t.reversal() && t.Status == "Completed" && t.Test != nil && !*t.Test
}

// reversal tells whether the operation returns the money of an earlier one.
func (t transaction) reversal() bool {
	return transactionID.MatchString(t.Original.String()) && (t.Type == nil || *t.Type != payoutType)
}

// occurred is when the money moved: at the confirmation, which a two-stage payment can have long
// after it was made.
func (t transaction) occurred() (time.Time, bool) {
	if at, ok := moment(t.Confirm); ok {
		return at, true
	}
	return moment(t.Created)
}

func moment(value string) (time.Time, bool) {
	at, err := time.ParseInLocation(isoLayout, value, time.UTC)
	return at, err == nil
}

// order is the paid order of a payment, or the reason the contract cannot have it.
func (t transaction) order() (*v1.Order, v1.SkippedRecordReason) {
	occurred, ok := t.occurred()
	total, positive := money(t.Amount.String())
	if !ok || !positive || !currencyCode.MatchString(t.Currency) || !transactionID.MatchString(t.ID.String()) {
		return nil, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
	}
	return &v1.Order{
		ExternalId: t.ID.String(), OccurredAt: occurred.Format(time.RFC3339Nano), UpdatedAt: occurred.Format(time.RFC3339Nano),
		Currency: t.Currency, Total: total, Email: strings.TrimSpace(t.Email),
	}, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNSPECIFIED
}

// transaction reads one operation of the site. found is false when the site has none of that id.
func (a *Adapter) transaction(ctx context.Context, s site, id string) (out transaction, issue v1.CheckIssue, found bool, err error) {
	reply, status, err := a.call(ctx, s, "/payments/get", map[string]json.Number{"TransactionId": json.Number(id)})
	if err != nil {
		return out, issue, false, err
	}
	if issue = billing.StatusIssue(status); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return out, issue, false, nil
	}
	if !reply.Success {
		// Only this answer says the site has no such operation.
		if reply.Message != "Not found" {
			issue = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
		}
		return out, issue, false, nil
	}
	if json.Unmarshal(reply.Model, &out) != nil || out.ID.String() != id || out.PublicID != "" && out.PublicID != s.publicID {
		return out, issue, false, errResponse
	}
	return out, issue, true, nil
}

// position is where the next call starts: a page of the listing, and the row of it.
func position(checkpoint []byte) (page, row int) {
	// A checkpoint that cannot be read starts over, which the caller's ids make harmless.
	if _, err := fmt.Sscanf(string(checkpoint), "%d:%d", &page, &row); err != nil || page < 1 || row < 0 || row >= pageSize {
		return 1, 0
	}
	return page, row
}

// ReadImportPage lists the payments created before events were received, the oldest first, so that a
// payment made while it runs moves no other. CloudPayments lists by creation only, so the stream reads
// no changes. A refund is listed by itself and is reported with its payment.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	window := req.GetWindow()
	before, err := time.Parse(time.RFC3339Nano, window.GetOccurredBefore())
	if req.GetStreamId() != paymentsStream || err != nil || window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	s, ok := siteOf(req.GetCredentials())
	if !ok {
		return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS}, nil
	}
	page, row := position(req.GetCheckpoint())
	reply, status, err := a.call(ctx, s, "/v2/payments/list", map[string]any{
		"CreatedDateGte": since, "CreatedDateLte": before.UTC().Format(time.RFC3339), "PageNumber": page,
	})
	if err != nil {
		return nil, err
	}
	issue := billing.StatusIssue(status)
	if status == http.StatusOK && !reply.Success {
		issue = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, nil
	}
	var rows []transaction
	if json.Unmarshal(reply.Model, &rows) != nil || len(rows) > pageSize {
		return nil, errResponse
	}
	out := &v1.ReadImportPageResponse{}
	add := func(order *v1.Order) {
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{
			Event: &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: order}},
		}})
	}
	skip := func(id string, reason v1.SkippedRecordReason) {
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
			Skipped: &v1.SkippedRecord{ExternalId: id, Reason: reason},
		}})
	}
	reads := 0
	for ; row < len(rows); row++ {
		current := rows[row]
		if occurred, ok := current.occurred(); ok && !occurred.Before(before) {
			continue
		}
		switch {
		case current.reversal():
			if current.Status != "Completed" || current.Test == nil || *current.Test {
				continue
			}
			// A refund is of a payment listed earlier, on this page or one before it.
			index := slices.IndexFunc(rows, func(t transaction) bool { return t.ID == current.Original })
			var original transaction
			if index >= 0 {
				original = rows[index]
			} else {
				if reads == refundReads {
					out.Checkpoint = fmt.Appendf(nil, "%d:%d", page, row)
					return out, nil
				}
				reads++
				found := false
				original, issue, found, err = a.transaction(ctx, s, current.Original.String())
				if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
					return &v1.ReadImportPageResponse{Issue: issue}, err
				}
				if !found {
					skip(current.ID.String(), v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID)
					continue
				}
			}
			original.Email = cmp.Or(strings.TrimSpace(original.Email), strings.TrimSpace(current.Email))
			if !original.payment() || original.Email == "" {
				continue
			}
			order, reason := original.order()
			total, positive := money(current.Amount.String())
			made, ok := current.occurred()
			if order == nil || !positive || !ok || !transactionID.MatchString(current.ID.String()) {
				skip(current.ID.String(), cmp.Or(reason, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID))
				continue
			}
			order.UpdatedAt = made.Format(time.RFC3339Nano)
			order.Refunds = []*v1.OrderRefund{{ExternalId: current.ID.String(), OccurredAt: order.UpdatedAt, Total: total}}
			add(order)
		case current.payment():
			// A payment without an email address names nobody.
			if strings.TrimSpace(current.Email) == "" {
				continue
			}
			order, reason := current.order()
			if order == nil {
				skip(current.ID.String(), reason)
				continue
			}
			add(order)
		}
	}
	if len(rows) < pageSize {
		out.Complete = true
		return out, nil
	}
	out.Checkpoint = fmt.Appendf(nil, "%d:%d", page+1, 0)
	return out, nil
}
