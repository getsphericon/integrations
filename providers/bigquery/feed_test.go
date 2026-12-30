package bigquery_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/bigquery"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestHoldsToTheContract(t *testing.T) {
	// One client reaches every dataset, and each check has a stand-in of its own.
	front := &switchboard{}
	integrationstest.WarehouseSuite(t, bigquery.New(front.client()), func(t testing.TB) integrationstest.TestedDatabase {
		db := newDatabase(t)
		front.to(db.google)
		return db
	})
}

var morning = time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)

func tableOf(t testing.TB, name string) *v1.WarehouseTable {
	t.Helper()
	for _, table := range integrations.WarehouseTables() {
		if table.GetName() == name {
			return table
		}
	}
	t.Fatalf("the contract has no table %s", name)
	return nil
}

func listOf[Item any](items []Item) iter.Seq2[Item, error] {
	return func(yield func(Item, error) bool) {
		for _, item := range items {
			if !yield(item, nil) {
				return
			}
		}
	}
}

func (db *database) target(table string) *v1.WarehouseTableTarget {
	db.t.Helper()
	target := db.Connection()
	target.Feed, target.Table = example, tableOf(db.t, table)
	return target
}

func removeRow(id int64) *v1.WarehouseRemoval {
	return &v1.WarehouseRemoval{Removed: &v1.WarehouseRemoval_RowId{RowId: id}}
}

func removeContact(id int64) *v1.WarehouseRemoval {
	return &v1.WarehouseRemoval{Removed: &v1.WarehouseRemoval_ContactId{ContactId: id}}
}

// send sends a load that has to succeed.
func send(t testing.TB, executor integrations.Executor, target *v1.WarehouseTableTarget, removals []*v1.WarehouseRemoval, rows ...*v1.WarehouseRow) {
	t.Helper()
	response, err := executor.LoadWarehouseTable(t.Context(), target, listOf(removals), listOf(rows))
	if err != nil || response.GetIssue() != nil {
		t.Fatalf("a load of %s answers %v, %v", target.GetTable().GetName(), response, err)
	}
}

// beside begins and ends a load anew, and returns the target of its swap.
func (db *database) beside(t testing.TB, executor integrations.Executor, table, name string, rows ...*v1.WarehouseRow) *v1.WarehouseTableTarget {
	t.Helper()
	target := db.target(table)
	target.Reload = &v1.WarehouseReload{Name: name, First: true, Last: true}
	send(t, executor, target, nil, rows...)
	target = db.target(table)
	target.Reload = &v1.WarehouseReload{Name: name}
	return target
}

func swap(t testing.TB, executor integrations.Executor, target *v1.WarehouseTableTarget) {
	t.Helper()
	response, err := executor.SwapWarehouseTable(t.Context(), target)
	if err != nil || response.GetIssue() != nil {
		t.Fatalf("a swap of %s answers %v, %v", target.GetTable().GetName(), response, err)
	}
}

func event(id, version int64, change func(*v1.WarehouseEvent)) *v1.WarehouseRow {
	row := &v1.WarehouseEvent{Id: id, Version: version, Action: "message.clicked", OccurredAt: timestamppb.New(morning), Properties: "{}"}
	if change != nil {
		change(row)
	}
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_Event{Event: row}}
}

func by(contact int64) func(*v1.WarehouseEvent) {
	return func(row *v1.WarehouseEvent) { row.ContactId = proto.Int64(contact) }
}

func at(moment time.Time) func(*v1.WarehouseEvent) {
	return func(row *v1.WarehouseEvent) { row.OccurredAt = timestamppb.New(moment) }
}

func with(properties string) func(*v1.WarehouseEvent) {
	return func(row *v1.WarehouseEvent) { row.Properties = properties }
}

func contact(id int64, change func(*v1.WarehouseContact)) *v1.WarehouseRow {
	row := &v1.WarehouseContact{Id: id, Version: 1, CreatedAt: timestamppb.New(morning), Source: "api", CustomFields: "{}"}
	if change != nil {
		change(row)
	}
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_Contact{Contact: row}}
}

// ids wants a table to hold exactly these rows.
func (db *database) ids(t testing.TB, table string, want ...int64) {
	t.Helper()
	got := []int64{}
	for _, row := range db.query("SELECT id FROM " + db.quoted(table) + " ORDER BY id") {
		got = append(got, row["id"].(int64))
	}
	if !slices.Equal(got, append([]int64{}, want...)) {
		t.Errorf("%s holds %v, want %v", table, got, want)
	}
}

// Of a person who was erased nothing may stay because of a column, a view or a row that the dataset refuses.
func TestRemovesBeforeItChangesAnything(t *testing.T) {
	for name, refused := range map[string]string{
		"a new column":      "ALTER TABLE",
		"a view":            `"view":`,
		"the rows' table":   "events__rows_",
		"the upload":        "uploadType=resumable",
		"the rows' arrival": "INSERT INTO",
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.Executor, db *database) {
				before := db.target("events")
				before.Table = proto.CloneOf(before.Table)
				before.Table.Columns = slices.DeleteFunc(before.Table.GetColumns(), func(column *v1.WarehouseColumn) bool { return column.GetName() == "channel" })
				send(t, executor, before, nil, event(1, 5, by(10)), event(2, 5, by(11)), event(3, 5, nil))
				db.google.with(func() {
					db.google.answer = func(request *http.Request, body []byte) *http.Response {
						if strings.Contains(request.URL.String()+string(body), refused) {
							return refusal(http.StatusBadRequest, "invalidQuery", "refused")
						}
						return nil
					}
				})
				target := db.target("events")
				target.Views = []*v1.WarehouseView{{Name: "message_clicked", Action: "message.clicked", Columns: []string{"id"}}}
				response, err := executor.LoadWarehouseTable(t.Context(), target, listOf([]*v1.WarehouseRemoval{removeContact(10), removeRow(3)}), listOf([]*v1.WarehouseRow{event(4, 5, nil)}))
				if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
					t.Errorf("the load answers %v, %v", response, err)
				}
				db.ids(t, "events", 2)
			})
		})
	}
}

