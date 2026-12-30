package clickhouse

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

type version struct{ year, month uint64 }

func (v version) String() string { return fmt.Sprintf("%d.%d", v.year, v.month) }

// oldestServer is the oldest that ClickHouse supports, and its client is tested against:
// https://github.com/ClickHouse/ClickHouse/blob/master/SECURITY.md
var oldestServer = version{26, 3}

// rightsNeeded are asked of the server by their names before anything is made, so that a user who may not drop
// a table leaves none behind.
func rightsNeeded() []string {
	return []string{
		"SELECT", "INSERT", "ALTER ADD COLUMN", "ALTER MODIFY COMMENT", "ALTER DELETE",
		"CREATE TABLE", "CREATE VIEW", "DROP TABLE", "DROP VIEW",
	}
}

// rightToUpdate is what an older server asks for a lightweight delete beside ALTER DELETE, and a newer one does
// not. Only a delete tells which one this is.
const rightToUpdate = "ALTER UPDATE"

const (
	checkPrefix = "warehouse_check__"
	checkMark   = "Made by the check of a connection, which drops it. [warehouse-feed check]"
	// The time kept back to drop the table of a check that ran out of time.
	cleanupTime = time.Second
)

// CheckConnection signs in and looks at the server. For a feed it also does everything the feed does, on a
// table of its own.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	unavailable := func(issue *v1.Issue) (*v1.CheckConnectionResponse, error) {
		return &v1.CheckConnectionResponse{Access: stateOf(issue), Issue: issue}, nil
	}
	to, wrong := accountOf(req.GetCredentials())
	if wrong != "" {
		return unavailable(wrongSetting(wrong))
	}
	db, err := a.open(to)
	if err != nil {
		return unavailable(issueOf(err))
	}
	defer db.close()
	var server version
	var engine string
	err = db.read(ctx, `SELECT toUInt64(splitByChar('.', version())[1]), toUInt64(splitByChar('.', version())[2]),
		(SELECT any(engine) FROM system.databases WHERE name = currentDatabase())`, func(row driver.Rows) error {
		return row.Scan(&server.year, &server.month, &engine)
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return unavailable(issueOf(err))
	}
	if server.year < oldestServer.year || server.year == oldestServer.year && server.month < oldestServer.month {
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED})
	}
	response := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: to.id()}
	if req.GetWarehouseFeed() == "" {
		return response, nil
	}
	feature := &v1.FeatureCheck{Capability: v1.Capability_CAPABILITY_WAREHOUSE_FEED, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
	response.Features = []*v1.FeatureCheck{feature}
	// Two tables can change places in one step only there:
	// https://clickhouse.com/docs/reference/statements/exchange
	if engine != "Atomic" && engine != "Shared" {
		feature.Issue = wrongSetting(databaseSetting)
	} else if err := db.checkFeed(ctx, req.GetWarehouseFeed(), feature); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		feature.Issue = issueOf(err)
	}
	if feature.GetIssue() != nil {
		feature.Availability = stateOf(feature.GetIssue())
	}
	return response, nil
}

func stateOf(issue *v1.Issue) v1.CheckState {
	switch issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_THROTTLED:
		return v1.CheckState_CHECK_STATE_UNKNOWN
	default:
		return v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
}

// checkFeed writes what stands in the way into feature.
func (s *session) checkFeed(ctx context.Context, feed string, feature *v1.FeatureCheck) error {
	tables := integrations.WarehouseTables()
	var names []string
	for _, table := range tables {
		names = append(names, placeOf(table.GetName()).names()...)
	}
	stands, err := s.look(ctx, names)
	if err != nil {
		return err
	}
	for _, table := range tables {
		if foreign(placeOf(table.GetName()), stands, feed) {
			feature.ForeignTables = append(feature.ForeignTables, table.GetName())
		}
	}
	if len(feature.GetForeignTables()) != 0 {
		feature.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
		return nil
	}
	missing, err := s.missingRights(ctx)
	if err == nil && len(missing) == 0 {
		missing, err = s.rehearse(ctx)
	}
	if len(missing) != 0 {
		feature.MissingRights, feature.Issue = missing, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, ErrorCode: accessDenied}
		return nil
	}
	return err
}

