package integrationstest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/warehouse"
	"github.com/samber/lo"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestedDatabase is an empty database that WarehouseSuite loads and looks into past the adapter. An adapter's
// tests write one for their database. What goes wrong in it fails the test it was opened for.
type TestedDatabase interface {
	// Connection is a load's target with the provider, the settings version and the account, and without a
	// feed and a table.
	Connection() *v1.WarehouseTableTarget
	// Tables are the names of every table and view that stands, in order. What the adapter keeps for itself is
	// among them, with `__` in its name.
	Tables() []string
	// Rows are the rows of a table or a view by their id as a query finds them that counts none twice, each with
	// a value for every column of the types warehouse.Values names. A double is a float64.
	Rows(table string) []map[string]any
	// MakeTable makes a table of somebody else's: an integer column `id` and one row, in which it is 7.
	MakeTable(name string)
	// MakeView makes a view of somebody else's with the column `id` of every row of a table or a view.
	MakeView(name, table string)
	// Drop deletes a table of the contract with its rows, as its owner does. A view that the adapter has in front
	// of them stays or goes with them, as the database has it.
	Drop(table string)
	// Hold makes the statements that change the rows of a table wait at the server until release, or until the
	// limit that the adapter gave them ends them, as a lock or a busy server does.
	Hold(table string) (release func())
}

// WarehouseSuite holds an adapter to the promises of a Warehouse feed, embedded and over gRPC. It asks open
// for a database of its own for each check.
func WarehouseSuite(t *testing.T, provider integrations.Provider, open func(testing.TB) TestedDatabase) {
	t.Helper()
	for _, check := range warehouseChecks {
		for _, mode := range []string{"embedded", "remote"} {
			t.Run(check.name+"/"+mode, func(t *testing.T) {
				registry := executor.NewRegistry()
				if err := registry.Register(provider); err != nil {
					t.Fatal(err)
				}
				var executor integrations.Executor = registry
				if mode == "remote" {
					executor = Remote(t, registry)
				}
				check.run(t, feedOf{executor: executor, database: open(t), name: "example-feed"})
			})
		}
	}
}

type warehouseCheck struct {
	name string
	run  func(testing.TB, feedOf)
}

var warehouseChecks = []warehouseCheck{
	{"every table takes a row with all its columns and one with the fewest", checkEveryColumn},
	{"an empty table is made", checkEmptyTable},
	{"many rows arrive once each", checkManyRows},
	{"a load sent again changes nothing", checkSentAgain},
	{"the newer version of a row wins in either order", checkNewerVersion},
	{"a newer version replaces a row of every table", checkNewerVersionOfEveryTable},
	{"a removal by id takes every version of the row", checkRemovalByID},
	{"a removal by Contact takes every row of the person", checkRemovalByContact},
	{"a table gains a column", checkAddedColumn},
	{"the tables of others stay as they were", checkOtherTables},
	{"a table without a mark is refused", checkUnmarkedTable},
	{"a table of another feed is refused", checkTableOfAnotherFeed},
	{"a load does not make a table again that it continues", checkMissingTable},
	{"a view shows properties of each type as columns", checkViewColumns},
	{"a view reads whole and fractional numbers", checkViewNumbers},
	{"a view leaves out what software did", checkViewWithoutMachine},
	{"a view leaves out what an ad platform did not fill", checkViewPlaceholder},
	{"a view follows its description", checkViewChanged},
	{"a view says what each row is about", checkViewSubject},
	{"a view that the customer's view reads is changed or stays", checkViewReadByAnother},
	{"a view whose name is taken is refused", checkForeignView},
	{"a table loaded anew is read after the swap", checkReload},
	{"a table that is not there is loaded anew", checkReloadOfNoTable},
	{"a load anew that broke off is begun again", checkReloadBegunAgain},
	{"a load of the present table drops what a load anew left", checkAbandonedReload},
	{"a swap before the load was finished is refused", checkEarlySwap},
	{"a swap asked for again changes nothing", checkSwapAgain},
	{"a load anew leaves the tables of others alone", checkForeignReload},
	{"the check of a connection leaves nothing behind", checkConnectionCheck},
	{"an error of the caller ends the load and comes back", checkCallersError},
	{"nothing of a call is written past its deadline", checkDeadline},
}

// feedOf is one feed that writes to a database.
type feedOf struct {
	executor integrations.Executor
	database TestedDatabase
	name     string
}

func (f feedOf) target(table *v1.WarehouseTable) *v1.WarehouseTableTarget {
	target := f.database.Connection()
	target.Feed, target.Table = f.name, table
	return target
}

// load sends a load that has to succeed.
func (f feedOf) load(t testing.TB, table *v1.WarehouseTable, removals []*v1.WarehouseRemoval, rows ...*v1.WarehouseRow) {
	t.Helper()
	f.send(t, f.target(table), removals, rows...)
}

// loadWith sends a load of a table with its views that has to succeed.
func (f feedOf) loadWith(t testing.TB, table *v1.WarehouseTable, views []*v1.WarehouseView, rows ...*v1.WarehouseRow) {
	t.Helper()
	target := f.target(table)
	target.Views = views
	f.send(t, target, nil, rows...)
}

func (f feedOf) send(t testing.TB, target *v1.WarehouseTableTarget, removals []*v1.WarehouseRemoval, rows ...*v1.WarehouseRow) {
	t.Helper()
	response, err := f.executor.LoadWarehouseTable(t.Context(), target, each(removals), each(rows))
	if err != nil || response.GetIssue() != nil {
		t.Fatalf("a load of %s answers %v, %v", target.GetTable().GetName(), response, err)
	}
}

// refused sends a load of one row that has to be refused for a table that is not the feed's.
func (f feedOf) refused(t testing.TB, table *v1.WarehouseTable, row *v1.WarehouseRow) {
	t.Helper()
	response, err := f.executor.LoadWarehouseTable(t.Context(), f.target(table), nil, each([]*v1.WarehouseRow{row}))
	if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED || !response.GetForeignTable() {
		t.Errorf("a load of a foreign %s answers %v, %v", table.GetName(), response, err)
	}
}

// tables are the names a reader finds, without what the adapter keeps for itself.
func (f feedOf) tables() []string {
	return slices.DeleteFunc(f.database.Tables(), func(name string) bool { return strings.Contains(name, "__") })
}

// check asks what the connection check says of the feed, and wants it to name exactly the foreign tables.
func (f feedOf) check(t testing.TB, foreign ...string) {
	t.Helper()
	response, err := f.executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account:       f.database.Connection().GetAccount(),
		WarehouseFeed: f.name,
	})
	if err != nil || response.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || response.GetIssue() != nil {
		t.Fatalf("the check answers %v, %v", response, err)
	}
	want := &v1.FeatureCheck{Capability: v1.Capability_CAPABILITY_WAREHOUSE_FEED, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
	if len(foreign) != 0 {
		want.Availability, want.Issue = v1.CheckState_CHECK_STATE_UNAVAILABLE, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
		want.ForeignTables = foreign
	}
	at := slices.IndexFunc(response.GetFeatures(), func(feature *v1.FeatureCheck) bool { return feature.GetCapability() == want.GetCapability() })
	if at < 0 || !proto.Equal(response.GetFeatures()[at], want) {
		t.Errorf("the check says %v of the feed, want %v", response.GetFeatures(), want)
	}
}

// holds wants the table to hold rows of these values and no other. A row names the columns it is about.
func (f feedOf) holds(t testing.TB, table *v1.WarehouseTable, want ...map[string]any) {
	t.Helper()
	got := f.database.Rows(table.GetName())
	if len(got) != len(want) {
		t.Errorf("%s holds %d rows, want %d: %v", table.GetName(), len(got), len(want), got)
		return
	}
	for i, row := range want {
		for _, column := range table.GetColumns() {
			value, named := row[column.GetName()]
			if !named {
				continue
			}
			if held, there := got[i][column.GetName()]; !there || !sameWarehouseValue(column.GetType(), held, value) {
				t.Errorf("%s.%s of row %d is %#v, want %#v", table.GetName(), column.GetName(), i, held, value)
			}
		}
	}
}