// A table beside the one with a policy has none, and who may read the dataset would see there what the policy hides.
func TestTakesOnlyRemovalsIntoAGuardedTable(t *testing.T) {
	column := func(guard object) func(*database) {
		return func(db *database) {
			db.google.with(func() {
				fields := fieldsOf(db.google.tables["events"])
				fields = slices.Clone(fields)
				for i, field := range fields {
					if field["name"] == "contact_id" {
						fields[i] = without(field)
						for name, value := range guard {
							fields[i][name] = value
						}
					}
				}
				db.google.tables["events"]["schema"] = object{"fields": fields}
			})
		}
	}
	for name, guard := range map[string]func(*database){
		"a row access policy": func(db *database) { db.google.with(func() { db.google.policed["events"] = true }) },
		"a policy tag":        column(object{"policyTags": object{"names": []string{"projects/example/locations/eu/taxonomies/1/policyTags/2"}}}),
		"a data policy":       column(object{"dataPolicies": []object{{"name": "projects/example/locations/eu/dataPolicies/mask"}}}),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.Executor, db *database) {
				takesOnlyRemovals(t, executor, db, guard)
			})
		})
	}
	t.Run("a row access policy that leaves the feed out", func(t *testing.T) {
		db := newDatabase(t)
		executor := registry(t, db.google.client())
		send(t, executor, db.target("events"), nil, event(1, 5, nil))
		db.google.with(func() { db.google.policed["events"] = false })
		response, err := executor.LoadWarehouseTable(t.Context(), db.target("events"), listOf([]*v1.WarehouseRemoval{removeRow(1)}), nil)
		if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
			t.Errorf("a removal answers %v, %v", response, err)
		}
		if got := checkFeed(t, executor, db.credentials).GetIssue(); got.GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
			t.Errorf("the check says %v", got)
		}
	})
}

func takesOnlyRemovals(t *testing.T, executor integrations.Executor, db *database, guard func(*database)) {
	target := db.target("events")
	send(t, executor, target, nil, event(1, 5, by(10)), event(2, 5, nil))
	full := db.beside(t, executor, "events", "reload-1", event(9, 5, nil))
	guard(db)
	// The feed goes on after this answer, and its removals with it. Nothing stays where everybody could read it.
	refused := func(what string, issue *v1.Issue, err error) {
		t.Helper()
		if err != nil || issue.GetKind() != v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED {
			t.Errorf("%s answers %v, %v", what, issue, err)
		}
		if got := db.Tables(); !slices.Equal(got, []string{"events"}) {
			t.Errorf("%s leaves %v", what, got)
		}
	}
	part := db.target("events")
	part.Reload = &v1.WarehouseReload{Name: "reload-1"}
	loaded, err := executor.LoadWarehouseTable(t.Context(), part, nil, listOf([]*v1.WarehouseRow{event(3, 5, nil)}))
	refused("a part of a load anew", loaded.GetIssue(), err)
	swapped, err := executor.SwapWarehouseTable(t.Context(), full)
	refused("a swap", swapped.GetIssue(), err)
	if swapped.GetIncompleteReload() {
		t.Error("a swap asks for a table that is refused again")
	}
	part.Reload = &v1.WarehouseReload{Name: "reload-2", First: true, Last: true}
	loaded, err = executor.LoadWarehouseTable(t.Context(), part, nil, listOf([]*v1.WarehouseRow{event(3, 5, nil)}))
	refused("a load anew", loaded.GetIssue(), err)
	loaded, err = executor.LoadWarehouseTable(t.Context(), target, listOf([]*v1.WarehouseRemoval{removeContact(10)}), listOf([]*v1.WarehouseRow{event(3, 5, nil)}))
	refused("a load", loaded.GetIssue(), err)
	db.ids(t, "events", 2)
	if got := checkFeed(t, executor, db.credentials).GetIssue(); got.GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
		t.Errorf("the check says %v", got)
	}
	// Without rows there is nothing to show.
	send(t, executor, target, []*v1.WarehouseRemoval{removeRow(2)})
	db.ids(t, "events")
}