func (s *session) missingRights(ctx context.Context) ([]string, error) {
	granted := func(rights ...string) (bool, error) {
		var yes uint8
		err := s.read(ctx, "CHECK GRANT "+strings.Join(rights, ", ")+" ON *", func(row driver.Rows) error { return row.Scan(&yes) })
		return yes == 1, err
	}
	if all, err := granted(rightsNeeded()...); all || err != nil {
		return nil, err
	}
	var missing []string
	for _, right := range rightsNeeded() {
		if has, err := granted(right); err != nil {
			return nil, err
		} else if !has {
			missing = append(missing, right)
		}
	}
	return missing, nil
}

// rehearse does what a feed does, with a table and a view that it drops again whatever happens.
func (s *session) rehearse(ctx context.Context) (missing []string, err error) {
	table := checkPrefix + strings.ToLower(rand.Text())
	view := table + "_view"
	if err := s.sweep(ctx); err != nil {
		return nil, err
	}
	defer func() {
		// The time of the check itself may be over.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*cleanupTime)
		defer cancel()
		for _, name := range []string{view, table} {
			if left := s.drop(ctx, name); err == nil && len(missing) == 0 {
				missing, err = missingOf(left, "DROP TABLE")
			}
		}
	}()
	deadline, _ := ctx.Deadline()
	ctx, cancel := context.WithDeadline(ctx, deadline.Add(-cleanupTime))
	defer cancel()
	columns := []*v1.WarehouseColumn{
		{Name: "id", Type: v1.WarehouseType_WAREHOUSE_TYPE_INTEGER}, {Name: "version", Type: v1.WarehouseType_WAREHOUSE_TYPE_INTEGER},
		{Name: "properties", Type: v1.WarehouseType_WAREHOUSE_TYPE_JSON},
	}
	made := &v1.WarehouseTable{Name: table, Columns: columns, KeyColumn: "id", VersionColumn: "version"}
	added := &v1.WarehouseColumn{Name: "contact_id", Type: v1.WarehouseType_WAREHOUSE_TYPE_INTEGER, Nullable: true}
	for _, step := range []struct {
		right string
		run   func() error
	}{
		{"CREATE TABLE", func() error { return s.write(ctx, createTable(table, made, checkMark)) }},
		{"ALTER ADD COLUMN", func() error { return s.write(ctx, addColumns(table, []*v1.WarehouseColumn{added})) }},
		{"ALTER MODIFY COMMENT", func() error {
			return s.write(ctx, "ALTER TABLE "+identifier(table)+" MODIFY COMMENT "+literal(checkMark))
		}},
		{"INSERT", func() error {
			return s.insert(ctx, table, append(columns, added), [][]any{{int64(1), int64(1), "{}", int64(1)}})
		}},
		{rightToUpdate, func() error { return s.write(ctx, "DELETE FROM "+identifier(table)+" WHERE id IN (1)") }},
		{"CREATE VIEW", func() error {
			return s.write(ctx, "CREATE VIEW "+identifier(view)+" AS SELECT id FROM "+identifier(table)+" FINAL COMMENT "+literal(checkMark))
		}},
	} {
		if missing, err := missingOf(step.run(), step.right); len(missing) != 0 || err != nil {
			return missing, err
		}
	}
	return nil, nil
}

const accessDenied = 497

// missingOf names the right that a statement was refused for.
func missingOf(err error, right string) ([]string, error) {
	if server, ok := errors.AsType[*clickhouse.Exception](err); ok && server.Code == accessDenied {
		return []string{right}, nil
	}
	return nil, err
}

// sweep drops what a check left when its connection broke. A younger one may belong to a check that runs now.
func (s *session) sweep(ctx context.Context) error {
	var left []string
	err := s.read(ctx, "SELECT name FROM system.tables WHERE database = currentDatabase() AND startsWith(name, "+literal(checkPrefix)+
		") AND comment = "+literal(checkMark)+" AND metadata_modification_time < now() - INTERVAL 10 MINUTE ORDER BY name DESC",
		func(row driver.Rows) error {
			var name string
			err := row.Scan(&name)
			left = append(left, name)
			return err
		})
	if err != nil {
		return err
	}
	// Those that are left after these wait for the next check.
	for _, name := range left[:min(len(left), 4)] {
		if err := s.drop(ctx, name); err != nil {
			return err
		}
	}
	return nil
}