// shows wants a view to show rows of these values and no other, each with the columns of the view alone.
func (f feedOf) shows(t testing.TB, table *v1.WarehouseTable, view *v1.WarehouseView, want ...map[string]any) {
	t.Helper()
	shown := &v1.WarehouseTable{Name: view.GetName(), Columns: lo.Filter(table.GetColumns(), func(column *v1.WarehouseColumn, _ int) bool {
		return slices.Contains(view.GetColumns(), column.GetName())
	})}
	for _, property := range view.GetProperties() {
		shown.Columns = append(shown.Columns, &v1.WarehouseColumn{Name: property.GetName(), Type: property.GetType()})
	}
	if subject := view.GetSubject(); subject != nil {
		shown.Columns = append(shown.Columns, &v1.WarehouseColumn{Name: subject.GetName(), Type: v1.WarehouseType_WAREHOUSE_TYPE_TEXT},
			&v1.WarehouseColumn{Name: subject.GetKnownById(), Type: v1.WarehouseType_WAREHOUSE_TYPE_BOOLEAN})
	}
	f.holds(t, shown, want...)
	for i, row := range f.database.Rows(view.GetName()) {
		if len(row) != len(shown.GetColumns()) {
			t.Errorf("row %d of %s has the columns %v, want %v", i, view.GetName(), slices.Sorted(maps.Keys(row)), shown.GetColumns())
		}
	}
}

// sameWarehouseValue compares two values as their type means them: a database may write a decimal with more
// zeros, and an object with other spaces and its keys in another order.
func sameWarehouseValue(kind v1.WarehouseType, got, want any) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	if reflect.TypeOf(got) != reflect.TypeOf(want) {
		return false
	}
	switch want := want.(type) {
	case time.Time:
		return got.(time.Time).Equal(want)
	case json.RawMessage:
		return sameJSON(got.(json.RawMessage), want)
	case []json.RawMessage:
		return slices.EqualFunc(got.([]json.RawMessage), want, sameJSON)
	case []int64:
		return slices.Equal(got.([]int64), want)
	case string:
		if kind != v1.WarehouseType_WAREHOUSE_TYPE_DECIMAL {
			return got == want
		}
		a, readable := new(big.Rat).SetString(got.(string))
		b, _ := new(big.Rat).SetString(want)
		return readable && a.Cmp(b) == 0
	default:
		return got == want
	}
}

// sameJSON compares numbers by their digits.
func sameJSON(got, want json.RawMessage) bool {
	a, err := jsonschema.UnmarshalJSON(bytes.NewReader(got))
	b, wrong := jsonschema.UnmarshalJSON(bytes.NewReader(want))
	return err == nil && wrong == nil && reflect.DeepEqual(a, b)
}

func each[Item any](items []Item) iter.Seq2[Item, error] {
	return func(yield func(Item, error) bool) {
		for _, item := range items {
			if !yield(item, nil) {
				return
			}
		}
	}
}

// brokenAfter yields items and then end.
func brokenAfter[Item any](items []Item, end error) iter.Seq2[Item, error] {
	return func(yield func(Item, error) bool) {
		for _, item := range items {
			if !yield(item, nil) {
				return
			}
		}
		var none Item
		yield(none, end)
	}
}

func warehouseTableNamed(t testing.TB, name string) *v1.WarehouseTable {
	t.Helper()
	for _, table := range warehouse.Tables() {
		if table.GetName() == name {
			return table
		}
	}
	t.Fatalf("the contract has no table %s", name)
	return nil
}

func byRow(id int64) *v1.WarehouseRemoval {
	return &v1.WarehouseRemoval{Removed: &v1.WarehouseRemoval_RowId{RowId: id}}
}

func byContact(id int64) *v1.WarehouseRemoval {
	return &v1.WarehouseRemoval{Removed: &v1.WarehouseRemoval_ContactId{ContactId: id}}
}

var (
	// sampleTime has microseconds, which a double or a column of milliseconds would lose.
	sampleTime = time.Date(2026, time.March, 4, 5, 6, 7, 123457000, time.UTC)
	sampleDate = time.Date(1948, time.February, 29, 0, 0, 0, 0, time.UTC)
)

const (
	// sampleDecimal has every digit the contract allows.
	sampleDecimal = "-12345678901234567890123456789.123456789"
	// sampleInteger is past what a double holds exactly.
	sampleInteger = int64(9007199254740993)
	sampleJSON    = `{"plan":"pro","seats":3,"share":0.25,"trial":false,"都市":"Αθήνα","device":{"type":"phone"},"labels":["a","b"]}`
	sampleName    = "Χειμερινή προσφορά 冬 “-50%” 'x' \\ ❄️"
)

func eventRow(id, version int64, action string, contact *int64) *v1.WarehouseRow {
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_Event{Event: &v1.WarehouseEvent{
		Id: id, Version: version, Action: action, OccurredAt: timestamppb.New(sampleTime), ContactId: contact, Properties: "{}",
	}}}
}

func tagRow(id, version int64, name string) *v1.WarehouseRow {
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_Tag{Tag: &v1.WarehouseTag{Id: id, Version: version, Name: name}}}
}

// warehouseSample is a row of a table and what the table then holds.
type warehouseSample struct {
	row  *v1.WarehouseRow
	want map[string]any
}