// Google does what it was asked for, and the answer to one of the requests never comes.
func TestAnyAnswerCanBeLost(t *testing.T) {
	for name, work := range map[string]func(t *testing.T, executor integrations.Executor, db *database) (*v1.Issue, error){
		"a load": func(t *testing.T, executor integrations.Executor, db *database) (*v1.Issue, error) {
			target := db.target("events")
			target.Views = []*v1.WarehouseView{{Name: "message_clicked", Action: "message.clicked", Columns: []string{"id"}}}
			response, err := executor.LoadWarehouseTable(t.Context(), target, listOf([]*v1.WarehouseRemoval{removeContact(10)}), listOf([]*v1.WarehouseRow{event(2, 6, nil), event(3, 5, nil)}))
			return response.GetIssue(), err
		},
		"a swap": func(t *testing.T, executor integrations.Executor, db *database) (*v1.Issue, error) {
			target := db.target("events")
			target.Views = []*v1.WarehouseView{{Name: "message_clicked", Action: "message.clicked", Columns: []string{"id"}}}
			target.Reload = &v1.WarehouseReload{Name: "reload-1"}
			response, err := executor.SwapWarehouseTable(t.Context(), target)
			return response.GetIssue(), err
		},
	} {
		t.Run(name, func(t *testing.T) {
			for lost, more := 1, true; more; lost++ {
				db := newDatabase(t)
				executor := registry(t, db.google.client())
				send(t, executor, db.target("events"), nil, event(1, 5, by(10)), event(2, 5, nil))
				if name == "a swap" {
					db.beside(t, executor, "events", "reload-1", event(2, 6, nil), event(3, 5, nil))
				}
				var mu sync.Mutex
				count := 0
				db.google.with(func() {
					db.google.after = func(request *http.Request, _ []byte) error {
						if request.Method == http.MethodGet || request.URL.String() == tokenAddress {
							return nil
						}
						mu.Lock()
						defer mu.Unlock()
						if count++; count == lost {
							return errors.New("the connection is reset")
						}
						return nil
					}
				})
				issue, err := work(t, executor, db)
				if err != nil || issue != nil && issue.GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
					t.Errorf("with answer %d lost: %v, %v", lost, issue, err)
				}
				mu.Lock()
				more = count >= lost
				mu.Unlock()
				db.google.with(func() { db.google.after = nil })
				if issue == nil {
					db.ids(t, "events", 2, 3)
				}
				if issue, err := work(t, executor, db); err != nil || issue != nil {
					t.Errorf("again after answer %d was lost: %v, %v", lost, issue, err)
				}
				db.ids(t, "events", 2, 3)
				db.ids(t, "message_clicked", 2, 3)
				if got := db.Tables(); !slices.Equal(got, []string{"events", "message_clicked"}) {
					t.Errorf("after answer %d was lost there are %v", lost, got)
				}
			}
		})
	}
}

// A job goes on when its call is over. Whatever it was to do, it does nothing then.
func TestNothingOfALostCallComesLate(t *testing.T) {
	for name, work := range map[string]func(context.Context, integrations.Executor, *database) error{
		"rows": func(ctx context.Context, executor integrations.Executor, db *database) error {
			_, err := executor.LoadWarehouseTable(ctx, db.target("events"), nil, listOf([]*v1.WarehouseRow{event(1, 9, by(10)), event(3, 5, by(10))}))
			return err
		},
		"a removal": func(ctx context.Context, executor integrations.Executor, db *database) error {
			_, err := executor.LoadWarehouseTable(ctx, db.target("events"), listOf([]*v1.WarehouseRemoval{removeRow(2)}), nil)
			return err
		},
		"a swap": func(ctx context.Context, executor integrations.Executor, db *database) error {
			target := db.target("events")
			target.Reload = &v1.WarehouseReload{Name: "reload-1"}
			_, err := executor.SwapWarehouseTable(ctx, target)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			db := newDatabase(t)
			executor := registry(t, db.google.client())
			send(t, executor, db.target("events"), nil, event(1, 5, by(10)), event(2, 5, nil))
			db.beside(t, executor, "events", "reload-1", event(8, 5, by(10)))
			release := db.google.hold("events")
			ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
			defer cancel()
			if err := work(ctx, executor, db); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("the call ends with %v", err)
			}
			// The next call goes ahead of what is left of it.
			db.google.with(func() { delete(db.google.held, "events") })
			send(t, executor, db.target("events"), []*v1.WarehouseRemoval{removeContact(10)}, event(4, 5, nil))
			release()
			db.google.late.Wait()
			db.ids(t, "events", 2, 4)
			if got := db.Tables(); !slices.Equal(got, []string{"events"}) {
				t.Errorf("there are %v", got)
			}
		})
	}
}

// BigQuery refuses a second change of a table at once, and says so by the text alone.
func TestWaitsForAnotherChangeOfTheTable(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		send(t, executor, db.target("events"), nil, event(1, 5, by(10)))
		db.google.with(func() { db.google.busy = 3 })
		send(t, executor, db.target("events"), []*v1.WarehouseRemoval{removeContact(10)}, event(2, 5, nil))
		db.ids(t, "events", 2)
	})
}

func TestTakesNoLostRightForADroppedTable(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		send(t, executor, db.target("events"), nil, event(1, 5, nil))
		for _, right := range []string{"bigquery.tables.get", "bigquery.tables.list"} {
			db.google.with(func() { db.google.lacks = map[string]bool{right: true} })
			target := db.target("events")
			target.Continues = true
			response, err := executor.LoadWarehouseTable(t.Context(), target, nil, listOf([]*v1.WarehouseRow{event(2, 5, nil)}))
			if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED || response.GetMissingTable() {
				t.Errorf("without %s a load answers %v, %v", right, response, err)
			}
			target.Continues, target.Reload = false, &v1.WarehouseReload{Name: "reload-1"}
			swapped, err := executor.SwapWarehouseTable(t.Context(), target)
			if err != nil || swapped.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED || swapped.GetIncompleteReload() {
				t.Errorf("without %s a swap answers %v, %v", right, swapped, err)
			}
		}
	})
}

