package shopify_test

import (
	"testing"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/shopify"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
)

func TestShopifyReadsTheCustomersChangedInAPeriod(t *testing.T) {
	for name, test := range map[string]struct {
		window *v1.ImportReadWindow
		// filters are those of the requests the page took.
		filters  []any
		issue    v1.IssueKind
		complete bool
	}{
		"a period": {
			window:   &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T00:00:00+01:00", UpdatedUntil: "2026-12-02T00:00:00Z"},
			filters:  []any{"updated_at:>='2026-11-30T23:00:00Z' updated_at:<'2026-12-02T00:00:00Z'"},
			complete: true,
		},
		"no period": {filters: []any{nil}, complete: true},
		"a period that ends before it starts": {
			window: &v1.ImportReadWindow{UpdatedFrom: "2026-12-02T00:00:00Z", UpdatedUntil: "2026-12-01T00:00:00Z"},
			issue:  v1.IssueKind_ISSUE_KIND_UNSUPPORTED,
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, mode string) {
				var filters []any
				result := importPage(t, mode, &v1.ReadImportPageRequest{
					Account: shop, StreamId: "customers", SyncMode: "all", Window: test.window,
				}, func(query string, variables object) any {
					assert.Contains(t, query, "query: $filter")
					filters = append(filters, variables["filter"])
					return data(object{"customers": page()})
				})
				assert.Equal(t, test.issue, result.GetIssue().GetKind())
				assert.Equal(t, test.complete, result.GetComplete())
				assert.Equal(t, test.filters, filters)
			})
		})
	}
}

func TestShopifyStreamsDeclareHowOftenTheyAreReadAgain(t *testing.T) {
	intervals := lo.FilterSliceToMap(shopify.New(nil).Manifest.GetDataSource().GetImportStreams(), func(stream *v1.ImportStream) (string, time.Duration, bool) {
		return stream.GetId(), stream.GetReconcileInterval().AsDuration(), stream.GetReadsChanges()
	})
	assert.Equal(t, map[string]time.Duration{"customers": time.Hour, "orders": 5 * time.Minute}, intervals)
}
