package executor_test

import (
	"context"
	"errors"
	"iter"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/warehouse"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func warehouseTable(t *testing.T, name string) *v1.WarehouseTable {
	t.Helper()
	tables := warehouse.Tables()
	at := slices.IndexFunc(tables, func(table *v1.WarehouseTable) bool { return table.GetName() == name })
	if at < 0 {
		t.Fatalf("no table %s", name)
	}
	return tables[at]
}

func warehouseMovement(change func(*v1.WarehouseOrderMovement)) *v1.WarehouseRow {
	movement := &v1.WarehouseOrderMovement{
		Id: 1, Version: 5, OrderId: 2, Kind: "completed", Currency: "EUR", Amount: "12.50", OccurredAt: timestamppb.New(time.Unix(1_700_000_000, 123_456_789)),
	}
	change(movement)
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_OrderMovement{OrderMovement: movement}}
}

func warehouseContact(change func(*v1.WarehouseContact)) *v1.WarehouseRow {
	contact := &v1.WarehouseContact{Id: 1, Version: 5, CreatedAt: timestamppb.New(time.Unix(1_700_000_000, 0)), CreatedVia: "api", CustomFields: `{"plan":"pro"}`}
	change(contact)
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_Contact{Contact: contact}}
}

func TestARowNoTableTakesReachesNoAdapter(t *testing.T) {
	movement, contact := warehouseMovement, warehouseContact
	warehouse := &integrationstest.Warehouse{}
	for mode, executor := range warehouseExecutors(t, warehouse.Provider()) {
		database := warehouse.Database(mode)
		for name, tc := range map[string]struct {
			table string
			row   *v1.WarehouseRow
		}{
			"nothing":                       {"order_movements", &v1.WarehouseRow{}},
			"a row of another table":        {"order_movements", contact(func(*v1.WarehouseContact) {})},
			"no id":                         {"order_movements", movement(func(m *v1.WarehouseOrderMovement) { m.Id = 0 })},
			"a negative version":            {"order_movements", movement(func(m *v1.WarehouseOrderMovement) { m.Version = -1 })},
			"no time":                       {"order_movements", movement(func(m *v1.WarehouseOrderMovement) { m.OccurredAt = nil })},
			"a time that is none":           {"order_movements", movement(func(m *v1.WarehouseOrderMovement) { m.OccurredAt.Nanos = -1 })},
			"no amount":                     {"order_movements", movement(func(m *v1.WarehouseOrderMovement) { m.Amount = "" })},
			"an amount with an exponent":    {"order_movements", movement(func(m *v1.WarehouseOrderMovement) { m.Amount = "1e3" })},
			"an amount with too many zeros": {"order_movements", movement(func(m *v1.WarehouseOrderMovement) { m.Amount = "0.0000000000" })},
			"an amount too great":           {"order_movements", movement(func(m *v1.WarehouseOrderMovement) { m.Amount = "1" + strings.Repeat("0", 29) })},
			"text that is not UTF-8":        {"order_movements", movement(func(m *v1.WarehouseOrderMovement) { m.Kind = "\xff" })},
			"a date that is none":           {"contacts", contact(func(c *v1.WarehouseContact) { c.Birthday = proto.String("2026-02-30") })},
			"no custom fields":              {"contacts", contact(func(c *v1.WarehouseContact) { c.CustomFields = "" })},
			"custom fields in a list":       {"contacts", contact(func(c *v1.WarehouseContact) { c.CustomFields = "[]" })},
			"custom fields cut short":       {"contacts", contact(func(c *v1.WarehouseContact) { c.CustomFields = `{"a":` })},
			"a row past 3 MiB":              {"contacts", contact(func(c *v1.WarehouseContact) { c.CreatedVia = strings.Repeat("a", 3<<20) })},
		} {
			response, err := executor.LoadWarehouseTable(t.Context(), feedTarget(database, warehouseTable(t, tc.table)), nil, listed(tc.row))
			if !errors.Is(err, integrations.ErrInvalidRequest) || response != nil {
				t.Errorf("%s, %s: answers %v, %v", mode, name, response, err)
			}
			if rows := database.Rows(tc.table); len(rows) != 0 {
				t.Errorf("%s, %s: the table holds %d rows", mode, name, len(rows))
			}
		}
		response, err := executor.LoadWarehouseTable(t.Context(), feedTarget(database, warehouseTable(t, "contacts")), listed(&v1.WarehouseRemoval{}), nil)
		if !errors.Is(err, integrations.ErrInvalidRequest) {
			t.Errorf("%s: a removal of nothing answers %v, %v", mode, response, err)
		}
	}
}

