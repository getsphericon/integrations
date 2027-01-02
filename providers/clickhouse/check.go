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
	"github.com/getsphericon/integrations/warehouse"
	"github.com/samber/lo"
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

// rightToEngine is what a server with table_engines_require_grant asks for beside CREATE TABLE. Only a table
// that is made tells: ClickHouse Cloud does not support the right, and nobody there has it.
const rightToEngine = "TABLE ENGINE ON ReplacingMergeTree"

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
	to, wrong := accountOf(req.GetAccount().GetCredentials().GetValues())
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
	// The server does not say the engine to a user who has no right in the database. One that is not there it
	// refuses before.
	if engine != "" && engine != "Atomic" && engine != "Shared" {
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
	tables := warehouse.Tables()
	names := lo.FlatMap(tables, func(table *v1.WarehouseTable, _ int) []string { return placeOf(table.GetName()).names() })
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

// granted tells whether the user has every one of rights on the whole database.
func (s *session) granted(ctx context.Context, more clickhouse.Settings, rights ...string) (bool, error) {
	var yes uint8
	err := s.readWith(ctx, more, "CHECK GRANT "+strings.Join(rights, ", ")+" ON *", func(row driver.Rows) error { return row.Scan(&yes) })
	return yes == 1, err
}

func (s *session) missingRights(ctx context.Context) ([]string, error) {
	// The limits are those of the longest load, which a profile may forbid where it allows the check's own.
	granted := func(rights ...string) (bool, error) {
		return s.granted(ctx, limits(integrations.MaxCallDuration), rights...)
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

// rehearse does what a feed does, with tables and a view that it drops again whatever happens. A removal by
// Contact, the view of a property and an exchange each fail with settings that the rest does not mind.
func (s *session) rehearse(ctx context.Context) (missing []string, err error) {
	at := placeOf(checkPrefix + strings.ToLower(rand.Text()))
	if err := s.sweep(ctx); err != nil {
		return nil, err
	}
	defer func() {
		// The time of the check itself may be over.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*cleanupTime)
		defer cancel()
		if left := s.drop(ctx, at.names()...); err == nil && len(missing) == 0 {
			missing, err = missingOf(left, "DROP TABLE")
		}
	}()
	deadline, _ := ctx.Deadline()
	ctx, cancel := context.WithDeadline(ctx, deadline.Add(-cleanupTime))
	defer cancel()
	columns := []*v1.WarehouseColumn{
		{Name: "id", Type: v1.WarehouseType_WAREHOUSE_TYPE_INTEGER}, {Name: "version", Type: v1.WarehouseType_WAREHOUSE_TYPE_INTEGER},
		{Name: "action", Type: v1.WarehouseType_WAREHOUSE_TYPE_TEXT}, {Name: "properties", Type: v1.WarehouseType_WAREHOUSE_TYPE_JSON},
	}
	added := &v1.WarehouseColumn{Name: "contact_id", Type: v1.WarehouseType_WAREHOUSE_TYPE_INTEGER, Nullable: true}
	made := &v1.WarehouseTable{Name: at.plain, Columns: columns, KeyColumn: "id", VersionColumn: "version", ContactColumn: "contact_id"}
	property := &v1.WarehouseViewProperty{Name: "a property", Type: v1.WarehouseType_WAREHOUSE_TYPE_NUMBER, Path: []string{"a property"}}
	events := eventView(at.rows, &v1.WarehouseView{Name: at.plain, Action: "check", Columns: []string{"id"}, Properties: []*v1.WarehouseViewProperty{property}})
	pair := pairView(at, []string{"id", "contact_id"})
	created := func(verb string, made view) error {
		return s.write(ctx, verb+identifier(made.name)+" AS "+made.query+" COMMENT "+literal(checkMark))
	}
	for _, step := range []struct {
		right string
		run   func() error
	}{
		{rightToEngine, func() error { return s.write(ctx, createTable(at.rows, made, checkMark)) }},
		{"ALTER ADD COLUMN", func() error {
			return s.write(ctx, addColumns(at.rows, []*v1.WarehouseColumn{added})+", MODIFY COMMENT "+literal(checkMark))
		}},
		{"INSERT", func() error {
			return s.insert(ctx, at.rows, append(columns, added), [][]any{{int64(1), int64(1), "check", `{"a property":1}`, int64(1)}})
		}},
		{rightToUpdate, func() error {
			f := feed{session: s, target: &v1.WarehouseTableTarget{Table: made}}
			return f.removeContacts(ctx, at.rows, []int64{1})
		}},
		{"CREATE VIEW", func() error { return created("CREATE VIEW ", events) }},
		{"DROP VIEW", func() error { return created("CREATE OR REPLACE VIEW ", pair) }},
		{rightToEngine, func() error { return s.write(ctx, createTable(at.beside, made, checkMark)) }},
		{"DROP TABLE", func() error { return s.write(ctx, exchange(at.rows, at.beside)) }},
		{"DROP TABLE", func() error { return s.write(ctx, rename(at.beside, at.old)) }},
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
	if len(left) == 0 {
		return nil
	}
	// Those that are left after these wait for the next check.
	return s.drop(ctx, left[:min(len(left), 8)]...)
}
