package integrationstest

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

func TestTheWarehouseKeepsThePromisesOfAFeed(t *testing.T) {
	warehouse := &Warehouse{}
	WarehouseSuite(t, warehouse.Provider(), func(t testing.TB) TestedDatabase { return warehouse.Database(t.Name()) })
}

// warehouseFeeds are a feed of an empty database, embedded and remote.
func warehouseFeeds(t *testing.T, warehouse *Warehouse) map[string]feedOf {
	t.Helper()
	registry := executor.NewRegistry()
	if err := registry.Register(warehouse.Provider()); err != nil {
		t.Fatal(err)
	}
	return map[string]feedOf{
		"embedded": {executor: registry, database: warehouse.Database("embedded"), name: "example-feed"},
		"remote":   {executor: Remote(t, registry), database: warehouse.Database("remote"), name: "example-feed"},
	}
}

func TestALostAnswerLeavesTheRowsInTheWarehouse(t *testing.T) {
	warehouse := &Warehouse{}
	for mode, feed := range warehouseFeeds(t, warehouse) {
		tags := warehouseTableNamed(t, "tags")
		warehouse.Database(mode).LoseAnswer("tags")
		rows := []*v1.WarehouseRow{tagRow(1, 5, "vip")}
		if response, err := feed.executor.LoadWarehouseTable(t.Context(), feed.target(tags), nil, each(rows)); err == nil {
			t.Errorf("%s: a lost answer reads %v", mode, response)
		}
		feed.holds(t, tags, map[string]any{"id": int64(1), "name": "vip"})
		// Only the next answer was lost.
		feed.load(t, tags, nil, rows...)
	}
}

func TestASwapWhoseAnswerWasLostIsAskedForAgain(t *testing.T) {
	warehouse := &Warehouse{}
	for mode, feed := range warehouseFeeds(t, warehouse) {
		tags := warehouseTableNamed(t, "tags")
		feed.load(t, tags, nil, tagRow(1, 5, "old"))
		feed.part(t, tags, &v1.WarehouseReload{Name: "reload-1", First: true, Last: true}, nil, tagRow(2, 5, "new"))
		warehouse.Database(mode).LoseAnswer("tags")
		if response, err := feed.swap(t, tags, "reload-1"); err == nil {
			t.Errorf("%s: a lost answer reads %v", mode, response)
		}
		feed.holds(t, tags, map[string]any{"id": int64(2), "name": "new"})
		feed.swapped(t, tags, "reload-1")
		feed.holds(t, tags, map[string]any{"id": int64(2), "name": "new"})
	}
}

func TestATableThatWasDroppedDuringItsLoadIsNotSwapped(t *testing.T) {
	warehouse := &Warehouse{}
	for mode, feed := range warehouseFeeds(t, warehouse) {
		tags := warehouseTableNamed(t, "tags")
		feed.load(t, tags, nil, tagRow(1, 5, "present"))
		feed.part(t, tags, &v1.WarehouseReload{Name: "reload-1", First: true}, nil, tagRow(2, 5, "new"))
		for _, name := range warehouse.Database(mode).Tables() {
			if name != "tags" {
				warehouse.Database(mode).Drop(name)
			}
		}
		feed.refusesPart(t, tags, "reload-1", tagRow(3, 5, "new"))
		feed.refusesIncomplete(t, tags, "reload-1")
		feed.holds(t, tags, map[string]any{"id": int64(1), "name": "present"})
	}
}

func TestATableThatFailsLeavesTheOthersLoading(t *testing.T) {
	warehouse := &Warehouse{}
	for mode, feed := range warehouseFeeds(t, warehouse) {
		tags, broadcasts := warehouseTableNamed(t, "tags"), warehouseTableNamed(t, "broadcasts")
		warehouse.Database(mode).Fail("tags", &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED})
		response, err := feed.executor.LoadWarehouseTable(t.Context(), feed.target(tags), nil, each([]*v1.WarehouseRow{tagRow(1, 5, "vip")}))
		if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED {
			t.Errorf("%s: a failing table answers %v, %v", mode, response, err)
		}
		feed.load(t, broadcasts, nil, broadcastRow(1, "News"))
		warehouse.Database(mode).Fail("tags", nil)
		feed.load(t, tags, nil, tagRow(1, 5, "vip"))
		if got := warehouse.Database(mode).Tables(); !slices.Equal(got, []string{"broadcasts", "tags"}) {
			t.Errorf("%s: the tables are %v", mode, got)
		}
	}
}