// warehouseSamples are two rows of each table: one with something in every column, and one with nothing in
// those that can be empty.
var warehouseSamples = map[string][2]warehouseSample{
	"events": {
		{&v1.WarehouseRow{Row: &v1.WarehouseRow_Event{Event: &v1.WarehouseEvent{
			Id: 1, Version: sampleInteger, Action: "message.clicked", OccurredAt: timestamppb.New(sampleTime), ContactId: proto.Int64(sampleInteger),
			BroadcastId: proto.Int64(20), AutomationId: proto.Int64(30), Channel: proto.String("email"), Machine: true, Properties: sampleJSON,
		}}}, map[string]any{
			"id": int64(1), "version": sampleInteger, "action": "message.clicked", "occurred_at": sampleTime, "contact_id": sampleInteger,
			"broadcast_id": int64(20), "automation_id": int64(30), "channel": "email", "machine": true, "properties": json.RawMessage(sampleJSON),
		}},
		{eventRow(2, 0, "Παραγγελία", nil), map[string]any{
			"id": int64(2), "version": int64(0), "action": "Παραγγελία", "occurred_at": sampleTime, "contact_id": nil,
			"broadcast_id": nil, "automation_id": nil, "channel": nil, "machine": false, "properties": json.RawMessage(`{}`),
		}},
	},
	"contacts": {
		{&v1.WarehouseRow{Row: &v1.WarehouseRow_Contact{Contact: &v1.WarehouseContact{
			Id: 1, Version: 5, CreatedAt: timestamppb.New(sampleTime), SubjectId: proto.String("user-1"), Email: proto.String("ann@example.com"),
			Phone: proto.String("+15005550006"), FirstName: proto.String("Άννα"), LastName: proto.String("O'Neil"), TimeZone: proto.String("Europe/Athens"),
			Country: proto.String("GR"), Locale: proto.String("el-GR"), Birthday: proto.String("1948-02-29"), City: proto.String("Αθήνα"),
			Avatar: proto.String("https://example.com/ann.png"), CreatedVia: "api", CustomFields: sampleJSON, TagIds: []int64{sampleInteger, 7},
			FirstSourceKind: proto.String("paid_search"), FirstSourceOccurredAt: timestamppb.New(sampleTime), FirstSourceCampaignId: proto.String("9007199254740993"), FirstSourceCampaignName: proto.String(sampleName), FirstSourceUtmSource: proto.String("google"), FirstSourceUtmMedium: proto.String("cpc"), FirstSourceUtmTerm: proto.String("обувь"), FirstSourceUtmContent: proto.String("banner-1"), FirstSourceReferrer: proto.String("https://www.example.com/"), FirstSourceBroadcastId: proto.Int64(20), FirstSourceAutomationId: proto.Int64(30),
			LastSourceKind: proto.String("message"), LastSourceOccurredAt: timestamppb.New(sampleTime), LastSourceCampaignId: proto.String("9007199254740993"), LastSourceCampaignName: proto.String(sampleName), LastSourceUtmSource: proto.String("google"), LastSourceUtmMedium: proto.String("cpc"), LastSourceUtmTerm: proto.String("обувь"), LastSourceUtmContent: proto.String("banner-1"), LastSourceReferrer: proto.String("https://www.example.com/"), LastSourceBroadcastId: proto.Int64(20), LastSourceAutomationId: proto.Int64(30),
		}}}, map[string]any{
			"id": int64(1), "version": int64(5), "created_at": sampleTime, "subject_id": "user-1", "email": "ann@example.com",
			"phone": "+15005550006", "first_name": "Άννα", "last_name": "O'Neil", "time_zone": "Europe/Athens",
			"country": "GR", "locale": "el-GR", "birthday": sampleDate, "city": "Αθήνα",
			"avatar": "https://example.com/ann.png", "created_via": "api", "custom_fields": json.RawMessage(sampleJSON), "tag_ids": []int64{sampleInteger, 7},
			"first_source_kind": "paid_search", "first_source_occurred_at": sampleTime, "first_source_campaign_id": "9007199254740993", "first_source_campaign_name": sampleName, "first_source_utm_source": "google", "first_source_utm_medium": "cpc", "first_source_utm_term": "обувь", "first_source_utm_content": "banner-1", "first_source_referrer": "https://www.example.com/", "first_source_broadcast_id": int64(20), "first_source_automation_id": int64(30),
			"last_source_kind": "message", "last_source_occurred_at": sampleTime, "last_source_campaign_id": "9007199254740993", "last_source_campaign_name": sampleName, "last_source_utm_source": "google", "last_source_utm_medium": "cpc", "last_source_utm_term": "обувь", "last_source_utm_content": "banner-1", "last_source_referrer": "https://www.example.com/", "last_source_broadcast_id": int64(20), "last_source_automation_id": int64(30),
		}},
		{contactRow(2, 5), map[string]any{
			"id": int64(2), "version": int64(5), "created_at": sampleTime, "subject_id": nil, "email": nil,
			"phone": nil, "first_name": nil, "last_name": nil, "time_zone": nil,
			"country": nil, "locale": nil, "birthday": nil, "city": nil,
			"avatar": nil, "created_via": "import", "custom_fields": json.RawMessage(`{}`), "tag_ids": []int64{},
			"first_source_kind": nil, "first_source_occurred_at": nil, "first_source_campaign_id": nil, "first_source_campaign_name": nil, "first_source_utm_source": nil, "first_source_utm_medium": nil, "first_source_utm_term": nil, "first_source_utm_content": nil, "first_source_referrer": nil, "first_source_broadcast_id": nil, "first_source_automation_id": nil,
			"last_source_kind": nil, "last_source_occurred_at": nil, "last_source_campaign_id": nil, "last_source_campaign_name": nil, "last_source_utm_source": nil, "last_source_utm_medium": nil, "last_source_utm_term": nil, "last_source_utm_content": nil, "last_source_referrer": nil, "last_source_broadcast_id": nil, "last_source_automation_id": nil,
		}},
	},
	"orders": {
		{&v1.WarehouseRow{Row: &v1.WarehouseRow_Order{Order: &v1.WarehouseOrder{
			Id: 1, Version: 5, ExternalId: "№ 1001", ContactId: proto.Int64(10), Currency: "EUR", Lines: []string{sampleJSON, `{"sku":"b"}`},
			BroadcastId: proto.Int64(20), AutomationId: proto.Int64(30), CreditedChannel: proto.String("sms"), CreditedClickAt: timestamppb.New(sampleTime),
		}}}, map[string]any{
			"id": int64(1), "version": int64(5), "external_id": "№ 1001", "contact_id": int64(10), "currency": "EUR",
			"lines":        []json.RawMessage{json.RawMessage(sampleJSON), json.RawMessage(`{"sku":"b"}`)},
			"broadcast_id": int64(20), "automation_id": int64(30), "credited_channel": "sms", "credited_click_at": sampleTime,
		}},
		{&v1.WarehouseRow{Row: &v1.WarehouseRow_Order{Order: &v1.WarehouseOrder{Id: 2, Version: 5, ExternalId: "1002", Currency: "JPY"}}}, map[string]any{
			"id": int64(2), "version": int64(5), "external_id": "1002", "contact_id": nil, "currency": "JPY", "lines": []json.RawMessage{},
			"broadcast_id": nil, "automation_id": nil, "credited_channel": nil, "credited_click_at": nil,
		}},
	},
	"order_movements": {
		{movementRow(1, sampleDecimal), map[string]any{
			"id": int64(1), "version": int64(5), "order_id": int64(1), "kind": "refunded", "currency": "EUR", "amount": sampleDecimal, "occurred_at": sampleTime,
		}},
		{movementRow(2, "0.1"), map[string]any{
			"id": int64(2), "version": int64(5), "order_id": int64(1), "kind": "refunded", "currency": "EUR", "amount": "0.1", "occurred_at": sampleTime,
		}},
	},
	"broadcasts": {
		{broadcastRow(1, sampleName), map[string]any{"id": int64(1), "version": int64(5), "name": sampleName}},
		{broadcastRow(2, ""), map[string]any{"id": int64(2), "version": int64(5), "name": ""}},
	},
	"automations": {
		{automationRow(1, sampleName), map[string]any{"id": int64(1), "version": int64(5), "name": sampleName}},
		{automationRow(2, ""), map[string]any{"id": int64(2), "version": int64(5), "name": ""}},
	},
	"tags": {
		{tagRow(1, 5, sampleName), map[string]any{"id": int64(1), "version": int64(5), "name": sampleName}},
		{tagRow(2, 5, ""), map[string]any{"id": int64(2), "version": int64(5), "name": ""}},
	},
	"ad_spend": {
		{&v1.WarehouseRow{Row: &v1.WarehouseRow_AdSpend{AdSpend: &v1.WarehouseAdSpend{
			Id: 1, Version: 5, Origin: "connection", AccountId: proto.String("123-456"), CampaignId: proto.String("9007199254740993"), CampaignName: sampleName,
			Day: "2026-03-04", Currency: "EUR", Spend: "12345678901234567890123456789.123456789", Impressions: proto.Int64(sampleInteger), Clicks: proto.Int64(7),
		}}}, map[string]any{
			"id": int64(1), "version": int64(5), "origin": "connection", "account_id": "123-456", "campaign_id": "9007199254740993", "campaign_name": sampleName,
			"day": time.Date(2026, time.March, 4, 0, 0, 0, 0, time.UTC), "currency": "EUR", "spend": "12345678901234567890123456789.123456789",
			"impressions": sampleInteger, "clicks": int64(7),
		}},
		{&v1.WarehouseRow{Row: &v1.WarehouseRow_AdSpend{AdSpend: &v1.WarehouseAdSpend{
			Id: 2, Version: 5, Origin: "file", CampaignName: "Billboard", Day: "2026-03-04", Currency: "JPY", Spend: "0",
		}}}, map[string]any{
			"id": int64(2), "version": int64(5), "origin": "file", "account_id": nil, "campaign_id": nil, "campaign_name": "Billboard",
			"day": time.Date(2026, time.March, 4, 0, 0, 0, 0, time.UTC), "currency": "JPY", "spend": "0", "impressions": nil, "clicks": nil,
		}},
	},
}

func contactRow(id, version int64) *v1.WarehouseRow {
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_Contact{Contact: &v1.WarehouseContact{
		Id: id, Version: version, CreatedAt: timestamppb.New(sampleTime), CreatedVia: "import", CustomFields: "{}",
	}}}
}

func movementRow(id int64, amount string) *v1.WarehouseRow {
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_OrderMovement{OrderMovement: &v1.WarehouseOrderMovement{
		Id: id, Version: 5, OrderId: 1, Kind: "refunded", Currency: "EUR", Amount: amount, OccurredAt: timestamppb.New(sampleTime),
	}}}
}

func broadcastRow(id int64, name string) *v1.WarehouseRow {
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_Broadcast{Broadcast: &v1.WarehouseBroadcast{Id: id, Version: 5, Name: name}}}
}

func automationRow(id int64, name string) *v1.WarehouseRow {
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_Automation{Automation: &v1.WarehouseAutomation{Id: id, Version: 5, Name: name}}}
}

