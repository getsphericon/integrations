package getcourse_test

import (
	_ "embed"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

//go:embed testdata/deals.json
var sampleDeals string

func orderRequest(checkpoint []byte) *v1.ReadImportPageRequest {
	req := request("orders", checkpoint)
	req.SyncMode, req.Window = "backfill", &v1.ImportReadWindow{OccurredBefore: "2025-01-01T00:00:00Z"}
	return req
}

// placed is an order of the import.
func placed(order *v1.Order) *v1.ImportOperation {
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Event{
		Event: &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: order}},
	}}
}

func TestPaidOrdersAreRead(t *testing.T) {
	replies := map[string]reply{"deals": {body: started}, "exports/77": {body: sampleDeals}}
	each(t, replies, func(t *testing.T, executor integrations.Executor, service *api) {
		first := page(t, executor, orderRequest(nil))
		require.Equal(t, []string{"GET deals"}, service.calls)
		assert.Equal(t, period("payed_at", "2010-01-01", "2025-01-02"), service.queries[0])
		require.NotEmpty(t, first.GetCheckpoint())

		rows := page(t, executor, orderRequest(aged(t, first.GetCheckpoint(), time.Minute)))
		assert.True(t, rows.GetComplete())
		assert.Empty(t, cmp.Diff([]*v1.ImportOperation{
			placed(&v1.Order{
				ExternalId: "501", OccurredAt: "2024-03-01T09:00:00Z", UpdatedAt: "2024-03-02T06:00:00Z",
				Currency: "RUB", Total: "1990.50", Email: "laura@example.com",
				Lines: []*v1.OrderLine{{Name: "Cake course", Quantity: "1", UnitPrice: "1990.50"}},
			}),
			placed(&v1.Order{
				ExternalId: "502", OccurredAt: "2024-03-01T09:00:00Z", UpdatedAt: "2024-03-05T06:00:00Z", CancelledAt: "2024-03-05T06:00:00Z",
				Currency: "RUB", Total: "100", Email: "laura@example.com",
				Lines: []*v1.OrderLine{{Name: "Cake course", Quantity: "1", UnitPrice: "100"}},
			}),
			// Its amount is ambiguous.
			leftOut("506", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID),
		}, rows.GetOperations(), protocmp.Transform()))
	})
}

// deal is an export of one order with the given status, payment date, cost, amount paid and currency.
func deal(status, paidAt, cost, paid, code string) string {
	return jsontest.Of(object{"success": true, "info": object{
		"fields": list{"ID заказа", "Email", "Статус", "Дата оплаты", "Стоимость, RUB", "Оплачено", "Валюта", "Дата изменения"},
		"items":  list{list{"501", "laura@example.com", status, paidAt, cost, paid, code, "2024-03-02 09:00:00"}},
	}})
}

func TestWhatIsAPaidOrder(t *testing.T) {
	const at = "2024-03-01 12:00:00"
	order := placed(&v1.Order{
		ExternalId: "501", OccurredAt: "2024-03-01T09:00:00Z", UpdatedAt: "2024-03-02T06:00:00Z", Currency: "RUB", Total: "100", Email: "laura@example.com",
	})
	invalid := leftOut("501", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID)
	unfit := leftOut("501", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE)
	for name, test := range map[string]struct {
		row string
		// want is what the row becomes, nil when it is left out without a word.
		want *v1.ImportOperation
	}{
		"paid in full":                 {deal("Завершен", at, "100", "100", "RUB"), order},
		"paid with no currency of its": {deal("Завершен", at, "100", "100", ""), order},
		"waiting for a refund":         {deal("Ожидаем возврата", at, "100", "100", "RUB"), order},
		"another currency":             {deal("Завершен", at, "100", "100", "USD"), unfit},
		"paid in part":                 {deal("Завершен", at, "100", "50", "RUB"), unfit},
		"an unknown status":            {deal("Доставлен", at, "100", "100", "RUB"), unfit},
		"no payment date":              {deal("Завершен", "", "100", "100", "RUB"), invalid},
		"no amount paid":               {deal("Завершен", at, "100", "", "RUB"), invalid},
		"completed by hand":            {deal("Завершен", "", "100", "0", "RUB"), nil},
		"free":                         {deal("Завершен", at, "0", "0", "RUB"), nil},
		"partly paid":                  {deal("Частично оплачен", at, "100", "50", "RUB"), nil},
		"put off":                      {deal("Отложен", at, "100", "100", "RUB"), nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{"exports/77": {body: test.row}}, func(t *testing.T, executor integrations.Executor, _ *api) {
				reply := page(t, executor, orderRequest(exported(t)))
				assert.Nil(t, reply.GetIssue())
				assert.True(t, reply.GetComplete())
				var want []*v1.ImportOperation
				if test.want != nil {
					want = append(want, test.want)
				}
				assert.Empty(t, cmp.Diff(want, reply.GetOperations(), protocmp.Transform()))
			})
		})
	}
}

func TestTheChangesAreReadByTheDateOfTheStatus(t *testing.T) {
	each(t, map[string]reply{"deals": {body: started}}, func(t *testing.T, executor integrations.Executor, service *api) {
		req := orderRequest(nil)
		req.Window = &v1.ImportReadWindow{UpdatedFrom: "2024-03-01T00:00:00Z", UpdatedUntil: "2024-03-02T00:00:00Z"}
		page(t, executor, req)
		require.Equal(t, []string{"GET deals"}, service.calls)
		assert.Equal(t, period("status_changed_at", "2024-02-29", "2024-03-03"), service.queries[0])
	})
}