func warehouseExecutors(t *testing.T, provider integrations.Provider) map[string]integrations.Executor {
	t.Helper()
	registry := executor.NewRegistry()
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	return map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)}
}

func feedTarget(database *integrationstest.WarehouseDatabase, table *v1.WarehouseTable) *v1.WarehouseTableTarget {
	target := database.Connection()
	target.Feed, target.Table = "example-feed", table
	return target
}

func listed[Item any](items ...Item) iter.Seq2[Item, error] {
	return func(yield func(Item, error) bool) {
		for _, item := range items {
			if !yield(item, nil) {
				return
			}
		}
	}
}

func TestALoadNamesItsFeedAndATableOfTheContract(t *testing.T) {
	warehouse := &integrationstest.Warehouse{}
	for mode, executor := range warehouseExecutors(t, warehouse.Provider()) {
		database := warehouse.Database(mode)
		for name, spoil := range map[string]func(*v1.WarehouseTableTarget){
			"no feed":                  func(target *v1.WarehouseTableTarget) { target.Feed = "" },
			"a feed with a quote":      func(target *v1.WarehouseTableTarget) { target.Feed = "it's" },
			"a feed too long":          func(target *v1.WarehouseTableTarget) { target.Feed = strings.Repeat("a", 65) },
			"no table":                 func(target *v1.WarehouseTableTarget) { target.Table = nil },
			"a table of its own":       func(target *v1.WarehouseTableTarget) { target.Table.Name = "customers" },
			"no key":                   func(target *v1.WarehouseTableTarget) { target.Table.KeyColumn = "" },
			"another version":          func(target *v1.WarehouseTableTarget) { target.Table.VersionColumn = "id" },
			"no column of the Contact": func(target *v1.WarehouseTableTarget) { target.Table.ContactColumn = "" },
			"a column of its own": func(target *v1.WarehouseTableTarget) {
				target.Table.Columns = append(target.Table.Columns, &v1.WarehouseColumn{Name: "mine", Type: v1.WarehouseType_WAREHOUSE_TYPE_TEXT})
			},
			"a column twice": func(target *v1.WarehouseTableTarget) {
				target.Table.Columns = append(target.Table.Columns, target.Table.Columns[0])
			},
			"a column of another type": func(target *v1.WarehouseTableTarget) {
				target.Table.Columns[2].Type = v1.WarehouseType_WAREHOUSE_TYPE_JSON
			},
			"the version left out": func(target *v1.WarehouseTableTarget) {
				target.Table.Columns = slices.Delete(target.Table.Columns, 1, 2)
			},
			"the Contact's id left out": func(target *v1.WarehouseTableTarget) { target.Table.Columns = target.Table.Columns[:4] },
		} {
			target := feedTarget(database, warehouseTable(t, "events"))
			spoil(target)
			if response, err := executor.LoadWarehouseTable(t.Context(), target, nil, nil); !errors.Is(err, integrations.ErrInvalidRequest) {
				t.Errorf("%s, %s: answers %v, %v", mode, name, response, err)
			}
		}
		if got := database.Tables(); len(got) != 0 {
			t.Errorf("%s: bad requests made the tables %v", mode, got)
		}
		check := &v1.CheckConnectionRequest{Account: database.Connection().GetAccount(), WarehouseFeed: "it's"}
		if response, err := executor.CheckConnection(t.Context(), check); !errors.Is(err, integrations.ErrInvalidRequest) {
			t.Errorf("%s: a check for a feed with a quote answers %v, %v", mode, response, err)
		}
	}
}

func clicksView() *v1.WarehouseView {
	return &v1.WarehouseView{
		Name: "message_clicked", Action: "message.clicked", WithoutMachine: true, Columns: []string{"id", "contact_id"},
		Properties: []*v1.WarehouseViewProperty{{Name: "url", Type: v1.WarehouseType_WAREHOUSE_TYPE_TEXT, Path: []string{"url"}}},
	}
}