// checkEveryColumn fails for a type of the contract that the adapter has no type of its database for: the
// tables have a column of each.
func checkEveryColumn(t testing.TB, feed feedOf) {
	for _, table := range warehouse.Tables() {
		samples, there := warehouseSamples[table.GetName()]
		if !there {
			t.Fatalf("the suite has no rows of %s", table.GetName())
		}
		for _, column := range table.GetColumns() {
			if samples[0].want[column.GetName()] == nil {
				t.Errorf("the suite has no value for %s.%s", table.GetName(), column.GetName())
			}
		}
		feed.load(t, table, nil, samples[0].row, samples[1].row)
		feed.holds(t, table, samples[0].want, samples[1].want)
	}
}

func checkEmptyTable(t testing.TB, feed feedOf) {
	tags := warehouseTableNamed(t, "tags")
	feed.load(t, tags, nil)
	feed.holds(t, tags)
	if got := feed.tables(); !slices.Equal(got, []string{"tags"}) {
		t.Errorf("the database has the tables %v, want tags", got)
	}
	// Loaded again, it is still the feed's own.
	feed.load(t, tags, nil)
}

func checkManyRows(t testing.TB, feed feedOf) {
	tags := warehouseTableNamed(t, "tags")
	var rows []*v1.WarehouseRow
	var want []map[string]any
	// More than two messages of the stream.
	for id := range int64(2500) {
		name := fmt.Sprintf("tag %d", id+1)
		rows, want = append(rows, tagRow(id+1, 1, name)), append(want, map[string]any{"id": id + 1, "name": name})
	}
	feed.load(t, tags, nil, rows...)
	feed.holds(t, tags, want...)
}

func checkSentAgain(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	removals := []*v1.WarehouseRemoval{byRow(3)}
	rows := []*v1.WarehouseRow{eventRow(1, 5, "a", proto.Int64(10)), eventRow(2, 5, "b", nil)}
	for range 3 {
		feed.load(t, events, removals, rows...)
		feed.holds(t, events,
			map[string]any{"id": int64(1), "version": int64(5), "action": "a", "contact_id": int64(10)},
			map[string]any{"id": int64(2), "version": int64(5), "action": "b", "contact_id": nil})
	}
}

func checkNewerVersion(t testing.TB, feed feedOf) {
	tags := warehouseTableNamed(t, "tags")
	// In loads of their own, and then in one.
	feed.load(t, tags, nil, tagRow(1, 5, "old"), tagRow(2, 6, "new"))
	feed.load(t, tags, nil, tagRow(1, 6, "new"), tagRow(2, 5, "old"))
	feed.load(t, tags, nil, tagRow(3, 5, "old"), tagRow(3, 6, "new"), tagRow(4, 6, "new"), tagRow(4, 5, "old"))
	var want []map[string]any
	for id := range int64(4) {
		want = append(want, map[string]any{"id": id + 1, "version": int64(6), "name": "new"})
	}
	feed.holds(t, tags, want...)
}

// checkNewerVersionOfEveryTable gives the full row of each table the values of the other, and the older one again.
func checkNewerVersionOfEveryTable(t testing.TB, feed feedOf) {
	for _, table := range warehouse.Tables() {
		samples := warehouseSamples[table.GetName()]
		newer, version := proto.CloneOf(samples[1].row), sampleInteger+1
		row := newer.ProtoReflect()
		fields := row.Mutable(row.WhichOneof(row.Descriptor().Oneofs().ByName("row"))).Message()
		for name, value := range map[string]int64{table.GetKeyColumn(): 1, table.GetVersionColumn(): version} {
			fields.Set(fields.Descriptor().Fields().ByName(protoreflect.Name(name)), protoreflect.ValueOfInt64(value))
		}
		want := maps.Clone(samples[1].want)
		want[table.GetKeyColumn()], want[table.GetVersionColumn()] = int64(1), version
		if event := newer.GetEvent(); event != nil {
			// The versions of an Event share its action and its time.
			event.Action = samples[0].row.GetEvent().GetAction()
			want["action"] = event.GetAction()
		}
		feed.load(t, table, nil, samples[0].row)
		feed.load(t, table, nil, newer)
		feed.load(t, table, nil, samples[0].row)
		feed.holds(t, table, want)
	}
}

func checkRemovalByID(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	feed.load(t, events, nil, eventRow(1, 5, "a", nil), eventRow(2, 5, "b", nil))
	feed.load(t, events, nil, eventRow(1, 6, "a", proto.Int64(10)))
	// A row that was never there is no failure.
	feed.load(t, events, []*v1.WarehouseRemoval{byRow(1), byRow(99)})
	feed.holds(t, events, map[string]any{"id": int64(2), "action": "b"})
}

func checkRemovalByContact(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	feed.load(t, events, nil,
		eventRow(1, 5, "a", proto.Int64(10)), eventRow(2, 5, "b", proto.Int64(10)), eventRow(3, 5, "c", proto.Int64(11)), eventRow(4, 5, "d", nil))
	// An Event that outlives the person arrives without them in the same load.
	feed.load(t, events, []*v1.WarehouseRemoval{byContact(10)}, eventRow(1, 6, "a", nil))
	feed.holds(t, events,
		map[string]any{"id": int64(1), "version": int64(6), "contact_id": nil},
		map[string]any{"id": int64(3), "contact_id": int64(11)},
		map[string]any{"id": int64(4), "contact_id": nil})

	// The person's own row carries their id as its key.
	contacts := warehouseTableNamed(t, "contacts")
	feed.load(t, contacts, nil, contactRow(10, 5), contactRow(11, 5))
	feed.load(t, contacts, []*v1.WarehouseRemoval{byContact(10)})
	feed.holds(t, contacts, map[string]any{"id": int64(11)})

	tags := warehouseTableNamed(t, "tags")
	feed.load(t, tags, nil, tagRow(10, 5, "vip"))
	feed.load(t, tags, []*v1.WarehouseRemoval{byContact(10)})
	feed.holds(t, tags, map[string]any{"id": int64(10), "name": "vip"})
}

func checkAddedColumn(t testing.TB, feed feedOf) {
	contacts := warehouseTableNamed(t, "contacts")
	before := proto.CloneOf(contacts)
	before.Columns = slices.DeleteFunc(before.GetColumns(), func(column *v1.WarehouseColumn) bool {
		return column.GetName() == "city" || column.GetName() == "birthday"
	})
	samples := warehouseSamples["contacts"]
	first := proto.CloneOf(samples[0].row)
	first.GetContact().Id = 3
	feed.load(t, before, nil, first)
	feed.load(t, contacts, nil, samples[0].row)
	feed.holds(t, contacts, samples[0].want, map[string]any{"id": int64(3), "email": "ann@example.com", "city": nil, "birthday": nil})
	// The row sent again in the version it has, now with every column, fills those that were empty.
	feed.load(t, contacts, nil, first)
	feed.holds(t, contacts, samples[0].want, map[string]any{"id": int64(3), "email": "ann@example.com", "city": "Αθήνα", "birthday": sampleDate})
}

func checkOtherTables(t testing.TB, feed feedOf) {
	feed.database.MakeTable("customers")
	want := []string{"customers"}
	for _, table := range warehouse.Tables() {
		feed.load(t, table, []*v1.WarehouseRemoval{byRow(7), byContact(7)}, warehouseSamples[table.GetName()][0].row)
		want = append(want, table.GetName())
	}
	slices.Sort(want)
	if got := feed.tables(); !slices.Equal(got, want) {
		t.Errorf("the database has the tables %v, want %v", got, want)
	}
	checkStrangersRow(t, feed.database, "customers")
}

// checkStrangersRow wants a table of MakeTable as it was made.
func checkStrangersRow(t testing.TB, database TestedDatabase, table string) {
	t.Helper()
	if got := database.Rows(table); !reflect.DeepEqual(got, []map[string]any{{"id": int64(7)}}) {
		t.Errorf("the table %s of somebody else's now holds %v", table, got)
	}
}

func checkUnmarkedTable(t testing.TB, feed feedOf) {
	feed.database.MakeTable("events")
	feed.check(t, "events")
	feed.refused(t, warehouseTableNamed(t, "events"), eventRow(1, 5, "a", nil))
	if got := feed.database.Tables(); !slices.Equal(got, []string{"events"}) {
		t.Errorf("the database has the tables %v, want events", got)
	}
	checkStrangersRow(t, feed.database, "events")
}

