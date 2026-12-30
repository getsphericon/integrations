package bigquery_test

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/bigquery"
	"google.golang.org/protobuf/proto"
)

const (
	example = "example-feed"

	jobUser    = "roles/bigquery.jobUser"
	dataEditor = "roles/bigquery.dataEditor"
)

func registry(t testing.TB, client *http.Client) *integrations.Registry {
	t.Helper()
	registry := integrations.NewRegistry()
	if err := registry.Register(bigquery.New(client)); err != nil {
		t.Fatal(err)
	}
	return registry
}

// each runs a test against the adapter embedded and over gRPC, each time with an empty dataset.
func each(t *testing.T, run func(t *testing.T, executor integrations.Executor, db *database)) {
	t.Helper()
	for _, name := range []string{"embedded", "grpc"} {
		t.Run(name, func(t *testing.T) {
			db := newDatabase(t)
			embedded := registry(t, db.google.client())
			var executor integrations.Executor = embedded
			if name == "grpc" {
				executor = integrationstest.Remote(t, embedded)
			}
			run(t, executor, db)
		})
	}
}

func check(t testing.TB, executor integrations.Executor, credentials map[string]string, feed string) *v1.CheckConnectionResponse {
	t.Helper()
	response, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		ProviderId: bigquery.ID, SettingsVersion: bigquery.SettingsVersion, Credentials: credentials, WarehouseFeed: feed,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

// checkFeed is what the check of a Connection says of its feed. The Connection itself has to be available.
func checkFeed(t testing.TB, executor integrations.Executor, credentials map[string]string) *v1.FeatureCheck {
	t.Helper()
	response := check(t, executor, credentials, example)
	if response.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || response.GetIssue() != nil || len(response.GetFeatures()) != 1 {
		t.Fatalf("the check answers %v", response)
	}
	return response.GetFeatures()[0]
}

func TestReadsEveryVersionOfItsSettings(t *testing.T) {
	google := newGoogle(t, nil, "feed")
	integrationstest.SettingsVersions(t, registry(t, google.client()), bigquery.ID, func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
		credentials := maps.Clone(example.Account)
		// The example has no key in it.
		credentials["serviceAccountKey"] = keyFile(t)
		if got := check(t, executor, credentials, ""); got.GetIssue() != nil || got.GetAccountId() != "example.feed" {
			t.Errorf("the check answers %v", got)
		}
	})
}

func TestSaysWhatIsWrongWithTheSettings(t *testing.T) {
	setting := func(name string) *v1.Issue {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, Setting: name}
	}
	changed := func(change func(object)) string {
		var file object
		if err := json.Unmarshal([]byte(keyFile(t)), &file); err != nil {
			t.Fatal(err)
		}
		change(file)
		encoded, _ := json.Marshal(file)
		return string(encoded)
	}
	for name, c := range map[string]struct {
		setting, value string
		want           *v1.Issue
	}{
		"a project's name":     {"project", "My Project", setting("project")},
		"no project":           {"project", "", setting("project")},
		"a path in a dataset":  {"dataset", "feed/tables", setting("dataset")},
		"a dataset not there":  {"dataset", "another", setting("dataset")},
		"another location":     {"location", "us-central1", setting("location")},
		"location, other case": {"location", "eu", nil},
		"no location":          {"location", "", setting("location")},
		"no JSON":              {"serviceAccountKey", "example", setting("serviceAccountKey")},
		"a user's login": {"serviceAccountKey", changed(func(file object) { file["type"] = "authorized_user" }),
			setting("serviceAccountKey")},
		"a cut key": {"serviceAccountKey", changed(func(file object) { file["private_key"] = "-----BEGIN PRIVATE KEY-----" }),
			setting("serviceAccountKey")},
		"a key that was deleted": {"serviceAccountKey", changed(func(file object) { file["private_key_id"] = "another" }),
			&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}},
	} {
		t.Run(name, func(t *testing.T) {
			executor := registry(t, newGoogle(t, nil, "feed").client())
			credentials := credentials(t, "feed")
			credentials[c.setting] = c.value
			if got := check(t, executor, credentials, "").GetIssue(); !proto.Equal(got, c.want) {
				t.Errorf("the check answers %v, want %v", got, c.want)
			}
			// A load does not ask where the dataset is.
			if c.want == nil || name == "another location" {
				return
			}
			target := &v1.WarehouseTableTarget{ProviderId: bigquery.ID, SettingsVersion: 1, Credentials: credentials, Feed: example, Table: tableOf(t, "tags")}
			response, err := executor.LoadWarehouseTable(t.Context(), target, nil, nil)
			if err != nil || !proto.Equal(response.GetIssue(), c.want) {
				t.Errorf("a load answers %v, %v, want %v", response, err, c.want)
			}
		})
	}
}