func TestAViewIsOverTheColumnsOfItsTable(t *testing.T) {
	warehouse := &integrationstest.Warehouse{}
	for mode, executor := range warehouseExecutors(t, warehouse.Provider()) {
		database := warehouse.Database(mode)
		view := func(change func(*v1.WarehouseView)) func(*v1.WarehouseTableTarget) {
			return func(target *v1.WarehouseTableTarget) { change(target.Views[0]) }
		}
		without := func(column string) func(*v1.WarehouseTableTarget) {
			return func(target *v1.WarehouseTableTarget) {
				target.Table.Columns = slices.DeleteFunc(target.Table.Columns, func(held *v1.WarehouseColumn) bool { return held.GetName() == column })
			}
		}
		for name, spoil := range map[string]func(*v1.WarehouseTableTarget){
			"no name":                       view(func(view *v1.WarehouseView) { view.Name = "" }),
			"a name in capitals":            view(func(view *v1.WarehouseView) { view.Name = "Clicks" }),
			"a name with a quote":           view(func(view *v1.WarehouseView) { view.Name = `a"b` }),
			"a name of an adapter's own":    view(func(view *v1.WarehouseView) { view.Name = "events__new" }),
			"a name too long":               view(func(view *v1.WarehouseView) { view.Name = strings.Repeat("a", 64) }),
			"the name of a table":           view(func(view *v1.WarehouseView) { view.Name = "contacts" }),
			"no action":                     view(func(view *v1.WarehouseView) { view.Action = "" }),
			"no key":                        view(func(view *v1.WarehouseView) { view.Columns = []string{"contact_id"} }),
			"a column the table lacks":      view(func(view *v1.WarehouseView) { view.Columns = []string{"id", "email"} }),
			"a column twice":                view(func(view *v1.WarehouseView) { view.Columns = []string{"id", "id"} }),
			"a property named as a column":  view(func(view *v1.WarehouseView) { view.Properties[0].Name = "contact_id" }),
			"a property with a wrong name":  view(func(view *v1.WarehouseView) { view.Properties[0].Name = "the url" }),
			"a property without a type":     view(func(view *v1.WarehouseView) { view.Properties[0].Type = 0 }),
			"a property of an unknown type": view(func(view *v1.WarehouseView) { view.Properties[0].Type = 99 }),
			"a property without a path":     view(func(view *v1.WarehouseView) { view.Properties[0].Path = nil }),
			"a number without a placeholder": view(func(view *v1.WarehouseView) {
				view.Properties[0].Type, view.Properties[0].WithoutPlaceholder = v1.WarehouseType_WAREHOUSE_TYPE_NUMBER, true
			}),
			"a path with a quote":           view(func(view *v1.WarehouseView) { view.Properties[0].Path = []string{"it's"} }),
			"one view twice":                func(target *v1.WarehouseTableTarget) { target.Views = append(target.Views, clicksView()) },
			"a table without actions":       func(target *v1.WarehouseTableTarget) { target.Table = warehouseTable(t, "contacts") },
			"the action left out":           without("action"),
			"the mark of software left out": without("machine"),
			"the properties left out":       without("properties"),
			"a column of the view left out": func(target *v1.WarehouseTableTarget) {
				target.Views[0].Columns = append(target.Views[0].Columns, "channel")
				without("channel")(target)
			},
		} {
			target := feedTarget(database, warehouseTable(t, "events"))
			target.Views = []*v1.WarehouseView{clicksView()}
			spoil(target)
			if response, err := executor.LoadWarehouseTable(t.Context(), target, nil, nil); !errors.Is(err, integrations.ErrInvalidRequest) {
				t.Errorf("%s, %s: answers %v, %v", mode, name, response, err)
			}
		}
		if got := database.Tables(); len(got) != 0 {
			t.Errorf("%s: bad requests made %v", mode, got)
		}
	}
}

