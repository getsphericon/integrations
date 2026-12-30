package bigquery

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/warehousemark"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The roles that a feed needs, as IAM names them: https://docs.cloud.google.com/bigquery/docs/access-control
const (
	jobUserRole    = "roles/bigquery.jobUser"
	dataEditorRole = "roles/bigquery.dataEditor"
)

// rightsOnTable are asked of the check's own table by their names, before anything that needs them.
var rightsOnTable = []string{
	"bigquery.tables.delete", "bigquery.tables.get", "bigquery.tables.getData", "bigquery.tables.update", "bigquery.tables.updateData",
}

const (
	checkPrefix = "warehouse_check__"
	checkLife   = time.Hour
	// checkEnd is for cancelling the check's jobs, for dropping its tables, and for the answer.
	checkEnd = 3 * time.Second
)

// CheckConnection signs in and looks at the dataset. For a feed it also does everything the feed does, with tables
// of its own.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	unavailable := func(issue *v1.Issue) (*v1.CheckConnectionResponse, error) {
		return &v1.CheckConnectionResponse{Access: stateOf(issue), Issue: issue}, nil
	}
	to, wrong := accountOf(req.GetCredentials())
	if wrong != "" {
		return unavailable(wrongSetting(wrong))
	}
	// The end of the call is kept for what a check leaves to drop, so that whoever waits for it gets its answer.
	if at, set := ctx.Deadline(); set && req.GetWarehouseFeed() != "" {
		work, cancel := context.WithDeadline(ctx, at.Add(-checkEnd))
		defer cancel()
		ctx = work
	}
	s, err := a.open(ctx, to)
	if err != nil {
		return failed(ctx, err, unavailable)
	}
	s.cleanup = checkEnd * 2 / 5
	feature := &v1.FeatureCheck{Capability: v1.Capability_CAPABILITY_WAREHOUSE_FEED, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
	response := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: to.id()}
	var dataset datasetResource
	switch err := s.call(ctx, http.MethodGet, s.datasetPath(), nil, &dataset); {
	case missing(err):
		return unavailable(wrongSetting(datasetSetting))
	// Google does not say whether the dataset is there. Nothing else of the feed could go on.
	case denied(err) && req.GetWarehouseFeed() != "":
		response.Features = []*v1.FeatureCheck{feature}
		feature.MissingRights = s.missingRoles(ctx, dataEditorRole)
		feature.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
		feature.Availability = stateOf(feature.GetIssue())
		return response, nil
	case err != nil:
		return failed(ctx, err, unavailable)
	case !strings.EqualFold(dataset.Location, to.location):
		return unavailable(wrongSetting(locationSetting))
	}
	if req.GetWarehouseFeed() == "" {
		return response, nil
	}
	response.Features = []*v1.FeatureCheck{feature}
	if err := s.checkFeed(ctx, req.GetWarehouseFeed(), dataset.expires(), feature); err != nil {
		if _, err := failed(ctx, err, func(issue *v1.Issue) (*v1.CheckConnectionResponse, error) {
			feature.Issue = issue
			return nil, nil
		}); err != nil {
			return nil, err
		}
	}
	if feature.GetIssue() != nil {
		feature.Availability = stateOf(feature.GetIssue())
	}
	return response, nil
}

// failed tells what Google refused. A check that ran out of its time, or does not know how a job of its own ended, is
// one to be made again.
func failed(ctx context.Context, err error, answer func(*v1.Issue) (*v1.CheckConnectionResponse, error)) (*v1.CheckConnectionResponse, error) {
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil, ctx.Err()
	}
	if ctx.Err() != nil || errors.Is(err, errUnknown) {
		return answer(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE})
	}
	if _, ok := errors.AsType[refusal](err); ok {
		return answer(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED})
	}
	if refused := refused(err); refused != nil {
		return answer(refused.issue)
	}
	return nil, err
}

func stateOf(issue *v1.Issue) v1.CheckState {
	switch issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_THROTTLED:
		return v1.CheckState_CHECK_STATE_UNKNOWN
	default:
		return v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
}

// missingRoles adds to known the role that running a query would need.
func (s *session) missingRoles(ctx context.Context, known ...string) []string {
	if _, err := s.query(ctx, "SELECT 1"); denied(err) {
		return append([]string{jobUserRole}, known...)
	}
	return known
}

// checkFeed writes what stands in the way into feature.
func (s *session) checkFeed(ctx context.Context, feed string, expires bool, feature *v1.FeatureCheck) error {
	tables := integrations.WarehouseTables()
	stands := make([]*standing, len(tables))
	var left []string
	places := make([]int, len(tables)+1)
	for i := range places {
		places[i] = i
	}
	err := together(places, func(i int) (err error) {
		if i == len(tables) {
			left, err = s.list(ctx, checkPrefix)
			return err
		}
		stands[i], err = s.look(ctx, tables[i].GetName())
		return err
	})
	if denied(err) {
		return s.lacks(ctx, feature, dataEditorRole)
	}
	if err != nil {
		return err
	}
	for i, table := range tables {
		if stands[i] != nil && !stands[i].tableOf(feed) {
			feature.ForeignTables = append(feature.ForeignTables, table.GetName())
		}
	}
	if len(feature.GetForeignTables()) != 0 {
		feature.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
		return nil
	}
	if err := s.rehearse(ctx, feed, expires, tables, stands); err != nil {
		if missing, ok := errors.AsType[missingRoleError](err); ok {
			return s.lacks(ctx, feature, missing.roles...)
		}
		if denied(err) {
			return s.lacks(ctx, feature)
		}
		return err
	}
	// They expire by themselves, unless a dataset forbids it. One that has just been made can be another check's.
	return s.dropOld(ctx, left)
}