func checkTableOfAnotherFeed(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	other := feed
	other.name = "another-feed"
	other.load(t, events, nil, eventRow(1, 5, "a", nil))
	feed.check(t, "events")
	other.check(t)
	feed.refused(t, events, eventRow(1, 6, "b", nil))
	feed.holds(t, events, map[string]any{"id": int64(1), "version": int64(5), "action": "a"})
	other.load(t, events, nil, eventRow(2, 5, "c", nil))
}

// checkMissingTable goes through every table: an adapter may keep some in another way.
func checkMissingTable(t testing.TB, feed feedOf) {
	for _, table := range warehouse.Tables() {
		samples := warehouseSamples[table.GetName()]
		var views []*v1.WarehouseView
		if table.GetName() == "events" {
			views = append(views, clicks())
		}
		target := feed.target(table)
		target.Continues = true
		send := func(rows ...*v1.WarehouseRow) (*v1.LoadWarehouseTableResponse, error) {
			return feed.executor.LoadWarehouseTable(t.Context(), target, each([]*v1.WarehouseRemoval{byRow(99)}), each(rows))
		}
		missing := func() {
			t.Helper()
			before := feed.database.Tables()
			target.Views = views
			response, err := send(samples[1].row)
			target.Views = nil
			if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED || !response.GetMissingTable() ||
				response.GetForeignTable() || response.GetIncompleteReload() {
				t.Errorf("a load that continues %s, which is not there, answers %v, %v", table.GetName(), response, err)
			}
			if got := feed.database.Tables(); !slices.Equal(got, before) {
				t.Errorf("the refused load of %s left %v, want %v", table.GetName(), got, before)
			}
		}
		missing()
		feed.load(t, table, nil, samples[0].row)
		if response, err := send(samples[1].row); err != nil || response.GetIssue() != nil {
			t.Errorf("a load that continues %s answers %v, %v", table.GetName(), response, err)
		}
		feed.holds(t, table, samples[0].want, samples[1].want)

		feed.database.Drop(table.GetName())
		missing()
		feed.part(t, table, &v1.WarehouseReload{Name: "reload-1", First: true, Last: true}, nil, samples[0].row)
		// The table beside is not the one that was dropped, and the refusal does not take it away.
		missing()
		feed.swapped(t, table, "reload-1", views...)
		if response, err := send(samples[1].row); err != nil || response.GetIssue() != nil {
			t.Errorf("a load that continues %s after a swap answers %v, %v", table.GetName(), response, err)
		}
		feed.holds(t, table, samples[0].want, samples[1].want)
	}
	// A name that is taken is told first.
	tags := warehouseTableNamed(t, "tags")
	feed.database.Drop("tags")
	other := feed
	other.name = "another-feed"
	target := other.target(warehouseTableNamed(t, "orders"))
	target.Continues = true
	response, err := feed.executor.LoadWarehouseTable(t.Context(), target, nil, nil)
	if err != nil || !response.GetForeignTable() || response.GetMissingTable() {
		t.Errorf("a load that continues a foreign table answers %v, %v", response, err)
	}
	// Without the word of the caller the table is made.
	feed.load(t, tags, nil, tagRow(1, 5, "vip"))
	feed.holds(t, tags, map[string]any{"id": int64(1), "name": "vip"})
}

func property(name string, kind v1.WarehouseType, path ...string) *v1.WarehouseViewProperty {
	return &v1.WarehouseViewProperty{Name: name, Type: kind, Path: path}
}

func eventWith(id int64, action, properties string) *v1.WarehouseRow {
	row := eventRow(id, 5, action, nil)
	row.GetEvent().Properties = properties
	return row
}

// checkViewColumns fails for a type of the contract that the adapter cannot read from a property.
func checkViewColumns(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	// The action has what a text in a statement has to escape.
	const action = `it's "done" \ 冬`
	view := &v1.WarehouseView{
		Name: "every_type", Action: action, Columns: []string{"id", "occurred_at", "contact_id"},
		Properties: []*v1.WarehouseViewProperty{
			property("text", v1.WarehouseType_WAREHOUSE_TYPE_TEXT, "aText"),
			property("integer", v1.WarehouseType_WAREHOUSE_TYPE_INTEGER, "anInteger"),
			property("number", v1.WarehouseType_WAREHOUSE_TYPE_NUMBER, "aNumber"),
			property("boolean", v1.WarehouseType_WAREHOUSE_TYPE_BOOLEAN, "aBoolean"),
			property("time", v1.WarehouseType_WAREHOUSE_TYPE_TIME, "aTime"),
			property("date", v1.WarehouseType_WAREHOUSE_TYPE_DATE, "aDate"),
			property("decimal", v1.WarehouseType_WAREHOUSE_TYPE_DECIMAL, "aDecimal"),
			property("json", v1.WarehouseType_WAREHOUSE_TYPE_JSON, "anObject"),
			property("integers", v1.WarehouseType_WAREHOUSE_TYPE_INTEGER_LIST, "integers"),
			property("objects", v1.WarehouseType_WAREHOUSE_TYPE_JSON_LIST, "objects"),
			property("nested", v1.WarehouseType_WAREHOUSE_TYPE_TEXT, "anObject", "device", "type"),
		},
	}
	read := lo.SliceToMap(view.GetProperties(), func(property *v1.WarehouseViewProperty) (v1.WarehouseType, bool) {
		return property.GetType(), true
	})
	for number, name := range v1.WarehouseType_name {
		if number != 0 && !read[v1.WarehouseType(number)] {
			t.Errorf("the suite has no property of the type %s", name)
		}
	}
	empty := map[string]any{
		"occurred_at": sampleTime, "contact_id": nil, "text": nil, "integer": nil, "number": nil, "boolean": nil, "time": nil, "date": nil,
		"decimal": nil, "json": json.RawMessage(`{}`), "integers": []int64{}, "objects": []json.RawMessage{}, "nested": nil,
	}
	but := func(changes map[string]any) map[string]any {
		row := maps.Clone(empty)
		maps.Copy(row, changes)
		return row
	}
	full := eventWith(1, action, `{"aText":"2026-03-04T05:06:07Z","anInteger":9007199254740993,"aNumber":0.25,"aBoolean":false,
		"aTime":"2026-03-04T07:06:07.123457+02:00","aDate":"1948-02-29","aDecimal":"-12345678901234567890123456789.123456789",
		"anObject":{"device":{"type":"phone"},"seats":3},"integers":[9007199254740993,7],"objects":[{"sku":"a"},{"sku":"b"}]}`)
	full.GetEvent().ContactId = proto.Int64(10)
	feed.loadWith(t, events, []*v1.WarehouseView{view},
		full,
		eventWith(2, action, `{}`),
		eventWith(3, action, `{"aText":null,"anInteger":null,"aNumber":null,"aBoolean":null,"aTime":null,"aDate":null,"aDecimal":null,
			"anObject":null,"integers":null,"objects":null}`),
		// Values of other types, which must not fail the query.
		eventWith(4, action, `{"aText":{"a":1},"anInteger":"abc","aNumber":"abc","aBoolean":"abc","aTime":"abc","aDate":"abc","aDecimal":"abc",
			"anObject":"abc","integers":"abc","objects":"abc"}`),
		eventWith(5, action, `{"aText":3,"anInteger":2.5,"aNumber":true,"aBoolean":1,"aTime":3,"aDate":3,"aDecimal":true,
			"anObject":[1],"integers":["a"],"objects":[1]}`),
		eventWith(6, action, `{"aText":true}`),
		eventWith(7, "another", `{"aText":"left out"}`))
	feed.shows(t, events, view,
		but(map[string]any{
			"id": int64(1), "contact_id": int64(10), "text": "2026-03-04T05:06:07Z", "integer": sampleInteger, "number": 0.25, "boolean": false, "time": sampleTime,
			"date": sampleDate, "decimal": sampleDecimal, "json": json.RawMessage(`{"seats":3,"device":{"type":"phone"}}`),
			"integers": []int64{sampleInteger, 7}, "objects": []json.RawMessage{json.RawMessage(`{"sku":"a"}`), json.RawMessage(`{"sku":"b"}`)}, "nested": "phone",
		}),
		but(map[string]any{"id": int64(2)}),
		but(map[string]any{"id": int64(3)}),
		but(map[string]any{"id": int64(4)}),
		but(map[string]any{"id": int64(5), "text": "3"}),
		but(map[string]any{"id": int64(6), "text": "true"}))
}