func TestAViewWithASubjectIsOverAnIDAndAName(t *testing.T) {
	warehouse := &integrationstest.Warehouse{}
	for mode, executor := range warehouseExecutors(t, warehouse.Provider()) {
		database := warehouse.Database(mode)
		target := func(change func(*v1.WarehouseView)) *v1.WarehouseTableTarget {
			view := &v1.WarehouseView{
				Name: "campaign_spend", Columns: []string{"id", "spend"},
				Subject: &v1.WarehouseViewSubject{Name: "campaign", KnownById: "campaign_has_id", IdColumn: "campaign_id", NameColumn: "campaign_name"},
			}
			change(view)
			target := feedTarget(database, warehouseTable(t, "ad_spend"))
			target.Views = []*v1.WarehouseView{view}
			return target
		}
		for name, spoil := range map[string]func(*v1.WarehouseView){
			"an action too":                    func(view *v1.WarehouseView) { view.Action = "message.clicked" },
			"software left out":                func(view *v1.WarehouseView) { view.WithoutMachine = true },
			"a property":                       func(view *v1.WarehouseView) { view.Properties = clicksView().GetProperties() },
			"no key":                           func(view *v1.WarehouseView) { view.Columns = []string{"spend"} },
			"no name":                          func(view *v1.WarehouseView) { view.Subject.Name = "" },
			"a name with a quote":              func(view *v1.WarehouseView) { view.Subject.Name = `a"b` },
			"the name of a column it shows":    func(view *v1.WarehouseView) { view.Subject.Name = "spend" },
			"the mark of the id named as well": func(view *v1.WarehouseView) { view.Subject.KnownById = "campaign" },
			"an id the table lacks":            func(view *v1.WarehouseView) { view.Subject.IdColumn = "contact_id" },
			"an id that is never empty":        func(view *v1.WarehouseView) { view.Subject.IdColumn = "origin" },
			"an id that is no text":            func(view *v1.WarehouseView) { view.Subject.IdColumn = "clicks" },
			"a name that can be empty":         func(view *v1.WarehouseView) { view.Subject.NameColumn = "account_id" },
		} {
			if response, err := executor.LoadWarehouseTable(t.Context(), target(spoil), nil, nil); !errors.Is(err, integrations.ErrInvalidRequest) {
				t.Errorf("%s, %s: answers %v, %v", mode, name, response, err)
			}
		}
		if got := database.Tables(); len(got) != 0 {
			t.Errorf("%s: bad requests made %v", mode, got)
		}
		if response, err := executor.LoadWarehouseTable(t.Context(), target(func(*v1.WarehouseView) {}), nil, nil); err != nil || response.GetIssue() != nil {
			t.Errorf("%s: a good view answers %v, %v", mode, response, err)
		}
	}
}

func continued(target *v1.WarehouseTableTarget) *v1.WarehouseTableTarget {
	target.Continues = true
	return target
}

func TestALoadAnewIsNamedAndItsViewsComeWithTheSwap(t *testing.T) {
	warehouse := &integrationstest.Warehouse{}
	for mode, executor := range warehouseExecutors(t, warehouse.Provider()) {
		database := warehouse.Database(mode)
		target := func(reload *v1.WarehouseReload, views ...*v1.WarehouseView) *v1.WarehouseTableTarget {
			target := feedTarget(database, warehouseTable(t, "events"))
			target.Reload, target.Views = reload, views
			return target
		}
		for name, part := range map[string]*v1.WarehouseTableTarget{
			"no name":             target(&v1.WarehouseReload{First: true}),
			"a name with a quote": target(&v1.WarehouseReload{Name: "it's", First: true}),
			"a name too long":     target(&v1.WarehouseReload{Name: strings.Repeat("a", 65), First: true}),
			"a view":              target(&v1.WarehouseReload{Name: "reload-1", First: true}, clicksView()),
			"a table to continue": continued(target(&v1.WarehouseReload{Name: "reload-1", First: true})),
		} {
			if response, err := executor.LoadWarehouseTable(t.Context(), part, nil, nil); !errors.Is(err, integrations.ErrInvalidRequest) {
				t.Errorf("%s, a part with %s answers %v, %v", mode, name, response, err)
			}
		}
		wrongView := clicksView()
		wrongView.Action = ""
		for name, swap := range map[string]*v1.WarehouseTableTarget{
			"nothing":             nil,
			"no reload":           target(nil),
			"no name":             target(&v1.WarehouseReload{}),
			"a name with a quote": target(&v1.WarehouseReload{Name: "it's"}),
			"the first part":      target(&v1.WarehouseReload{Name: "reload-1", First: true}),
			"the last part":       target(&v1.WarehouseReload{Name: "reload-1", Last: true}),
			"a wrong view":        target(&v1.WarehouseReload{Name: "reload-1"}, wrongView),
			"a table to continue": continued(target(&v1.WarehouseReload{Name: "reload-1"})),
		} {
			if response, err := executor.SwapWarehouseTable(t.Context(), swap); !errors.Is(err, integrations.ErrInvalidRequest) {
				t.Errorf("%s, a swap with %s answers %v, %v", mode, name, response, err)
			}
		}
		if got := database.Tables(); len(got) != 0 {
			t.Errorf("%s: bad requests made %v", mode, got)
		}
	}
}