// lacks names the roles that are missing. It asks for the right to run a job only now, since that takes one.
func (s *session) lacks(ctx context.Context, feature *v1.FeatureCheck, roles ...string) error {
	feature.MissingRights, feature.Issue = s.missingRoles(ctx, roles...), &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
	return nil
}

type missingRoleError struct{ roles []string }

func (missingRoleError) Error() string { return "a role is missing" }

func (s *session) dropOld(ctx context.Context, names []string) error {
	return together(names, func(name string) error {
		found, err := s.look(ctx, name)
		if err != nil || found == nil || found.ExpirationTime == "" || found.ExpirationTime > expiry(time.Now().Add(checkLife-10*time.Minute)) {
			return err
		}
		return s.drop(ctx, name)
	})
}

// rehearse does each thing that a feed does. All that it makes is dropped at the end, and expires if it cannot be.
//
// BigQuery takes a second or more for each job, so there are three: a load job, a query for each table that stands, and
// one transaction with every statement of a load, a removal and a swap. A new column is left out: it needs no other right
// than a changed view does.
func (s *session) rehearse(ctx context.Context, feed string, expires bool, tables []*v1.WarehouseTable, stands []*standing) error {
	events := tables[slices.IndexFunc(tables, partitioned)]
	name := checkPrefix + strings.ToLower(rand.Text())
	rows, shown := name+rowsInfix, name+"_events"
	defer s.dropAfter(ctx, name, rows, shown)
	wanted := s.tableFor(name, events, warehousemark.Mark{Feed: feed}, feedsText)
	wanted.ExpirationTime = expiry(time.Now().Add(checkLife))
	if expires {
		wanted.Partitioning.ExpirationMs = longestPartition
	}
	if _, err := s.make(ctx, wanted); err != nil {
		if denied(err) {
			return missingRoleError{[]string{dataEditorRole}}
		}
		return err
	}
	var has struct {
		Permissions []string `json:"permissions"`
	}
	// https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/tables/testIamPermissions
	if err := s.call(ctx, http.MethodPost, s.tablePath(name)+":testIamPermissions", map[string]any{"permissions": rightsOnTable}, &has); err != nil {
		return err
	}
	if slices.ContainsFunc(rightsOnTable, func(right string) bool { return !slices.Contains(has.Permissions, right) }) {
		return missingRoleError{[]string{dataEditorRole}}
	}
	return together([]func() error{
		func() error { return s.guardAll(ctx, tables, stands) },
		func() error { return s.rehearseLoad(ctx, feed, events, name, rows) },
		func() error { return s.rehearseView(ctx, feed, name, shown, wanted.ExpirationTime) },
	}, func(step func() error) error { return step() })
}

func (s *session) guardAll(ctx context.Context, tables []*v1.WarehouseTable, stands []*standing) error {
	places := make([]int, len(tables))
	for i := range places {
		places[i] = i
	}
	return together(places, func(i int) error { return s.guard(ctx, tables[i], stands[i]) })
}

// rehearseLoad brings a row on its way, and in one transaction empties the table, takes the row in and removes it.
func (s *session) rehearseLoad(ctx context.Context, feed string, events *v1.WarehouseTable, name, rows string) error {
	w, err := s.await(ctx, rows, events, feed)
	if err != nil {
		return err
	}
	if err := w.add(ctx, &v1.WarehouseRow{Row: &v1.WarehouseRow_Event{Event: &v1.WarehouseEvent{
		Id: 1, Version: 1, Action: "check", OccurredAt: timestamppb.Now(), ContactId: proto.Int64(1), Properties: `{"property":1}`,
	}}}); err != nil {
		return err
	}
	if err := w.arrive(ctx); err != nil {
		return err
	}
	statements := append([]string{"TRUNCATE TABLE " + s.name(name)}, w.settle(name)...)
	return s.change(ctx, append(statements, s.removeIDs(name, events, map[string][]string{"contact_id": {"1"}}))...)
}

func (s *session) rehearseView(ctx context.Context, feed, table, name, expiration string) error {
	described := &v1.WarehouseView{Name: name, Action: "check", Columns: []string{"id"}}
	made, err := s.make(ctx, &standing{
		Reference: s.reference(name), Description: warehousemark.Mark{Feed: feed}.Comment(viewText),
		View: &viewDefinition{Query: s.eventView(table, described).query}, ExpirationTime: expiration,
	})
	if err != nil {
		return err
	}
	described.Properties = []*v1.WarehouseViewProperty{{Name: "property", Type: v1.WarehouseType_WAREHOUSE_TYPE_NUMBER, Path: []string{"property"}}}
	return s.makeView(ctx, s.eventView(table, described), feed, made)
}
