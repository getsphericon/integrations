package getcourse

import (
	"math/big"
	"regexp"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

var (
	// GetCourse writes a time without a zone; it is read as Moscow time.
	zone     = time.FixedZone("MSK", 3*60*60)
	currency = regexp.MustCompile(`^[A-Z]{3}$`)
	// A separator of one or two digits is the decimal one; of three it could be a thousands one.
	amount = regexp.MustCompile(`^[0-9]{1,15}(?:[.,][0-9]{1,2})?$`)
	spaces = strings.NewReplacer(" ", "", "\u00a0", "", "\u202f", "")
)

// ordersRead reads the deals paid before a backfill's end, or those whose status changed in a period.
// Both ends of the dates are a day wider than the times, as GetCourse does not say its time zone or
// whether the end of a period is in it.
func ordersRead(window *v1.ImportReadWindow) (read, bool) {
	day := func(at time.Time, add int) string { return at.In(zone).AddDate(0, 0, add).Format(time.DateOnly) }
	from, until := window.GetUpdatedFrom(), window.GetUpdatedUntil()
	if from != "" || until != "" {
		start, err := time.Parse(time.RFC3339Nano, from)
		end, endErr := time.Parse(time.RFC3339Nano, until)
		if err != nil || endErr != nil || end.Before(start) {
			return read{}, false
		}
		return read{export: "deals", filter: "status_changed_at", first: day(start, -1), last: day(end, 1), record: order(time.Time{})}, true
	}
	before, err := time.Parse(time.RFC3339Nano, window.GetOccurredBefore())
	if err != nil {
		return read{}, false
	}
	return read{export: "deals", filter: "payed_at", first: firstDate, last: day(before, 1), record: order(before)}, true
}

func (t table) moment(row []any, title string) (time.Time, bool) {
	value := t.value(row, title)
	for _, layout := range []string{time.DateTime, "2006-01-02 15:04", time.DateOnly} {
		if at, err := time.ParseInLocation(layout, value, zone); err == nil {
			return at.UTC(), true
		}
	}
	return time.Time{}, false
}

// cost is the column of the cost and the currency code in its title, such as "Стоимость, RUB".
func (t table) cost() (int, string) {
	// The first of them, as an additional field of the account may be titled alike.
	column, named := -1, ""
	for title, index := range t.columns {
		if code, ok := strings.CutPrefix(title, "Стоимость, "); ok && currency.MatchString(code) && (column < 0 || index < column) {
			column, named = index, code
		}
	}
	return column, named
}

// money is an amount as a decimal of the contract's form and as a number.
func money(value string) (string, *big.Rat, bool) {
	value = spaces.Replace(value)
	if !amount.MatchString(value) {
		return "", nil, false
	}
	value = strings.Replace(value, ",", ".", 1)
	number, ok := new(big.Rat).SetString(value)
	return value, number, ok
}

// order makes a row of the deals a paid order, leaving out one that is not paid or cost nothing. A
// backfill, which has an end, keeps no order paid at or after it.
func order(before time.Time) func(table, []any) (*v1.ImportOperation, error) {
	return func(t table, row []any) (*v1.ImportOperation, error) {
		column, titled := t.cost()
		if !t.has("ID заказа", "Email", "Статус", "Дата оплаты", "Оплачено") || column < 0 {
			return nil, errResponse
		}
		id := t.value(row, "ID заказа")
		if !recordID.MatchString(id) {
			return skipped("", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID), nil
		}
		cancelled := false
		switch t.value(row, "Статус") {
		case "Завершен", "Завершён", "Ожидаем возврата", "Ожидает возврата":
		case "Отменен", "Отменён", "Ложный":
			cancelled = true
		case "Новый", "В работе", "Ожидаем оплаты", "Ожидает оплаты", "Частично оплачен", "Не подтвержден", "Не подтверждён", "Отложен":
			return nil, nil
		default:
			// A label the adapter does not know could be a paid one.
			return skipped(id, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE), nil
		}
		dated := t.value(row, "Дата оплаты") != ""
		// A cancelled order with no payment was never one.
		if cancelled && !dated {
			return nil, nil
		}
		total, cost, costed := money(text(row, column))
		if costed && cost.Sign() == 0 {
			return nil, nil
		}
		_, received, counted := money(t.value(row, "Оплачено"))
		paid, ok := t.moment(row, "Дата оплаты")
		// The period of a backfill ends at a time, and the export is filtered by whole dates.
		if ok && !before.IsZero() && !paid.Before(before) {
			return nil, nil
		}
		// An order completed by hand with no money is not a paid one.
		if !cancelled && !dated && counted && received.Sign() == 0 {
			return nil, nil
		}
		updated, changed := t.moment(row, "Дата изменения")
		if !changed {
			updated, changed = t.moment(row, "Статус изменен")
		}
		email := t.value(row, "Email")
		if !ok || !changed || !costed || !address(email) || !cancelled && !counted {
			return skipped(id, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID), nil
		}
		// What was returned of a cancelled order is no longer paid, so only another one is held to its cost.
		if !cancelled && received.Cmp(cost) < 0 {
			return skipped(id, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE), nil
		}
		// The column of the cost names one currency and the order another: which the number is in is not told.
		code := t.value(row, "Валюта")
		if code != "" && code != titled {
			return skipped(id, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE), nil
		}
		sent := &v1.Order{
			ExternalId: id, Email: email, Currency: titled, Total: total,
			OccurredAt: paid.Format(time.RFC3339), UpdatedAt: updated.Format(time.RFC3339),
		}
		if cancelled {
			sent.CancelledAt = sent.UpdatedAt
		}
		// The export names what was bought in one text, with no price or quantity of each.
		if name := t.value(row, "Состав заказа"); name != "" {
			sent.Lines = []*v1.OrderLine{{Name: cut(name, maxName), Quantity: "1", UnitPrice: total}}
		}
		return &v1.ImportOperation{Effect: &v1.ImportOperation_Event{
			Event: &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: sent}},
		}}, nil
	}
}
