package postgres

import (
	"context"
	"crypto/rand"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/warehousemark"
	"github.com/getsphericon/integrations/warehouse"
	"github.com/samber/lo"
)

// oldestServer is the oldest that PostgreSQL supports: https://www.postgresql.org/support/versioning/
// A Data source takes any.
const oldestServer = 15

// What a feed's user may lack, as GRANT and ALTER name it.
const (
	usageRight  = "USAGE ON SCHEMA"
	createRight = "CREATE ON SCHEMA"
	ownerRight  = "OWNER"
)

// checkFeed says whether the schema can take the feed.
func (a *Adapter) checkFeed(ctx context.Context, to account, name string) *v1.FeatureCheck {
	feature := &v1.FeatureCheck{Capability: v1.Capability_CAPABILITY_WAREHOUSE_FEED, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
	if !to.takesFeed() {
		feature.Issue = wrongSetting(schemaSetting)
	} else if db, err := a.openFeed(ctx, to); err != nil {
		feature.Issue = feedIssueOf(err)
	} else {
		defer db.close(ctx)
		if err := db.checkFeed(ctx, name, feature); err != nil {
			feature.Issue = feedIssueOf(err)
		}
	}
	if feature.GetIssue() != nil {
		feature.Availability = stateOf(feature.GetIssue())
	}
	return feature
}

func stateOf(issue *v1.Issue) v1.CheckState {
	if issue.GetKind() == v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
		return v1.CheckState_CHECK_STATE_UNKNOWN
	}
	return v1.CheckState_CHECK_STATE_UNAVAILABLE
}

// checkFeed writes what stands in the way into feature. It does all that a feed does, in a transaction that it takes
// back: nobody sees anything of it, and nothing is left whatever happens.
func (s *session) checkFeed(ctx context.Context, feed string, feature *v1.FeatureCheck) error {
	at := placeOf("warehouse_check__" + strings.ToLower(rand.Text()))
	return s.transact(ctx, transactionOptions{table: at.plain, lockWait: firstLockWait, brief: true, undone: true}, func(t *transaction) error {
		var version int
		var replica, readOnly, published, there, usage, create bool
		var encoding string
		if err := t.QueryRow(ctx, `
			SELECT current_setting('server_version_num')::int / 10000, pg_is_in_recovery(), current_setting('transaction_read_only')::boolean,
				current_setting('server_encoding'), EXISTS (SELECT FROM pg_publication WHERE puballtables), n.oid IS NOT NULL,
				coalesce(has_schema_privilege(n.oid, 'USAGE'), false), coalesce(has_schema_privilege(n.oid, 'CREATE'), false)
			FROM (VALUES ($1::text)) AS wanted (name) LEFT JOIN pg_namespace n ON n.nspname = wanted.name`, string(s.namespace)).
			Scan(&version, &replica, &readOnly, &encoding, &published, &there, &usage, &create); err != nil {
			return err
		}
		switch {
		case version < oldestServer:
			feature.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}
		case replica:
			feature.Issue = wrongSetting(hostSetting)
		case readOnly:
			feature.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
		// Another one has no place for some of the characters.
		case encoding != "UTF8":
			feature.Issue = wrongSetting(databaseSetting)
		// It would take in the feed's tables. A subscriber that does not have them stops at the first row of one, and
		// the customer's own replication with it.
		case published:
			feature.Issue = wrongSetting(databaseSetting)
		case !there:
			feature.Issue = wrongSetting(schemaSetting)
		}
		if feature.GetIssue() != nil {
			return nil
		}
		if err := t.findForeign(ctx, feed, feature); err != nil || feature.GetIssue() != nil {
			return err
		}
		if secured, err := t.ownSecured(ctx); err != nil {
			return err
		} else if secured {
			feature.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
			return nil
		}
		if held, err := t.held(ctx); err != nil {
			return err
		} else if held {
			feature.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
			return nil
		}
		if !usage {
			feature.MissingRights = append(feature.MissingRights, usageRight)
		}
		if !create {
			feature.MissingRights = append(feature.MissingRights, createRight)
		}
		if owns, err := t.ownsAll(ctx, feed); err != nil {
			return err
		} else if !owns {
			feature.MissingRights = append(feature.MissingRights, ownerRight)
		}
		if len(feature.GetMissingRights()) != 0 {
			feature.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
			return nil
		}
		return t.rehearse(ctx, at, feed)
	})
}

func (t *transaction) findForeign(ctx context.Context, feed string, feature *v1.FeatureCheck) error {
	tables := warehouse.Tables()
	names := lo.FlatMap(tables, func(table *v1.WarehouseTable, _ int) []string { return placeOf(table.GetName()).names() })
	stands, err := t.look(ctx, names)
	if err != nil {
		return err
	}
	feature.ForeignTables = lo.FilterMap(tables, func(table *v1.WarehouseTable, _ int) (string, bool) {
		return table.GetName(), foreign(placeOf(table.GetName()), stands, feed)
	})
	if len(feature.GetForeignTables()) != 0 {
		feature.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	}
	return nil
}