// Google calls a dataset missing when it is asked for in another location, and a load would be sent again for ever.
func TestNamesAWrongLocation(t *testing.T) {
	db := newDatabase(t)
	executor := registry(t, db.google.client())
	send(t, executor, db.target("events"), nil, event(1, 5, nil))
	for _, table := range []string{"events", "tags"} {
		target := db.target(table)
		target.Credentials["location"] = "us-central1"
		response, err := executor.LoadWarehouseTable(t.Context(), target, listOf([]*v1.WarehouseRemoval{removeRow(1)}), nil)
		if err != nil || response.GetIssue().GetSetting() != "location" {
			t.Errorf("a load of %s answers %v, %v", table, response, err)
		}
	}
}

// What passes by itself must not stop a feed until somebody acts, and what does not must. The reasons are those of
// https://docs.cloud.google.com/bigquery/docs/error-messages. fails is how often the job fails before it would succeed.
func TestTellsWhatPassesFromWhatDoesNot(t *testing.T) {
	const always = 1000
	throttled, later, setup := v1.IssueKind_ISSUE_KIND_THROTTLED, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	for _, c := range []struct {
		reason, message string
		fails           int
		want            v1.IssueKind
	}{
		{"invalidQuery", "Concurrent conflicting update to example:feed.events", 1, 0},
		{"invalidQuery", "Could not serialize access to table example:feed.events due to concurrent update", 1, 0},
		{"invalidQuery", "Transaction is aborted due to concurrent update against table example:feed.events", 1, 0},
		{"abortd", "Operation was aborted", 1, 0},
		{"jobBackendError", "Retrying the job may solve the problem.", 2, 0},
		{"jobInternalError", "", 1, 0},
		{"backendError", "", 1, 0},
		{"internalError", "", 1, 0},
		{"jobRateLimitExceeded", "", 1, 0},
		{"rateLimitExceeded", "Exceeded rate limits: too many table update operations for this table", 2, 0},
		{"backendError", "", always, later},
		{"rateLimitExceeded", "", always, throttled},
		{"quotaExceeded", "", 1, throttled},
		{"resourcesExceeded", "", 1, later},
		{"storageUnusable", "", 1, later},
		{"streamingDataUnavailable", "", 1, later},
		{"tableUnavailable", "", 1, later},
		{"timeout", "", 1, later},
		{"stopped", "Job timed out after 10 seconds", 1, later},
		{"one yet unknown", "", 1, later},
		{"notFound", "", 1, later},
		{"invalid", "Destination deleted/expired during operation: example:feed.events", 1, later},
		{"badRequest", "UPDATE or DELETE statement over table example.feed.events would affect rows in the streaming buffer, which is not supported", 1, later},
		{"billingNotEnabled", "", 1, setup},
		{"policyViolation", "", 1, setup},
		{"termsOfServiceNotAccepted", "", 1, setup},
		{"preconditionFailed", "The dataset requires a CMEK key", 1, setup},
		{"bytesBilledLimitExceeded", "", 1, setup},
		{"invalidQuery", "Unrecognized name: ann@example.com", 1, setup},
		{"accessDenied", "", 1, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
	} {
		t.Run(c.reason+" "+c.want.String(), func(t *testing.T) {
			t.Parallel()
			db := newDatabase(t)
			executor := registry(t, db.google.client())
			send(t, executor, db.target("events"), nil, event(1, 5, nil), event(2, 5, nil))
			failed := map[string]bool{}
			db.google.with(func() {
				db.google.answer = func(request *http.Request, _ []byte) *http.Response {
					job, ok := strings.CutPrefix(request.URL.Path, jobsPath+"/")
					db.google.mu.Lock()
					defer db.google.mu.Unlock()
					if request.Method != http.MethodGet || !ok || !failed[job] && len(failed) == c.fails {
						return nil
					}
					failed[job] = true
					return reply(http.StatusOK, object{"status": object{"state": "DONE", "errorResult": object{"reason": c.reason, "message": c.message}}})
				}
			})
			response, err := executor.LoadWarehouseTable(t.Context(), db.target("events"), listOf([]*v1.WarehouseRemoval{removeRow(1)}), nil)
			if err != nil || response.GetIssue().GetKind() != c.want || strings.Contains(response.String(), "ann") {
				t.Errorf("a load answers %v, %v, want %v", response, err, c.want)
			}
		})
	}
}

// A request that was refused for its rate has done nothing, and is sent again within the call.
func TestWaitsForTheLimitOfARate(t *testing.T) {
	for _, reason := range []string{"rateLimitExceeded", "apiLimitExceeded"} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			db := newDatabase(t)
			executor := registry(t, db.google.client())
			send(t, executor, db.target("events"), nil, event(1, 5, nil))
			full := db.beside(t, executor, "events", "reload-1", event(2, 5, nil))
			refused := map[string]int{}
			db.google.with(func() {
				db.google.answer = func(request *http.Request, _ []byte) *http.Response {
					db.google.mu.Lock()
					defer db.google.mu.Unlock()
					if call := request.Method + " " + request.URL.Path; request.URL.String() != tokenAddress && refused[call] < 1 && !strings.Contains(call, "/jobs/") {
						refused[call]++
						return refusal(http.StatusForbidden, reason, "limit")
					}
					return nil
				}
			})
			swap(t, executor, full)
			db.ids(t, "events", 2)
			if refused[http.MethodPatch+" "+datasetsPath+db.name+"/tables/events"] == 0 {
				t.Errorf("no change of the table was refused: %v", refused)
			}
		})
	}
}