func checkViewNumbers(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	view := &v1.WarehouseView{
		Name: "order_completed", Action: "order.completed", Columns: []string{"id"},
		Properties: []*v1.WarehouseViewProperty{property("amount", v1.WarehouseType_WAREHOUSE_TYPE_NUMBER, "amount")},
	}
	feed.loadWith(t, events, []*v1.WarehouseView{view},
		eventWith(1, "order.completed", `{"amount":3}`), eventWith(2, "order.completed", `{"amount":0.25}`),
		eventWith(3, "order.completed", `{"amount":-40}`), eventWith(4, "order.completed", `{}`))
	feed.shows(t, events, view,
		map[string]any{"id": int64(1), "amount": float64(3)}, map[string]any{"id": int64(2), "amount": 0.25},
		map[string]any{"id": int64(3), "amount": float64(-40)}, map[string]any{"id": int64(4), "amount": nil})
}

// clicks shows the clicks of people.
func clicks(properties ...*v1.WarehouseViewProperty) *v1.WarehouseView {
	return &v1.WarehouseView{
		Name: "message_clicked", Action: "message.clicked", WithoutMachine: true, Columns: []string{"id", "contact_id", "broadcast_id"}, Properties: properties,
	}
}

func checkViewWithoutMachine(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	software := eventRow(2, 5, "message.clicked", proto.Int64(10))
	software.GetEvent().Machine = true
	people, all := clicks(), clicks()
	all.Name, all.WithoutMachine = "every_click", false
	feed.loadWith(t, events, []*v1.WarehouseView{people, all}, eventRow(1, 5, "message.clicked", proto.Int64(10)), software)
	person, machine := map[string]any{"id": int64(1), "contact_id": int64(10)}, map[string]any{"id": int64(2), "contact_id": int64(10)}
	feed.shows(t, events, people, person)
	feed.shows(t, events, all, person, machine)
	feed.holds(t, events, person, machine)
}

func checkViewPlaceholder(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	filled := property("campaign", v1.WarehouseType_WAREHOUSE_TYPE_TEXT, "utm_campaign")
	filled.WithoutPlaceholder = true
	view := &v1.WarehouseView{
		Name: "visit_started", Action: "visit.started", Columns: []string{"id"},
		Properties: []*v1.WarehouseViewProperty{filled, property("sent", v1.WarehouseType_WAREHOUSE_TYPE_TEXT, "utm_campaign")},
	}
	var rows []*v1.WarehouseRow
	var want []map[string]any
	for i, visit := range []struct{ sent, campaign any }{
		{"{campaignid}", nil}, {"{{campaign.name}}", nil}, {"__CAMPAIGN_NAME__", nil}, {nil, nil},
		{"spring", "spring"}, {"spring {campaignid}", "spring {campaignid}"}, {"{}", "{}"}, {"__spring__", "__spring__"}, {"{a}{b}", "{a}{b}"}, {"it's \\{a}", "it's \\{a}"},
	} {
		sent, err := json.Marshal(map[string]any{"utm_campaign": visit.sent})
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, eventWith(int64(i+1), "visit.started", string(sent)))
		want = append(want, map[string]any{"id": int64(i + 1), "campaign": visit.campaign, "sent": visit.sent})
	}
	feed.loadWith(t, events, []*v1.WarehouseView{view}, rows...)
	feed.shows(t, events, view, want...)
}

func checkViewChanged(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	text, integer := v1.WarehouseType_WAREHOUSE_TYPE_TEXT, v1.WarehouseType_WAREHOUSE_TYPE_INTEGER
	before := clicks(property("url", text, "url"), property("seats", text, "seats"))
	feed.loadWith(t, events, []*v1.WarehouseView{before}, eventWith(1, "message.clicked", `{"url":"https://example.com","seats":3,"surface":"button"}`))
	feed.shows(t, events, before, map[string]any{"id": int64(1), "url": "https://example.com", "seats": "3"})
	// A load that names no view leaves it as it is.
	feed.load(t, events, nil)
	feed.shows(t, events, before, map[string]any{"id": int64(1), "url": "https://example.com", "seats": "3"})

	// It gains a column, which the rows loaded before have too.
	gained := clicks(property("url", text, "url"), property("surface", text, "surface"), property("seats", text, "seats"))
	for range 2 {
		feed.loadWith(t, events, []*v1.WarehouseView{gained})
		feed.shows(t, events, gained, map[string]any{"id": int64(1), "url": "https://example.com", "surface": "button", "seats": "3"})
	}

	// It loses one, and another changes its type.
	changed := clicks(property("surface", text, "surface"), property("seats", integer, "seats"))
	feed.loadWith(t, events, []*v1.WarehouseView{changed})
	feed.shows(t, events, changed, map[string]any{"id": int64(1), "surface": "button", "seats": int64(3)})
}

// spendRow is spend of a campaign, id empty for one that has only a name.
func spendRow(row, version int64, day, id, name string) *v1.WarehouseRow {
	spend := &v1.WarehouseAdSpend{Id: row, Version: version, Origin: "file", CampaignName: name, Day: day, Currency: "EUR", Spend: "1.50"}
	if id != "" {
		spend.CampaignId = proto.String(id)
	}
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_AdSpend{AdSpend: spend}}
}

func checkViewSubject(t testing.TB, feed feedOf) {
	table := warehouseTableNamed(t, "ad_spend")
	view := &v1.WarehouseView{
		Name: "campaign_spend", Columns: []string{"id", "campaign_id", "campaign_name", "day", "spend"},
		Subject: &v1.WarehouseViewSubject{Name: "campaign", KnownById: "campaign_has_id", IdColumn: "campaign_id", NameColumn: "campaign_name"},
	}
	var want []map[string]any
	is := func(row int64, campaign string, id bool) {
		want = append(want, map[string]any{"id": row, "spend": "1.50", "campaign": campaign, "campaign_has_id": id})
	}
	shows := func() {
		t.Helper()
		feed.shows(t, table, view, want...)
		want = nil
	}
	feed.loadWith(t, table, []*v1.WarehouseView{view},
		spendRow(1, 5, "2024-01-01", "1", "Spring"), spendRow(2, 5, "2026-03-04", "", "Spring"),
		// One campaign goes by two names, and the ids of a day long past count.
		spendRow(3, 5, "2024-01-02", "1", "Spring sale"), spendRow(4, 5, "2026-03-04", "", "Spring sale"),
		spendRow(5, 5, "2024-01-01", "2", "Brand"), spendRow(6, 5, "2024-01-01", "3", "Brand"), spendRow(7, 5, "2026-03-04", "", "Brand"),
		spendRow(8, 5, "2026-03-04", "", "Alone"), spendRow(9, 5, "2026-03-04", "", "spring"),
		// An id that reads as the name of another campaign.
		spendRow(10, 5, "2026-03-04", "Alone", "Another"))
	is(1, "1", true)
	is(2, "1", true)
	is(3, "1", true)
	is(4, "1", true)
	is(5, "2", true)
	is(6, "3", true)
	is(7, "Brand", false)
	is(8, "Alone", false)
	is(9, "spring", false)
	is(10, "Alone", true)
	shows()

	// Only the newest version of a row gives a name, and a removed row gives none.
	target := feed.target(table)
	target.Views = []*v1.WarehouseView{view}
	feed.send(t, target, []*v1.WarehouseRemoval{byRow(1)}, spendRow(6, 6, "2024-01-01", "3", "Brand abroad"))
	is(2, "Spring", false)
	is(3, "1", true)
	is(4, "1", true)
	is(5, "2", true)
	is(6, "3", true)
	is(7, "2", true)
	is(8, "Alone", false)
	is(9, "spring", false)
	is(10, "Alone", true)
	shows()

	// It reads the table that takes the place of this one.
	feed.part(t, table, &v1.WarehouseReload{Name: "reload-1", First: true, Last: true}, nil,
		spendRow(2, 5, "2026-03-04", "", "Spring"), spendRow(11, 5, "2024-01-01", "4", "Spring"))
	feed.swapped(t, table, "reload-1")
	is(2, "4", true)
	is(11, "4", true)
	shows()
}