func TestLongRowsTravelInAsManyMessagesAsTheyTake(t *testing.T) {
	warehouse := &integrationstest.Warehouse{}
	for mode, executor := range warehouseExecutors(t, warehouse.Provider()) {
		database := warehouse.Database(mode)
		// Together they are past what one message of an RPC holds, and the last alone is past a batch.
		var rows []*v1.WarehouseRow
		sizes := []int{900 << 10, 900 << 10, 900 << 10, 900 << 10, 900 << 10, 10, 3<<20 - 1<<10}
		for i, size := range sizes {
			rows = append(rows, warehouseContact(func(contact *v1.WarehouseContact) {
				contact.Id, contact.CreatedVia = int64(i+1), strings.Repeat("a", size)
			}))
		}
		response, err := executor.LoadWarehouseTable(t.Context(), feedTarget(database, warehouseTable(t, "contacts")), nil, listed(rows...))
		if err != nil || response.GetIssue() != nil {
			t.Fatalf("%s: answers %v, %v", mode, response, err)
		}
		held := database.Rows("contacts")
		if len(held) != len(sizes) {
			t.Fatalf("%s: the table holds %d rows", mode, len(held))
		}
		for i, size := range sizes {
			if got := len(held[i]["created_via"].(string)); got != size {
				t.Errorf("%s: row %d came with %d bytes, want %d", mode, i+1, got, size)
			}
		}
	}
}

// hastyWarehouse answers as told, after it has read what it is told to.
type hastyWarehouse struct {
	*integrationstest.Warehouse
	answer         *v1.LoadWarehouseTableResponse
	removals, rows bool
}

func (w hastyWarehouse) provider() integrations.Provider {
	provider := w.Provider()
	provider.WarehouseFeed = w
	return provider
}

func (w hastyWarehouse) LoadWarehouseTable(
	_ context.Context, _ *v1.WarehouseTableTarget, removals integrations.WarehouseRemovalList, rows integrations.WarehouseRowList,
) (*v1.LoadWarehouseTableResponse, error) {
	if w.removals {
		for _, err := range removals {
			if err != nil {
				return nil, err
			}
		}
	}
	if w.rows {
		for _, err := range rows {
			if err != nil {
				return nil, err
			}
		}
	}
	return w.answer, nil
}