// An issue says how a call ended. While its job may still change the table there is none to give.
func TestGivesNoAnswerWhileItsJobRuns(t *testing.T) {
	for reason, status := range map[string]int{"rateLimitExceeded": http.StatusForbidden, "backendError": http.StatusServiceUnavailable, "accessDenied": http.StatusForbidden} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			db := newDatabase(t)
			executor := registry(t, db.google.client())
			send(t, executor, db.target("events"), nil, event(1, 5, nil), event(2, 5, nil))
			release := db.google.hold("events")
			polls, cancelled := 0, false
			db.google.with(func() {
				db.google.answer = func(request *http.Request, _ []byte) *http.Response {
					db.google.mu.Lock()
					defer db.google.mu.Unlock()
					cancelled = cancelled || strings.HasSuffix(request.URL.Path, "/cancel")
					if request.Method != http.MethodGet || !strings.HasPrefix(request.URL.Path, jobsPath) {
						return nil
					}
					if polls++; reason == "rateLimitExceeded" && polls == 12 {
						go release()
					}
					if reason == "rateLimitExceeded" && polls > 12 {
						return nil
					}
					refused := refusal(status, reason, "")
					if reason == "rateLimitExceeded" {
						refused.Header.Set("Retry-After", "1")
					}
					return refused
				}
			})
			response, err := executor.LoadWarehouseTable(t.Context(), db.target("events"), listOf([]*v1.WarehouseRemoval{removeRow(1)}), nil)
			if reason == "rateLimitExceeded" {
				if err != nil || response.GetIssue() != nil || cancelled {
					t.Errorf("the load answers %v, %v, cancelled %t", response, err, cancelled)
				}
				db.ids(t, "events", 2)
				return
			}
			if err == nil || !cancelled {
				t.Errorf("the load answers %v, cancelled %t", response, cancelled)
			}
			release()
		})
	}
}

// Google charges a DELETE for the whole of a table without partitions, also one that finds nothing:
// https://docs.cloud.google.com/bigquery/docs/reference/standard-sql/dml-syntax#on-demand-query-size-calculation
func TestDeletesOnceForEachThingItDoes(t *testing.T) {
	db := newDatabase(t)
	executor := registry(t, db.google.client())
	send(t, executor, db.target("contacts"), nil, contact(1, nil), contact(9, nil))
	for want, removals := range [][]*v1.WarehouseRemoval{1: nil, 2: {removeContact(9)}} {
		if want == 0 {
			continue
		}
		db.google.with(func() { db.google.queries = nil })
		send(t, executor, db.target("contacts"), removals, contact(2, nil))
		if got := strings.Count(strings.Join(db.google.asked(), "\n"), "DELETE FROM "); got != want {
			t.Errorf("a load with %d removals deletes %d times, want %d: %q", len(removals), got, want, db.google.asked())
		}
	}
	db.ids(t, "contacts", 1, 2)
}

// Google's guide shows an upload at the one address, and its reference at the other.
func TestSendsAnUploadToGoogleAlone(t *testing.T) {
	for host, taken := range map[string]bool{"bigquery.googleapis.com": true, "www.googleapis.com": true, "storage.googleapis.com": false, "www.googleapis.com.example.com": false, "www.googleapis.com@example.com": false} {
		db := newDatabase(t)
		executor := registry(t, db.google.client())
		db.google.uploadHost = host
		response, err := executor.LoadWarehouseTable(t.Context(), db.target("events"), nil, listOf([]*v1.WarehouseRow{event(1, 5, nil)}))
		if err != nil || (response.GetIssue() == nil) != taken {
			t.Errorf("an upload to %s answers %v, %v", host, response, err)
		}
	}
}

// A table that nobody has yet has nothing of the customer's on it, and is copied for nothing.
func TestCopiesATableThatIsNotThere(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		db.google.expires = true
		full := db.beside(t, executor, "events", "reload-1", event(1, 5, nil), event(2, 5, nil))
		db.google.with(func() { db.google.queries = nil })
		swap(t, executor, full)
		swap(t, executor, full)
		db.ids(t, "events", 1, 2)
		if asked := strings.Join(db.google.asked(), "\n"); strings.Contains(asked, "INSERT") || !strings.Contains(asked, " COPY ") {
			t.Errorf("the swap asked %s", asked)
		}
		staysForCenturies(t, db.table("events"))
		send(t, executor, db.target("events"), []*v1.WarehouseRemoval{removeRow(1)}, event(3, 5, nil))
		db.ids(t, "events", 2, 3)
	})
}

func TestTakesEveryValue(t *testing.T) {
	each(t, takesEveryValue)
}