// checkViewReadByAnother changes a view under one of the customer's. A database that binds the two may refuse the
// change, which neither ends the load nor breaks the customer's view.
func checkViewReadByAnother(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	text, integer := v1.WarehouseType_WAREHOUSE_TYPE_TEXT, v1.WarehouseType_WAREHOUSE_TYPE_INTEGER
	feed.loadWith(t, events, []*v1.WarehouseView{clicks(property("url", text, "url"), property("seats", text, "seats"))},
		eventWith(1, "message.clicked", `{"url":"https://example.com","seats":3,"surface":"button"}`))
	feed.database.MakeView("own_clicks", "message_clicked")
	reads := func(want ...int64) {
		t.Helper()
		got := lo.Map(feed.database.Rows("own_clicks"), func(row map[string]any, _ int) int64 { return row["id"].(int64) })
		if !slices.Equal(got, want) {
			t.Errorf("the customer's view shows %v, want %v", got, want)
		}
	}
	// A column more is no reason to leave the view as it is.
	gained := clicks(property("surface", text, "surface"), property("url", text, "url"), property("seats", text, "seats"))
	feed.loadWith(t, events, []*v1.WarehouseView{gained}, eventWith(2, "message.clicked", `{}`))
	feed.shows(t, events, gained, map[string]any{"id": int64(1), "surface": "button", "seats": "3"}, map[string]any{"id": int64(2), "surface": nil})
	reads(1, 2)
	for id := range int64(2) {
		feed.loadWith(t, events, []*v1.WarehouseView{clicks(property("seats", integer, "seats"))}, eventWith(id+3, "message.clicked", `{}`))
	}
	reads(1, 2, 3, 4)
}

func checkForeignView(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	feed.database.MakeTable("customers")
	feed.database.MakeTable("message_clicked")
	feed.database.MakeView("every_click", "customers")
	taken, view, own := clicks(), clicks(), clicks()
	view.Name, own.Name = "every_click", "first_clicks"
	target := feed.target(events)
	target.Views = []*v1.WarehouseView{own, taken, view}
	before := feed.database.Tables()
	response, err := feed.executor.LoadWarehouseTable(t.Context(), target, nil, each([]*v1.WarehouseRow{eventRow(1, 5, "message.clicked", nil)}))
	if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED || response.GetForeignTable() ||
		!slices.Equal(slices.Sorted(slices.Values(response.GetForeignViews())), []string{"every_click", "message_clicked"}) {
		t.Errorf("a load with foreign views answers %v, %v", response, err)
	}
	if got := feed.database.Tables(); !slices.Equal(got, before) {
		t.Errorf("a refused load left the tables %v, want %v", got, before)
	}
	checkStrangersRow(t, feed.database, "message_clicked")
	checkStrangersRow(t, feed.database, "every_click")
}

// part sends a part of a load anew that has to succeed.
func (f feedOf) part(t testing.TB, table *v1.WarehouseTable, reload *v1.WarehouseReload, removals []*v1.WarehouseRemoval, rows ...*v1.WarehouseRow) {
	t.Helper()
	target := f.target(table)
	target.Reload = reload
	f.send(t, target, removals, rows...)
}

func (f feedOf) swap(t testing.TB, table *v1.WarehouseTable, name string, views ...*v1.WarehouseView) (*v1.SwapWarehouseTableResponse, error) {
	t.Helper()
	target := f.target(table)
	target.Views, target.Reload = views, &v1.WarehouseReload{Name: name}
	return f.executor.SwapWarehouseTable(t.Context(), target)
}

// swapped asks for a swap that has to succeed.
func (f feedOf) swapped(t testing.TB, table *v1.WarehouseTable, name string, views ...*v1.WarehouseView) {
	t.Helper()
	if response, err := f.swap(t, table, name, views...); err != nil || response.GetIssue() != nil {
		t.Fatalf("a swap of %s answers %v, %v", table.GetName(), response, err)
	}
}

// stands wants the tables that stood before, and nothing more that the adapter keeps for itself.
func (f feedOf) stands(t testing.TB, before []string) {
	t.Helper()
	plain := slices.DeleteFunc(slices.Clone(before), func(name string) bool { return strings.Contains(name, "__") })
	if got := f.database.Tables(); len(got) != len(before) || !slices.Equal(f.tables(), plain) {
		t.Errorf("the database has the tables %v, want %v", got, before)
	}
}

func checkReload(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	text := v1.WarehouseType_WAREHOUSE_TYPE_TEXT
	view, unnamed := clicks(), clicks()
	unnamed.Name = "every_click"
	click := func(id int64) *v1.WarehouseRow {
		return eventWith(id, "message.clicked", `{"url":"https://example.com"}`)
	}
	feed.loadWith(t, events, []*v1.WarehouseView{view, unnamed}, click(1), click(2))
	// A view of the customer's own is not lost with the old table.
	feed.database.MakeView("own_view", "events")
	before := feed.database.Tables()
	reads := func(ids ...int64) {
		t.Helper()
		want := lo.Map(ids, func(id int64, _ int) map[string]any { return map[string]any{"id": id} })
		feed.holds(t, events, want...)
		feed.shows(t, events, view, want...)
		feed.shows(t, events, unnamed, want...)
		if got := feed.database.Rows("own_view"); !slices.EqualFunc(got, want, func(a, b map[string]any) bool { return reflect.DeepEqual(a, b) }) {
			t.Errorf("the customer's view shows %v, want %v", got, want)
		}
	}

	feed.part(t, events, &v1.WarehouseReload{Name: "reload-1", First: true}, nil, click(2), click(3), click(4))
	reads(1, 2)
	middle := &v1.WarehouseReload{Name: "reload-1"}
	for range 2 {
		// A part sent again changes nothing in the end.
		feed.part(t, events, middle, []*v1.WarehouseRemoval{byRow(4)}, click(5))
	}
	reads(1, 2)
	feed.part(t, events, &v1.WarehouseReload{Name: "reload-1", Last: true}, nil, click(6))
	reads(1, 2)
	view = clicks(property("url", text, "url"))
	feed.swapped(t, events, "reload-1", view)
	reads(2, 3, 5, 6)
	feed.shows(t, events, view, map[string]any{"id": int64(2), "url": "https://example.com"}, map[string]any{"id": int64(3)},
		map[string]any{"id": int64(5)}, map[string]any{"id": int64(6)})
	feed.stands(t, before)

	// The new table is the feed's own, and goes on.
	feed.check(t)
	feed.load(t, events, []*v1.WarehouseRemoval{byRow(2)}, click(7))
	reads(3, 5, 6, 7)

	// And so does the next load anew.
	feed.part(t, events, &v1.WarehouseReload{Name: "reload-2", First: true, Last: true}, nil, click(8))
	reads(3, 5, 6, 7)
	feed.swapped(t, events, "reload-2")
	reads(8)
	feed.stands(t, before)
}

// checkReloadOfNoTable goes through every table: an adapter may keep some in another way.
func checkReloadOfNoTable(t testing.TB, feed feedOf) {
	for _, table := range warehouse.Tables() {
		samples := warehouseSamples[table.GetName()]
		var views []*v1.WarehouseView
		if table.GetName() == "events" {
			views = append(views, clicks())
		}
		feed.part(t, table, &v1.WarehouseReload{Name: "reload-1", First: true}, nil, samples[0].row)
		if got := feed.database.Rows(table.GetName()); len(got) != 0 {
			t.Errorf("%s shows %v before the swap", table.GetName(), got)
		}
		feed.part(t, table, &v1.WarehouseReload{Name: "reload-1", Last: true}, nil, samples[1].row)
		feed.swapped(t, table, "reload-1", views...)
		feed.holds(t, table, samples[0].want, samples[1].want)
		// The one Event with this action was made by software.
		for _, view := range views {
			feed.shows(t, table, view)
		}
	}
}