func TestAnAnswerThatDoesNotCoverTheLoadIsRefused(t *testing.T) {
	throttled, refusal := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED}
	for name, tc := range map[string]struct {
		adapter hastyWarehouse
		refused bool
	}{
		"a success":                             {hastyWarehouse{removals: true, rows: true, answer: &v1.LoadWarehouseTableResponse{}}, false},
		"a refusal before the end":              {hastyWarehouse{answer: &v1.LoadWarehouseTableResponse{Issue: throttled}}, false},
		"a success before the removals":         {hastyWarehouse{answer: &v1.LoadWarehouseTableResponse{}}, true},
		"a success before the rows":             {hastyWarehouse{removals: true, answer: &v1.LoadWarehouseTableResponse{}}, true},
		"rows before the removals":              {hastyWarehouse{rows: true, answer: &v1.LoadWarehouseTableResponse{}}, true},
		"no answer":                             {hastyWarehouse{removals: true, rows: true}, true},
		"a foreign table without an issue":      {hastyWarehouse{removals: true, rows: true, answer: &v1.LoadWarehouseTableResponse{ForeignTable: true}}, true},
		"a foreign table beside another reason": {hastyWarehouse{answer: &v1.LoadWarehouseTableResponse{ForeignTable: true, Issue: throttled}}, true},
		"a foreign view beside another reason":  {hastyWarehouse{answer: &v1.LoadWarehouseTableResponse{ForeignViews: []string{"a"}, Issue: throttled}}, true},
		"a missing table":                       {hastyWarehouse{answer: &v1.LoadWarehouseTableResponse{MissingTable: true, Issue: refusal}}, false},
		"a missing table without an issue":      {hastyWarehouse{removals: true, rows: true, answer: &v1.LoadWarehouseTableResponse{MissingTable: true}}, true},
		"a missing table for another reason":    {hastyWarehouse{answer: &v1.LoadWarehouseTableResponse{MissingTable: true, Issue: throttled}}, true},
		"a load gone beside another reason":     {hastyWarehouse{answer: &v1.LoadWarehouseTableResponse{IncompleteReload: true, Issue: throttled}}, true},
	} {
		tc.adapter.Warehouse = &integrationstest.Warehouse{}
		for mode, executor := range warehouseExecutors(t, tc.adapter.provider()) {
			var rows []*v1.WarehouseRow
			for id := range int64(5000) {
				rows = append(rows, warehouseContact(func(contact *v1.WarehouseContact) { contact.Id = id + 1 }))
			}
			removal := &v1.WarehouseRemoval{Removed: &v1.WarehouseRemoval_RowId{RowId: 1}}
			response, err := executor.LoadWarehouseTable(
				t.Context(), feedTarget(tc.adapter.Database(mode), warehouseTable(t, "contacts")), listed(removal), listed(rows...))
			if (err != nil) != tc.refused || (!tc.refused && !proto.Equal(response, tc.adapter.answer)) {
				t.Errorf("%s, %s: answers %v, %v", mode, name, response, err)
			}
		}
	}
}

// swappingWarehouse answers every swap as told.
type swappingWarehouse struct {
	*integrationstest.Warehouse
	answer *v1.SwapWarehouseTableResponse
}

func (w swappingWarehouse) SwapWarehouseTable(context.Context, *v1.WarehouseTableTarget) (*v1.SwapWarehouseTableResponse, error) {
	return w.answer, nil
}

func TestASwapThatWasRefusedSaysWhyInOneWay(t *testing.T) {
	setup, refusal := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED}
	for name, tc := range map[string]struct {
		answer  *v1.SwapWarehouseTableResponse
		refused bool
	}{
		"a success":                               {&v1.SwapWarehouseTableResponse{}, false},
		"an unfinished load":                      {&v1.SwapWarehouseTableResponse{IncompleteReload: true, Issue: refusal}, false},
		"a foreign view":                          {&v1.SwapWarehouseTableResponse{ForeignViews: []string{"a"}, Issue: setup}, false},
		"an unfinished load without an issue":     {&v1.SwapWarehouseTableResponse{IncompleteReload: true}, true},
		"an unfinished load for another reason":   {&v1.SwapWarehouseTableResponse{IncompleteReload: true, Issue: setup}, true},
		"a foreign table without an issue":        {&v1.SwapWarehouseTableResponse{ForeignTable: true}, true},
		"a foreign view beside an unlike refusal": {&v1.SwapWarehouseTableResponse{ForeignViews: []string{"a"}, Issue: refusal}, true},
	} {
		adapter := swappingWarehouse{&integrationstest.Warehouse{}, tc.answer}
		provider := adapter.Provider()
		provider.WarehouseFeed = adapter
		for mode, executor := range warehouseExecutors(t, provider) {
			target := feedTarget(adapter.Database(mode), warehouseTable(t, "events"))
			target.Reload = &v1.WarehouseReload{Name: "reload-1"}
			response, err := executor.SwapWarehouseTable(t.Context(), target)
			if (err != nil) != tc.refused || (!tc.refused && !proto.Equal(response, tc.answer)) {
				t.Errorf("%s, %s: answers %v, %v", mode, name, response, err)
			}
		}
	}
}