func takesEveryValue(t *testing.T, executor integrations.Executor, db *database) {
	deep := strings.Repeat(`{"a":`, 600) + "1" + strings.Repeat("}", 600)
	year := func(year int) time.Time { return time.Date(year, time.June, 1, 0, 0, 0, 0, time.UTC) }
	first, last := time.Date(1970, time.January, 1, 0, 0, 0, 0, time.UTC), time.Date(2159, time.December, 31, 23, 59, 59, 999999000, time.UTC)
	rows := []*v1.WarehouseRow{
		event(1, 1, at(year(1))), event(2, 1, at(year(1969))), event(3, 1, at(year(9999))), event(4, 1, at(last)),
		event(5, 1, func(row *v1.WarehouseEvent) { row.Action = "zero \x00 byte" }),
		event(6, 1, with(`{"a":1e400,"b":123456789012345678901234567890,"c":0.12345678901234567890123,"d":1e5,"e":-1e-400}`)),
		event(7, 1, with(`{"a":"\u0000","b":"\ud800","\u0000":1}`)),
		event(8, 1, with(deep)),
		event(9, 1, with(`{"a":18446744073709551615,"b":-9223372036854775808,"c":9007199254740993}`)),
		event(10, 1, func(row *v1.WarehouseEvent) { row.Action = strings.Repeat("冬", 5000) }),
		event(11, 1, with(`{"":"","a.b":{"$":"<&>"},"c":"NaN"}`)),
	}
	// More months than one condition lists.
	for i := range 130 {
		rows = append(rows, event(int64(100+i), 1, at(year(2000).AddDate(0, i, 0))))
	}
	for range 2 {
		send(t, executor, db.target("events"), nil, rows...)
	}
	got := db.Rows("events")
	if len(got) != len(rows) {
		t.Fatalf("there are %d rows, want %d", len(got), len(rows))
	}
	for i, want := range []time.Time{first, first, last, last} {
		if !got[i]["occurred_at"].(time.Time).Equal(want) {
			t.Errorf("the time of row %d is %v, want %v", i+1, got[i]["occurred_at"], want)
		}
	}
	if got[4]["action"] != "zero \uFFFD byte" || got[9]["action"] != strings.Repeat("冬", 5000) {
		t.Errorf("the actions are %q and one of %d bytes", got[4]["action"], len(got[9]["action"].(string)))
	}
	for i, want := range map[int]string{
		5:  `{"a":"1e400","b":1.2345678901234568e29,"c":0.12345678901234568,"d":100000,"e":0}`,
		6:  `{"a":"�","b":"�","�":1}`,
		8:  `{"a":18446744073709551615,"b":-9223372036854775808,"c":9007199254740993}`,
		10: `{"":"","a.b":{"$":"<&>"},"c":"NaN"}`,
	} {
		if !equalJSON(t, got[i]["properties"].(json.RawMessage), want) {
			t.Errorf("the properties of row %d are %s, want %s", i+1, got[i]["properties"], want)
		}
	}
	if held := string(got[7]["properties"].(json.RawMessage)); !strings.HasPrefix(held, `{"a":{"a":`) || strings.Count(held, "{") > 700 {
		t.Errorf("the deep object is %.100s", held)
	}
	send(t, executor, db.target("contacts"), nil, contact(1, func(row *v1.WarehouseContact) { row.Birthday = proto.String("0000-01-01") }),
		contact(2, func(row *v1.WarehouseContact) { row.Birthday = proto.String("0001-01-01") }))
	people := db.Rows("contacts")
	if people[0]["birthday"] != nil || !people[1]["birthday"].(time.Time).Equal(time.Date(1, time.January, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("the birthdays are %v and %v", people[0]["birthday"], people[1]["birthday"])
	}
}

// equalJSON compares numbers by their digits.
func equalJSON(t testing.TB, got json.RawMessage, want string) bool {
	t.Helper()
	read := func(text string) map[string]any {
		var fields map[string]any
		decoder := json.NewDecoder(strings.NewReader(text))
		decoder.UseNumber()
		if err := decoder.Decode(&fields); err != nil {
			t.Fatal(err)
		}
		for name, item := range fields {
			if number, ok := item.(json.Number); ok && strings.ContainsAny(number.String(), ".eE") {
				fields[name], _ = number.Float64()
			}
		}
		return fields
	}
	return reflect.DeepEqual(read(string(got)), read(want))
}

func TestReadsAPropertyOfAnyValue(t *testing.T) { each(t, readsAPropertyOfAnyValue) }

func readsAPropertyOfAnyValue(t *testing.T, executor integrations.Executor, db *database) {
	kinds := map[string]v1.WarehouseType{
		"integer": v1.WarehouseType_WAREHOUSE_TYPE_INTEGER, "number": v1.WarehouseType_WAREHOUSE_TYPE_NUMBER, "time": v1.WarehouseType_WAREHOUSE_TYPE_TIME,
		"date": v1.WarehouseType_WAREHOUSE_TYPE_DATE, "decimal": v1.WarehouseType_WAREHOUSE_TYPE_DECIMAL, "integers": v1.WarehouseType_WAREHOUSE_TYPE_INTEGER_LIST,
	}
	view := &v1.WarehouseView{Name: "message_clicked", Action: "message.clicked", Columns: []string{"id"}}
	for name, kind := range kinds {
		view.Properties = append(view.Properties, &v1.WarehouseViewProperty{Name: name, Type: kind, Path: []string{"p"}})
	}
	at := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)
	cases := []struct {
		value, column string
		want          any
	}{
		{`3.0`, "integer", int64(3)}, {`1e5`, "integer", int64(100000)}, {`9223372036854775808`, "integer", nil}, {`2.5`, "integer", nil}, {`"3"`, "integer", nil},
		{`9223372036854775807`, "integer", int64(9223372036854775807)}, {`1e300`, "number", 1e300}, {`"NaN"`, "number", nil}, {`1e999`, "number", nil},
		{`"2026-03-04T05:06:07.1234567890Z"`, "time", at.Add(123456 * time.Microsecond)}, {`"2026-03-04 05:06:07"`, "time", nil}, {`"2026-02-30T05:06:07Z"`, "time", nil},
		{`"2026-03-04T05:06:07Z"`, "time", at}, {`"2026-03-04T07:06:07.5+02:00"`, "time", at.Add(500 * time.Millisecond)}, {`"2026-02-30"`, "date", nil}, {`"2026-3-4"`, "date", nil},
		{`"1e5"`, "decimal", nil}, {`"0.1234567891"`, "decimal", nil}, {`" 1"`, "decimal", nil}, {`"-0.5"`, "decimal", "-0.5"},
		{`[1,2.5]`, "integers", []int64{}}, {`[3.0,null]`, "integers", []int64{}}, {`[2,1]`, "integers", []int64{2, 1}},
	}
	if db.google == nil {
		// The emulator reads neither as BigQuery does.
		cases = append(cases, cases[0], cases[0])
		cases[len(cases)-2].value, cases[len(cases)-2].column, cases[len(cases)-2].want = `"2026-03-04t05:06:07z"`, "time", at
		cases[len(cases)-1].value, cases[len(cases)-1].column, cases[len(cases)-1].want = `"0000-01-01"`, "date", nil
	}
	var rows []*v1.WarehouseRow
	for i, c := range cases {
		rows = append(rows, event(int64(i+1), 1, with(`{"p":`+c.value+`}`)))
	}
	target := db.target("events")
	target.Views = []*v1.WarehouseView{view}
	send(t, executor, target, nil, rows...)
	for i, row := range db.Rows("message_clicked") {
		if got := row[cases[i].column]; !reflect.DeepEqual(got, cases[i].want) {
			t.Errorf("%s as %s is %#v, want %#v", cases[i].value, cases[i].column, got, cases[i].want)
		}
	}
}

