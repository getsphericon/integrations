package getcourse_test

import (
	_ "embed"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

//go:embed testdata/deals.json
var sampleDeals string

func orderRequest(checkpoint []byte) *v1.ReadImportPageRequest {
	req := request("orders", checkpoint)
	req.SyncMode, req.Window = "backfill", &v1.ImportReadWindow{OccurredBefore: "2025-01-01T00:00:00Z"}
	return req
}

func TestPaidOrdersAreRead(t *testing.T) {
	replies := map[string]reply{"deals": {body: started}, "exports/77": {body: sampleDeals}}
	each(t, replies, func(t *testing.T, executor integrations.Executor, service *api) {
		first := page(t, executor, orderRequest(nil))
		if len(service.calls) != 1 || !strings.Contains(service.calls[0], "payed_at%5Bto%5D=2025-01-02") {
			t.Fatalf("calls = %v", service.calls)
		}
		rows := page(t, executor, orderRequest(aged(t, first.GetCheckpoint(), time.Minute)))
		if !rows.GetComplete() || len(rows.GetOperations()) != 3 {
			t.Fatalf("rows = %v", rows)
		}
		paid := rows.GetOperations()[0].GetEvent().GetOrder()
		if paid.GetExternalId() != "501" || paid.GetTotal() != "1990.50" || paid.GetCurrency() != "RUB" ||
			paid.GetOccurredAt() != "2024-03-01T09:00:00Z" || paid.GetUpdatedAt() != "2024-03-02T06:00:00Z" ||
			paid.GetCancelledAt() != "" || paid.GetLines()[0].GetName() != "Cake course" {
			t.Errorf("order = %v", paid)
		}
		cancelled := rows.GetOperations()[1].GetEvent().GetOrder()
		if cancelled.GetCancelledAt() != "2024-03-05T06:00:00Z" || cancelled.GetCurrency() != "RUB" {
			t.Errorf("order = %v", cancelled)
		}
		if rows.GetOperations()[2].GetSkipped().GetExternalId() != "506" {
			t.Errorf("an ambiguous amount = %v", rows.GetOperations()[2])
		}
	})
}

// deal is an export of one order with the given status, payment date, cost, amount paid and currency.
func deal(status, paidAt, cost, paid, code string) string {
	return fmt.Sprintf(`{"success":true,"info":{"fields":["ID заказа","Email","Статус","Дата оплаты","Стоимость, RUB","Оплачено","Валюта","Дата изменения"],
		"items":[["501","laura@example.com",%q,%q,%q,%q,%q,"2024-03-02 09:00:00"]]}}`, status, paidAt, cost, paid, code)
}

func TestWhatIsAPaidOrder(t *testing.T) {
	const at = "2024-03-01 12:00:00"
	const invalid = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
	const unfit = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE
	for name, tc := range map[string]struct {
		row string
		// order says an order is returned, skip why the row is skipped; with neither it is left out.
		order bool
		skip  v1.SkippedRecordReason
	}{
		"paid in full":                 {row: deal("Завершен", at, "100", "100", "RUB"), order: true},
		"paid with no currency of its": {row: deal("Завершен", at, "100", "100", ""), order: true},
		"waiting for a refund":         {row: deal("Ожидаем возврата", at, "100", "100", "RUB"), order: true},
		"another currency":             {row: deal("Завершен", at, "100", "100", "USD"), skip: unfit},
		"paid in part":                 {row: deal("Завершен", at, "100", "50", "RUB"), skip: unfit},
		"an unknown status":            {row: deal("Доставлен", at, "100", "100", "RUB"), skip: unfit},
		"no payment date":              {row: deal("Завершен", "", "100", "100", "RUB"), skip: invalid},
		"no amount paid":               {row: deal("Завершен", at, "100", "", "RUB"), skip: invalid},
		"completed by hand":            {row: deal("Завершен", "", "100", "0", "RUB")},
		"free":                         {row: deal("Завершен", at, "0", "0", "RUB")},
		"partly paid":                  {row: deal("Частично оплачен", at, "100", "50", "RUB")},
		"put off":                      {row: deal("Отложен", at, "100", "100", "RUB")},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{"exports/77": {body: tc.row}}, func(t *testing.T, executor integrations.Executor, _ *api) {
				rows := page(t, executor, orderRequest(exported(t))).GetOperations()
				want := 0
				if tc.order || tc.skip != 0 {
					want = 1
				}
				if len(rows) != want || want == 1 && ((rows[0].GetEvent().GetOrder() != nil) != tc.order || rows[0].GetSkipped().GetReason() != tc.skip) {
					t.Fatalf("rows = %v", rows)
				}
			})
		})
	}
}

func TestTheChangesAreReadByTheDateOfTheStatus(t *testing.T) {
	each(t, map[string]reply{"deals": {body: started}}, func(t *testing.T, executor integrations.Executor, service *api) {
		req := orderRequest(nil)
		req.Window = &v1.ImportReadWindow{UpdatedFrom: "2024-03-01T00:00:00Z", UpdatedUntil: "2024-03-02T00:00:00Z"}
		page(t, executor, req)
		want := "deals?status_changed_at%5Bfrom%5D=2024-02-29&status_changed_at%5Bto%5D=2024-03-03"
		if len(service.calls) != 1 || service.calls[0] != want {
			t.Fatalf("calls = %v", service.calls)
		}
	})
}
