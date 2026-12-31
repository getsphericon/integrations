package warehouse_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/warehouse"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The names and the types are what a customer's queries are written against.
func TestTheTablesOfAFeedAreDescribedByTheirRows(t *testing.T) {
	want := `events (contact in contact_id)
  id INTEGER, version INTEGER, action TEXT, occurred_at TIME, contact_id INTEGER?, broadcast_id INTEGER?, automation_id INTEGER?, channel TEXT?, machine BOOLEAN, properties JSON
contacts (contact in id)
  id INTEGER, version INTEGER, created_at TIME, subject_id TEXT?, email TEXT?, phone TEXT?, first_name TEXT?, last_name TEXT?, time_zone TEXT?, country TEXT?, locale TEXT?, birthday DATE?, city TEXT?, avatar TEXT?, created_via TEXT, custom_fields JSON, tag_ids INTEGER_LIST, first_source_kind TEXT?, first_source_occurred_at TIME?, first_source_campaign_id TEXT?, first_source_campaign_name TEXT?, first_source_utm_source TEXT?, first_source_utm_medium TEXT?, first_source_utm_term TEXT?, first_source_utm_content TEXT?, first_source_referrer TEXT?, first_source_broadcast_id INTEGER?, first_source_automation_id INTEGER?, last_source_kind TEXT?, last_source_occurred_at TIME?, last_source_campaign_id TEXT?, last_source_campaign_name TEXT?, last_source_utm_source TEXT?, last_source_utm_medium TEXT?, last_source_utm_term TEXT?, last_source_utm_content TEXT?, last_source_referrer TEXT?, last_source_broadcast_id INTEGER?, last_source_automation_id INTEGER?
orders (contact in contact_id)
  id INTEGER, version INTEGER, external_id TEXT, contact_id INTEGER?, currency TEXT, lines JSON_LIST, broadcast_id INTEGER?, automation_id INTEGER?, credited_channel TEXT?, credited_click_at TIME?
order_movements (contact in )
  id INTEGER, version INTEGER, order_id INTEGER, kind TEXT, currency TEXT, amount DECIMAL, occurred_at TIME
broadcasts (contact in )
  id INTEGER, version INTEGER, name TEXT
automations (contact in )
  id INTEGER, version INTEGER, name TEXT
tags (contact in )
  id INTEGER, version INTEGER, name TEXT
ad_spend (contact in )
  id INTEGER, version INTEGER, origin TEXT, account_id TEXT?, campaign_id TEXT?, campaign_name TEXT, day DATE, currency TEXT, spend DECIMAL, impressions INTEGER?, clicks INTEGER?
`
	var got strings.Builder
	used := map[v1.WarehouseType]bool{}
	for _, table := range warehouse.Tables() {
		if table.GetKeyColumn() != "id" || table.GetVersionColumn() != "version" {
			t.Errorf("%s has the key %q and the version %q", table.GetName(), table.GetKeyColumn(), table.GetVersionColumn())
		}
		var columns []string
		for _, column := range table.GetColumns() {
			used[column.GetType()] = true
			text := column.GetName() + " " + strings.TrimPrefix(column.GetType().String(), "WAREHOUSE_TYPE_")
			if column.GetNullable() {
				text += "?"
			}
			columns = append(columns, text)
		}
		fmt.Fprintf(&got, "%s (contact in %s)\n  %s\n", table.GetName(), table.GetContactColumn(), strings.Join(columns, ", "))
	}
	if got.String() != want {
		t.Errorf("the tables are\n%s\nwant\n%s", got.String(), want)
	}
	// The suite loads every column, so an adapter is asked for every type only when a column has it. A double is
	// the type of a view alone, and the suite has a view with every type.
	for number, name := range v1.WarehouseType_name {
		if number != 0 && v1.WarehouseType(number) != v1.WarehouseType_WAREHOUSE_TYPE_NUMBER && !used[v1.WarehouseType(number)] {
			t.Errorf("no column has the type %s", name)
		}
	}
}

func table(t *testing.T, name string) *v1.WarehouseTable {
	t.Helper()
	tables := warehouse.Tables()
	at := slices.IndexFunc(tables, func(one *v1.WarehouseTable) bool { return one.GetName() == name })
	if at < 0 {
		t.Fatalf("no table %s", name)
	}
	return tables[at]
}

func TestTheValuesOfARowFollowTheColumnsOfTheTable(t *testing.T) {
	contacts := table(t, "contacts")
	contacts.Columns = slices.DeleteFunc(contacts.GetColumns(), func(column *v1.WarehouseColumn) bool {
		return !slices.Contains([]string{"id", "version", "email", "birthday", "custom_fields", "tag_ids"}, column.GetName())
	})
	slices.Reverse(contacts.Columns)
	values, err := warehouse.Values(contacts, &v1.WarehouseRow{Row: &v1.WarehouseRow_Contact{Contact: &v1.WarehouseContact{
		Id: 1, Version: 5, CreatedAt: timestamppb.New(time.Unix(1_700_000_000, 0)), CreatedVia: "api", CustomFields: `{"plan":"pro"}`,
		Birthday: proto.String("1990-12-31"), TagIds: []int64{3, 1},
	}}})
	want := []any{[]int64{3, 1}, json.RawMessage(`{"plan":"pro"}`), time.Date(1990, time.December, 31, 0, 0, 0, 0, time.UTC), nil, int64(5), int64(1)}
	if err != nil || !reflect.DeepEqual(values, want) {
		t.Errorf("the values are %#v, %v, want %#v", values, err, want)
	}

	movements := table(t, "order_movements")
	values, err = warehouse.Values(movements, &v1.WarehouseRow{Row: &v1.WarehouseRow_OrderMovement{OrderMovement: &v1.WarehouseOrderMovement{
		Id: 1, Version: 5, OrderId: 2, Kind: "completed", Currency: "EUR", Amount: "12.50", OccurredAt: timestamppb.New(time.Unix(1_700_000_000, 123_456_789)),
	}}})
	if err != nil || values[5] != "12.50" || values[6] != time.Unix(1_700_000_000, 123_456_000).UTC() {
		t.Errorf("a movement reads %#v, %v", values, err)
	}
}