func TestKeepsTheLaterOfTwoRowsWithOneVersion(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		send(t, executor, db.target("events"), nil, event(1, 5, with(`{"n":1}`)), event(1, 5, with(`{"n":2}`)))
		// A feed that was turned on again sends rows with the version they have.
		send(t, executor, db.target("events"), nil, event(1, 5, with(`{"n":3}`)))
		if got := string(db.Rows("events")[0]["properties"].(json.RawMessage)); got != `{"n":3}` {
			t.Errorf("the row has %s", got)
		}
	})
}

// A dataset can have a default expiry, which would delete the feed's rows after some days.
func TestMakesTablesThatStay(t *testing.T) { each(t, makesTablesThatStay) }

func makesTablesThatStay(t *testing.T, executor integrations.Executor, db *database) {
	if db.google != nil {
		db.google.expires = true
	}
	target := db.target("events")
	target.Views = []*v1.WarehouseView{{Name: "message_clicked", Action: "message.clicked", Columns: []string{"id"}}}
	send(t, executor, target, nil, event(1, 5, nil))
	send(t, executor, db.target("tags"), nil)
	reload := db.target("orders")
	reload.Reload = &v1.WarehouseReload{Name: "reload-1", First: true}
	send(t, executor, reload, nil)
	tables := db.Tables()
	if len(tables) != 4 {
		t.Errorf("there are %v", tables)
	}
	for _, name := range tables {
		staysForCenturies(t, db.table(name))
	}
}

func staysForCenturies(t *testing.T, table object) {
	t.Helper()
	const century = 100 * 365 * 24 * time.Hour
	parts, _ := table["timePartitioning"].(object)
	for name, least := range map[string]int64{fmt.Sprint(table["expirationTime"]): time.Now().Add(2 * century).UnixMilli(), fmt.Sprint(parts["expirationMs"]): 5 * century.Milliseconds()} {
		if at, err := strconv.ParseInt(name, 10, 64); name != "<nil>" && (err != nil || at < least) {
			t.Errorf("%v expires: %v, %v", table["tableReference"], table["expirationTime"], parts)
		}
	}
}

// Whatever fails after a table was made, it does not keep the default expiry of its dataset.
func TestMakesATableThatStaysAtOnce(t *testing.T) {
	db := newDatabase(t)
	db.google.expires = true
	db.google.answer = func(request *http.Request, _ []byte) *http.Response {
		if request.Method == http.MethodPost && !strings.HasSuffix(request.URL.Path, "/tables") && request.URL.String() != tokenAddress {
			return refusal(http.StatusBadRequest, "invalidQuery", "")
		}
		return nil
	}
	executor := registry(t, db.google.client())
	response, err := executor.LoadWarehouseTable(t.Context(), db.target("events"), nil, listOf([]*v1.WarehouseRow{event(1, 5, nil)}))
	if err != nil || response.GetIssue() == nil {
		t.Errorf("the load answers %v, %v", response, err)
	}
	staysForCenturies(t, db.table("events"))
}

func TestKeepsWhatACustomerPutOnATable(t *testing.T) { each(t, keepsWhatACustomerPutOnATable) }

func keepsWhatACustomerPutOnATable(t *testing.T, executor integrations.Executor, db *database) {
	target := db.target("events")
	view := &v1.WarehouseView{Name: "message_clicked", Action: "message.clicked", Columns: []string{"id"}}
	target.Views = []*v1.WarehouseView{view}
	send(t, executor, target, nil, event(1, 5, nil))
	put := map[string]object{
		"events": {
			"labels": object{"team": "growth"}, "friendlyName": "Events", "expirationTime": "4102444800000", "requirePartitionFilter": true,
		},
		"message_clicked": {"labels": object{"team": "growth"}, "friendlyName": "Clicks"},
	}
	for name, properties := range put {
		db.change(name, properties)
	}
	full := db.beside(t, executor, "events", "reload-1", event(2, 5, nil))
	view.Columns = append(view.Columns, "contact_id")
	full.Views = []*v1.WarehouseView{view}
	swap(t, executor, full)
	send(t, executor, db.target("events"), []*v1.WarehouseRemoval{removeContact(10)}, event(3, 5, nil))
	for name, properties := range put {
		stands := db.table(name)
		for property, want := range properties {
			if got := stands[property]; !reflect.DeepEqual(got, want) {
				t.Errorf("%s has the %s %v, want %v", name, property, got, want)
			}
		}
	}
	db.change("events", object{"requirePartitionFilter": false})
	db.ids(t, "message_clicked", 2, 3)
}