// The check names every role that is missing, whichever right of it is lost, and leaves nothing behind.
func TestNamesTheRoleThatIsMissing(t *testing.T) {
	for right, want := range map[string][]string{
		"bigquery.jobs.create":                            {jobUser},
		"bigquery.datasets.get":                           {dataEditor},
		"bigquery.tables.list":                            {dataEditor},
		"bigquery.tables.create":                          {dataEditor},
		"bigquery.tables.get":                             {dataEditor},
		"bigquery.tables.getData":                         {dataEditor},
		"bigquery.tables.update":                          {dataEditor},
		"bigquery.tables.updateData":                      {dataEditor},
		"bigquery.jobs.create bigquery.datasets.get":      {jobUser, dataEditor},
		"bigquery.jobs.create bigquery.tables.create":     {jobUser, dataEditor},
		"bigquery.jobs.create bigquery.tables.updateData": {jobUser, dataEditor},
	} {
		t.Run(right, func(t *testing.T) {
			db := newDatabase(t)
			for lost := range strings.SplitSeq(right, " ") {
				db.google.lacks[lost] = true
			}
			got := checkFeed(t, registry(t, db.google.client()), db.credentials)
			if got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED || got.GetAvailability() != v1.CheckState_CHECK_STATE_UNAVAILABLE ||
				!slices.Equal(got.GetMissingRights(), want) {
				t.Errorf("the check says %v, want %v", got, want)
			}
			if left := db.Tables(); len(left) != 0 {
				t.Errorf("the check left %v", left)
			}
		})
	}
}

// Without the right to drop a table the check's own goes by itself.
func TestTheTablesOfACheckExpire(t *testing.T) {
	db := newDatabase(t)
	db.google.lacks["bigquery.tables.delete"] = true
	if got := checkFeed(t, registry(t, db.google.client()), db.credentials); !slices.Equal(got.GetMissingRights(), []string{dataEditor}) {
		t.Errorf("the check says %v", got)
	}
	left := db.Tables()
	if len(left) == 0 {
		t.Error("the test had nothing to look at")
	}
	for _, name := range left {
		if db.table(name)["expirationTime"] == nil {
			t.Errorf("%s stays for good", name)
		}
	}
}

// The check does the work of a feed, so it fails where a load would.
func TestTheCheckFailsWhereALoadWould(t *testing.T) {
	setup, later := v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	refuses := func(match string, reason string) func(*database) {
		return func(db *database) {
			db.google.answer = func(request *http.Request, body []byte) *http.Response {
				if strings.Contains(request.Method+" "+request.URL.Path+" "+string(body), match) {
					return refusal(map[bool]int{true: http.StatusForbidden, false: http.StatusBadRequest}[reason == "rateLimitExceeded"], reason, "refused")
				}
				return nil
			}
		}
	}
	for name, c := range map[string]struct {
		change func(*database)
		want   v1.IssueKind
	}{
		"a project without billing": {func(db *database) { db.google.sandbox = true }, setup},
		"no upload":                 {refuses("POST /upload", "invalid"), setup},
		"no view":                   {refuses(`"view":`, "invalid"), setup},
		"no change of a view":       {refuses("PATCH", "invalid"), setup},
		"no transaction":            {refuses("BEGIN TRANSACTION", "invalidQuery"), setup},
		"no swap":                   {refuses("TRUNCATE", "invalidQuery"), setup},
		"no removal":                {refuses("`contact_id` IN", "invalidQuery"), setup},
		"too much at once":          {refuses("BEGIN TRANSACTION", "rateLimitExceeded"), v1.IssueKind_ISSUE_KIND_THROTTLED},
		"a fault of Google's":       {refuses("BEGIN TRANSACTION", "backendError"), later},
	} {
		t.Run(name, func(t *testing.T) {
			db := newDatabase(t)
			c.change(db)
			got := checkFeed(t, registry(t, db.google.client()), db.credentials)
			if got.GetIssue().GetKind() != c.want {
				t.Errorf("the check says %v, want %v", got, c.want)
			}
			unknown := c.want == later || c.want == v1.IssueKind_ISSUE_KIND_THROTTLED
			if (got.GetAvailability() == v1.CheckState_CHECK_STATE_UNKNOWN) != unknown {
				t.Errorf("the feed is %v", got.GetAvailability())
			}
			if left := db.Tables(); len(left) != 0 {
				t.Errorf("the check left %v", left)
			}
		})
	}
}

// The caller waits no longer than the call lasts, so what the check drops at the end is within it too.
func TestTheCheckEndsInItsTime(t *testing.T) {
	db := newDatabase(t)
	executor := registry(t, db.google.client())
	send(t, executor, db.target("tags"), nil)
	db.google.with(func() {
		db.google.answer = func(request *http.Request, _ []byte) *http.Response {
			if request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, jobsPath) {
				return reply(http.StatusOK, object{"status": object{"state": "RUNNING"}})
			}
			return nil
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	response, err := executor.CheckConnection(ctx, &v1.CheckConnectionRequest{
		ProviderId: bigquery.ID, SettingsVersion: bigquery.SettingsVersion, Credentials: db.credentials, WarehouseFeed: example,
	})
	if err != nil || ctx.Err() != nil || len(response.GetFeatures()) != 1 {
		t.Fatalf("the check answers %v, %v", response, err)
	}
	if got := response.GetFeatures()[0]; got.GetAvailability() != v1.CheckState_CHECK_STATE_UNKNOWN || got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
		t.Errorf("the check says %v", got)
	}
	db.google.late.Wait()
	if left := db.Tables(); !slices.Equal(left, []string{"tags"}) {
		t.Errorf("the check left %v", left)
	}
}

// BigQuery takes seconds for each job, so what one job can prove is not done by two.
func TestTheCheckAsksForFewJobs(t *testing.T) {
	db := newDatabase(t)
	if got := checkFeed(t, registry(t, db.google.client()), db.credentials); got.GetIssue() != nil {
		t.Errorf("the check says %v", got)
	}
	if got := db.google.asked(); len(got) != 1 {
		t.Errorf("the check of an empty dataset runs %d queries: %q", len(got), got)
	}
}