// ownSecured tells whether a swap would be refused for the row security of a table.
func (t *transaction) ownSecured(ctx context.Context) (bool, error) {
	tables := lo.Map(warehouse.Tables(), func(table *v1.WarehouseTable, _ int) string { return placeOf(table.GetName()).rows })
	return t.secured(ctx, tables...)
}

// held tells whether something of the customer's keeps a table from being dropped, now or after it was swapped in.
//
// What depends on a table normally refuses its drop, and what does so in another way goes with it, as do its row
// type and its indexes, which have dependents of their own:
// https://www.postgresql.org/docs/current/catalog-pg-depend.html
// The view of the feed in front of a table lets go of it in a swap. The guide has the same query for a customer.
func (t *transaction) held(ctx context.Context) (held bool, err error) {
	tables := lo.FlatMap(warehouse.Tables(), func(table *v1.WarehouseTable, _ int) []string {
		at := placeOf(table.GetName())
		return []string{at.rows, at.beside}
	})
	err = t.QueryRow(ctx, `
		WITH RECURSIVE dropped AS (
			SELECT oid AS held, 'pg_class'::regclass::oid AS classid, oid AS objid FROM pg_class
			WHERE relnamespace = (SELECT oid FROM pg_namespace WHERE nspname = $1::text) AND relkind = 'r' AND relname = ANY ($2::text[])
			UNION
			SELECT held, d.classid, d.objid FROM dropped JOIN pg_depend d ON d.refclassid = dropped.classid AND d.refobjid = dropped.objid
			WHERE d.deptype <> 'n'
		)
		SELECT EXISTS (
			SELECT FROM dropped
			JOIN pg_class t ON t.oid = held
			JOIN pg_depend d ON d.refclassid = dropped.classid AND d.refobjid = dropped.objid AND d.deptype = 'n'
			LEFT JOIN pg_rewrite r ON d.classid = 'pg_rewrite'::regclass AND r.oid = d.objid
			LEFT JOIN pg_class v ON v.oid = r.ev_class
			WHERE (held, d.classid, d.objid) NOT IN (TABLE dropped)
				AND (v.relnamespace, v.relname || '__internal') IS DISTINCT FROM (t.relnamespace, t.relname::text)
		)`, string(t.namespace), tables).Scan(&held)
	return held, err
}

// ownsAll tells whether all that the feed made belongs to the user: an account can have got another one since. A
// member of the owner may change it all, but what they make is their own, and the views of the owner cannot read it.
func (t *transaction) ownsAll(ctx context.Context, feed string) (bool, error) {
	var owns bool
	err := t.QueryRow(ctx, `
		SELECT coalesce(bool_and(pg_get_userbyid(relowner) = current_user), true) FROM pg_class
		WHERE relnamespace = (SELECT oid FROM pg_namespace WHERE nspname = $1::text) AND relkind IN ('r', 'v')
			AND position('[warehouse-feed feed=' || $2::text || ' ' IN replace(obj_description(oid, 'pg_class'), ']', ' ')) > 0`, string(t.namespace), feed).Scan(&owns)
	return owns, err
}

// rehearse does each thing that a feed does.
func (t *transaction) rehearse(ctx context.Context, at place, feed string) error {
	table := &v1.WarehouseTable{
		Name: at.plain, KeyColumn: "id", VersionColumn: "version", ContactColumn: "contact_id",
		Columns: []*v1.WarehouseColumn{
			{Name: "id", Type: v1.WarehouseType_WAREHOUSE_TYPE_INTEGER}, {Name: "version", Type: v1.WarehouseType_WAREHOUSE_TYPE_INTEGER},
			{Name: "contact_id", Type: v1.WarehouseType_WAREHOUSE_TYPE_INTEGER}, {Name: actionColumn, Type: v1.WarehouseType_WAREHOUSE_TYPE_TEXT},
		},
	}
	mark := warehousemark.Mark{Feed: feed}
	columns := columnsOf(table)
	added := field{"properties", "jsonb"}
	one, action := "1", "check"
	events := t.eventView(at.plain, &v1.WarehouseView{
		Name: at.plain + "_events", Action: action, Columns: []string{"id"},
		Properties: []*v1.WarehouseViewProperty{{Name: "property", Type: v1.WarehouseType_WAREHOUSE_TYPE_NUMBER, Path: []string{"property"}}},
	})
	for _, step := range []func() error{
		func() error { return t.createTable(ctx, at.rows, table, mark, at.text()) },
		func() error { return t.addColumns(ctx, at.rows, []field{added}) },
		func() error { return t.make(ctx, t.plainView(at, at.rows, append(columns, added)), feed, standing{}) },
		func() error { return t.make(ctx, events, feed, standing{}) },
		func() error {
			return t.upsert(ctx, at.rows, table, []row{{id: 1, version: 1, values: []*string{&one, &one, &one, &action}}})
		},
		func() error { return t.remove(ctx, at.rows, "contact_id", []int64{1}) },
		func() error { return t.createTable(ctx, at.beside, table, mark, at.text()) },
		func() error { return t.addColumns(ctx, at.beside, []field{added}) },
		func() error { return t.shut(ctx, at.plain) },
		func() error {
			return t.make(ctx, t.plainView(at, at.beside, append(columns, added)), feed, standing{columns: append(columns, added)})
		},
		func() error { return t.drop(ctx, at.rows) },
	} {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}