// The customer pays for what a query reads, and can ask for a condition on the partitions in every one.
func TestReadsOnlyTheMonthsOfItsRows(t *testing.T) {
	db := newDatabase(t)
	executor := registry(t, db.google.client())
	send(t, executor, db.target("events"), nil, event(1, 5, nil))
	db.google.with(func() { db.google.queries = nil })
	send(t, executor, db.target("events"), []*v1.WarehouseRemoval{removeContact(10)}, event(2, 5, nil), event(3, 5, at(morning.AddDate(0, 0, 3))), event(4, 5, at(morning.AddDate(0, -2, 0))))
	months := "`occurred_at` BETWEEN TIMESTAMP '2026-01-04 05:06:07.000000+00' AND TIMESTAMP '2026-01-04 05:06:07.000000+00' OR " +
		"held.`occurred_at` BETWEEN TIMESTAMP '2026-03-04 05:06:07.000000+00' AND TIMESTAMP '2026-03-07 05:06:07.000000+00'"
	table := db.quoted("events")
	narrow := 0
	for _, query := range db.google.asked() {
		for statement := range strings.SplitSeq(query, ";\n") {
			if strings.Contains(statement, "FROM "+table) && !strings.Contains(statement, "`occurred_at` ") {
				t.Errorf("a query without a condition: %s", statement)
			}
			narrow += strings.Count(statement, months)
		}
	}
	if narrow != 2 {
		t.Errorf("%d queries read the months of the rows alone, want 2: %v", narrow, db.google.asked())
	}
}

// The history of a project's jobs keeps the text of each query for months.
func TestWritesNoValueIntoAQuery(t *testing.T) {
	db := newDatabase(t)
	executor := registry(t, db.google.client())
	for range 2 {
		send(t, executor, db.target("contacts"), nil, contact(1, func(row *v1.WarehouseContact) {
			row.Email, row.CustomFields = proto.String("ann@example.com"), `{"city":"Athens"}`
		}))
	}
	for _, query := range db.google.asked() {
		if strings.Contains(query, "ann@") || strings.Contains(query, "Athens") {
			t.Errorf("a query with a value: %s", query)
		}
	}
	if len(db.google.asked()) == 0 {
		t.Error("no query was seen")
	}
}

// A pass with nothing to do costs nothing.
func TestAsksForNothingWithoutRows(t *testing.T) {
	db := newDatabase(t)
	executor := registry(t, db.google.client())
	send(t, executor, db.target("events"), nil, event(1, 5, nil))
	db.google.with(func() { db.google.queries = nil })
	send(t, executor, db.target("events"), nil)
	send(t, executor, db.target("tags"), []*v1.WarehouseRemoval{removeContact(10)})
	if got := db.google.asked(); len(got) != 0 {
		t.Errorf("a load of nothing asked %v", got)
	}
}

// JSON readers keep 53 bits of a number: https://docs.cloud.google.com/bigquery/docs/loading-data-cloud-storage-json
func TestKeepsEveryDigitOfAWholeNumber(t *testing.T) {
	db := newDatabase(t)
	const large = 9007199254740993
	send(t, registry(t, db.google.client()), db.target("contacts"), nil, contact(large, func(row *v1.WarehouseContact) { row.TagIds = []int64{1, large + 2} }))
	if got := db.Rows("contacts")[0]; got["id"] != int64(large) || !slices.Equal(got["tag_ids"].([]int64), []int64{1, large + 2}) {
		t.Errorf("the row is %v", got)
	}
}

func TestTakesALargeLoad(t *testing.T) { each(t, takesALargeLoad) }

func takesALargeLoad(t *testing.T, executor integrations.Executor, db *database) {
	var rows []*v1.WarehouseRow
	for id := range int64(6) {
		rows = append(rows, event(id+1, 1, with(fmt.Sprintf(`{"text":%q}`, strings.Repeat("a <text> ", 300_000)))))
	}
	send(t, executor, db.target("events"), nil, rows...)
	db.ids(t, "events", 1, 2, 3, 4, 5, 6)
	// The answer to a query has 10 MB at most.
	if got := db.query("SELECT LENGTH(TO_JSON_STRING(properties)) AS size FROM " + db.quoted("events") + " WHERE id = 6")[0]["size"].(int64); got < 2_700_000 {
		t.Errorf("the last row has %d bytes", got)
	}
}

func TestSendsManyRemovalsInParts(t *testing.T) {
	db := newDatabase(t)
	executor := registry(t, db.google.client())
	send(t, executor, db.target("events"), nil, event(1, 5, by(1)), event(12_000, 5, nil), event(20_000, 5, nil))
	var removals []*v1.WarehouseRemoval
	for id := range int64(12_000) {
		removals = append(removals, removeRow(id+1))
	}
	send(t, executor, db.target("events"), removals)
	db.ids(t, "events", 20_000)
}