func TestAWarehouseThatRefusesAnswersWithItsIssue(t *testing.T) {
	warehouse := &Warehouse{}
	for mode, feed := range warehouseFeeds(t, warehouse) {
		for name, tc := range map[string]struct {
			refuse   *v1.Issue
			password string
			want     v1.IssueKind
			access   v1.CheckState
		}{
			"a server that is away": {
				&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, warehousePassword,
				v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN,
			},
			"another password": {nil, "changed", v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.CheckState_CHECK_STATE_UNAVAILABLE},
		} {
			warehouse.Refuse(tc.refuse)
			target := feed.target(warehouseTableNamed(t, "tags"))
			target.Credentials["password"] = tc.password
			response, err := feed.executor.LoadWarehouseTable(t.Context(), target, nil, nil)
			if err != nil || response.GetIssue().GetKind() != tc.want {
				t.Errorf("%s, %s: a load answers %v, %v", mode, name, response, err)
			}
			check, err := feed.executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				ProviderId: WarehouseID, SettingsVersion: 1, Credentials: target.GetCredentials(), WarehouseFeed: "example-feed",
			})
			if err != nil || check.GetIssue().GetKind() != tc.want || check.GetAccess() != tc.access {
				t.Errorf("%s, %s: the check answers %v, %v", mode, name, check, err)
			}
			warehouse.Refuse(nil)
		}
	}
}

// This is why a caller that got no answer waits for the deadline: what it gave up may still be carried out
// before that, and never after.
func TestAnAbandonedLoadCanBeCarriedOutUntilItsDeadline(t *testing.T) {
	for name, tc := range map[string]struct {
		released time.Duration
		want     int
	}{
		"before the deadline": {30 * time.Second, 1},
		"after the deadline":  {2 * time.Minute, 0},
	} {
		// Embedded only: synctest's clock does not run while a gRPC connection waits.
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				warehouse := &Warehouse{}
				registry := executor.NewRegistry()
				if err := registry.Register(warehouse.Provider()); err != nil {
					t.Fatal(err)
				}
				database := warehouse.Database("example")
				feed := feedOf{executor: registry, database: database, name: "example-feed"}
				release := database.Hold("tags")
				start := time.Now()
				limited, cancelLimit := context.WithTimeout(t.Context(), time.Minute)
				defer cancelLimit()
				ctx, giveUp := context.WithCancel(limited)
				time.AfterFunc(time.Second, giveUp)
				target := feed.target(warehouseTableNamed(t, "tags"))
				_, err := registry.LoadWarehouseTable(ctx, target, nil, each([]*v1.WarehouseRow{tagRow(1, 5, "vip")}))
				if !errors.Is(err, context.Canceled) || time.Since(start) != time.Second {
					t.Errorf("the load ended with %v after %v", err, time.Since(start))
				}
				time.Sleep(tc.released - time.Since(start))
				release()
				synctest.Wait()
				if got := len(database.Rows("tags")); got != tc.want {
					t.Errorf("the table holds %d rows, want %d", got, tc.want)
				}
			})
		})
	}
}

// failures stands in for the test of a check that has to fail.
type failures struct {
	testing.TB
	failed bool
}

func (f *failures) Errorf(string, ...any) { f.failed = true }

func (f *failures) Fatalf(string, ...any) {
	f.failed = true
	runtime.Goexit()
}

// dateless is a warehouse whose adapter has no type for a date.
type dateless struct{ *Warehouse }

func (d dateless) provider() integrations.Provider {
	provider := d.Provider()
	provider.WarehouseFeed = d
	return provider
}

func (d dateless) LoadWarehouseTable(
	ctx context.Context, target *v1.WarehouseTableTarget, removals integrations.WarehouseRemovalList, rows integrations.WarehouseRowList,
) (*v1.LoadWarehouseTableResponse, error) {
	for _, column := range target.GetTable().GetColumns() {
		if column.GetType() == v1.WarehouseType_WAREHOUSE_TYPE_DATE {
			return &v1.LoadWarehouseTableResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
		}
	}
	return d.Warehouse.LoadWarehouseTable(ctx, target, removals, rows)
}

func TestTheSuiteFailsAnAdapterThatLacksAType(t *testing.T) {
	warehouse := dateless{&Warehouse{}}
	registry := executor.NewRegistry()
	if err := registry.Register(warehouse.provider()); err != nil {
		t.Fatal(err)
	}
	outcome := &failures{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		checkEveryColumn(outcome, feedOf{executor: registry, database: warehouse.Database("example"), name: "example-feed"})
	}()
	<-done
	if !outcome.failed {
		t.Error("an adapter without a type for dates passes")
	}
}