func checkReloadBegunAgain(t testing.TB, feed feedOf) {
	tags := warehouseTableNamed(t, "tags")
	feed.load(t, tags, nil, tagRow(1, 5, "present"))
	before := feed.database.Tables()
	feed.part(t, tags, &v1.WarehouseReload{Name: "reload-1", First: true}, nil, tagRow(2, 5, "left behind"))
	broken := errors.New("the rows could not be read")
	target := feed.target(tags)
	target.Reload = &v1.WarehouseReload{Name: "reload-1", Last: true}
	if response, err := feed.executor.LoadWarehouseTable(t.Context(), target, nil, brokenAfter([]*v1.WarehouseRow{tagRow(3, 5, "left behind")}, broken)); !errors.Is(err, broken) {
		t.Errorf("a part that broke off answers %v, %v", response, err)
	}
	// Its last part broke off, so it is not full.
	feed.refusesIncomplete(t, tags, "reload-1")

	feed.part(t, tags, &v1.WarehouseReload{Name: "reload-2", First: true}, nil, tagRow(4, 5, "new"))
	// The first part sent again begins the load again.
	feed.part(t, tags, &v1.WarehouseReload{Name: "reload-2", First: true}, nil, tagRow(5, 5, "new"))
	// The broken load can neither go on in the table of the new one nor swap it.
	feed.refusesPart(t, tags, "reload-1", tagRow(6, 5, "left behind"))
	feed.part(t, tags, &v1.WarehouseReload{Name: "reload-2", Last: true}, nil, tagRow(7, 5, "new"))
	feed.refusesIncomplete(t, tags, "reload-1")
	feed.holds(t, tags, map[string]any{"id": int64(1), "name": "present"})
	feed.swapped(t, tags, "reload-2")
	feed.holds(t, tags, map[string]any{"id": int64(5), "name": "new"}, map[string]any{"id": int64(7), "name": "new"})
	feed.stands(t, before)
}

func checkAbandonedReload(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	feed.load(t, events, nil, eventRow(1, 5, "a", proto.Int64(10)))
	before := feed.database.Tables()
	feed.part(t, events, &v1.WarehouseReload{Name: "reload-1", First: true, Last: true}, nil, eventRow(1, 5, "a", proto.Int64(10)))
	// Otherwise a person erased here would stay there.
	feed.load(t, events, []*v1.WarehouseRemoval{byContact(10)})
	feed.stands(t, before)
	feed.refusesIncomplete(t, events, "reload-1")
	feed.holds(t, events)
}

// refusesIncomplete asks for a swap that has to be refused, as no full table of the load stands.
func (f feedOf) refusesIncomplete(t testing.TB, table *v1.WarehouseTable, name string) {
	t.Helper()
	response, err := f.swap(t, table, name)
	if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED || !response.GetIncompleteReload() || response.GetForeignTable() {
		t.Errorf("a swap of an unfinished %s answers %v, %v", table.GetName(), response, err)
	}
}

// refusesPart sends a part that goes on with a load that does not stand.
func (f feedOf) refusesPart(t testing.TB, table *v1.WarehouseTable, name string, row *v1.WarehouseRow) {
	t.Helper()
	target := f.target(table)
	target.Reload = &v1.WarehouseReload{Name: name, Last: true}
	response, err := f.executor.LoadWarehouseTable(t.Context(), target, nil, each([]*v1.WarehouseRow{row}))
	if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED || !response.GetIncompleteReload() || response.GetForeignTable() {
		t.Errorf("a part of a load of %s that does not stand answers %v, %v", table.GetName(), response, err)
	}
}

func checkEarlySwap(t testing.TB, feed feedOf) {
	tags := warehouseTableNamed(t, "tags")
	feed.refusesIncomplete(t, tags, "reload-1")
	feed.refusesPart(t, tags, "reload-1", tagRow(2, 5, "new"))
	if got := feed.database.Tables(); len(got) != 0 {
		t.Errorf("refused calls left the tables %v", got)
	}
	feed.load(t, tags, nil, tagRow(1, 5, "present"))
	feed.refusesIncomplete(t, tags, "reload-1")
	feed.part(t, tags, &v1.WarehouseReload{Name: "reload-1", First: true}, nil, tagRow(2, 5, "new"))
	feed.refusesIncomplete(t, tags, "reload-1")
	feed.part(t, tags, &v1.WarehouseReload{Name: "reload-1"}, nil, tagRow(3, 5, "new"))
	feed.refusesIncomplete(t, tags, "reload-1")
	feed.holds(t, tags, map[string]any{"id": int64(1), "name": "present"})
	// A refusal ends nothing.
	feed.part(t, tags, &v1.WarehouseReload{Name: "reload-1", Last: true}, nil)
	feed.swapped(t, tags, "reload-1")
	feed.holds(t, tags, map[string]any{"id": int64(2)}, map[string]any{"id": int64(3)})
}

func checkSwapAgain(t testing.TB, feed feedOf) {
	tags := warehouseTableNamed(t, "tags")
	feed.load(t, tags, nil, tagRow(1, 5, "old"))
	before := feed.database.Tables()
	feed.part(t, tags, &v1.WarehouseReload{Name: "reload-1", First: true, Last: true}, nil, tagRow(2, 5, "new"))
	for range 2 {
		feed.swapped(t, tags, "reload-1")
		feed.holds(t, tags, map[string]any{"id": int64(2), "name": "new"})
		feed.stands(t, before)
	}
}

func checkForeignReload(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	feed.part(t, events, &v1.WarehouseReload{Name: "reload-1", First: true, Last: true}, nil, eventRow(1, 5, "message.clicked", nil))
	foreign := func(name string, response interface {
		GetIssue() *v1.Issue
		GetForeignTable() bool
		GetForeignViews() []string
	}, err error, table bool, views ...string) {
		t.Helper()
		if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED || response.GetForeignTable() != table ||
			!slices.Equal(response.GetForeignViews(), views) {
			t.Errorf("%s answers %v, %v", name, response, err)
		}
	}
	// Somebody took the names meanwhile.
	feed.database.MakeTable("message_clicked")
	response, err := feed.swap(t, events, "reload-1", clicks())
	foreign("a swap with a foreign view", response, err, false, "message_clicked")
	feed.database.MakeTable("events")
	response, err = feed.swap(t, events, "reload-1")
	foreign("a swap with a foreign table", response, err, true)
	target := feed.target(events)
	target.Reload = &v1.WarehouseReload{Name: "reload-2", First: true}
	part, err := feed.executor.LoadWarehouseTable(t.Context(), target, nil, nil)
	foreign("a part beside a foreign table", part, err, true)
	checkStrangersRow(t, feed.database, "message_clicked")
	checkStrangersRow(t, feed.database, "events")
}

func checkConnectionCheck(t testing.TB, feed feedOf) {
	feed.check(t)
	if got := feed.database.Tables(); len(got) != 0 {
		t.Errorf("the check left the tables %v", got)
	}
}

func checkCallersError(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	broken := errors.New("the rows could not be read")
	var rows []*v1.WarehouseRow
	var want []map[string]any
	for id := range int64(1500) {
		rows, want = append(rows, eventRow(id+1, 5, "a", nil)), append(want, map[string]any{"id": id + 1})
	}
	for name, lists := range map[string]struct {
		removals integrations.WarehouseRemovalList
		rows     integrations.WarehouseRowList
	}{
		"the removals": {brokenAfter([]*v1.WarehouseRemoval{byRow(1)}, broken), each(rows)},
		"the rows":     {nil, brokenAfter(rows, broken)},
	} {
		if response, err := feed.executor.LoadWarehouseTable(t.Context(), feed.target(events), lists.removals, lists.rows); !errors.Is(err, broken) {
			t.Errorf("an error in %s answers %v, %v", name, response, err)
		}
	}
	// The same load goes through later, whatever of it was written.
	feed.load(t, events, nil, rows...)
	feed.holds(t, events, want...)
}

func checkDeadline(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	feed.load(t, events, nil, eventRow(1, 5, "a", nil))
	release := sync.OnceFunc(feed.database.Hold("events"))
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	response, err := feed.executor.LoadWarehouseTable(ctx, feed.target(events), nil, each([]*v1.WarehouseRow{eventRow(2, 5, "b", nil)}))
	if err == nil && response.GetIssue() == nil {
		t.Fatal("a load that could write nothing reports a success")
	}
	// The clocks of the server and the caller differ a little, and so may what ends a statement there.
	<-ctx.Done()
	time.Sleep(time.Second)
	release()
	time.Sleep(500 * time.Millisecond)
	feed.holds(t, events, map[string]any{"id": int64(1)})
	feed.load(t, events, nil, eventRow(3, 5, "c", nil))
	feed.holds(t, events, map[string]any{"id": int64(1)}, map[string]any{"id": int64(3)})
}
