package googleads_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/googleads"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
)

const (
	ready      = v1.AdAudienceState_AD_AUDIENCE_STATE_READY
	processing = v1.AdAudienceState_AD_AUDIENCE_STATE_PROCESSING
	small      = v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL
	failed     = v1.AdAudienceState_AD_AUDIENCE_STATE_FAILED
	missing    = v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING
	noState    = v1.AdAudienceState_AD_AUDIENCE_STATE_UNSPECIFIED

	available   = v1.CheckState_CHECK_STATE_AVAILABLE
	unavailable = v1.CheckState_CHECK_STATE_UNAVAILABLE
	unknown     = v1.CheckState_CHECK_STATE_UNKNOWN

	unspecified = v1.IssueKind_ISSUE_KIND_UNSPECIFIED
	unsupported = v1.IssueKind_ISSUE_KIND_UNSUPPORTED
	invalid     = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
	denied      = v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
	setup       = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	throttled   = v1.IssueKind_ISSUE_KIND_THROTTLED
	down        = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	rejected    = v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED

	// Each operation asks for its own scope. A check reads both a list and a figure.
	audienceScope = "https://www.googleapis.com/auth/datamanager"
	spendScope    = "https://www.googleapis.com/auth/adwords"
	checkScope    = audienceScope + " " + spendScope

	audienceName = `Buyers "fixture" \ one`
	customer     = "1234567890"
	manager      = "9876543210"
	email        = "sync@example-project.iam.gserviceaccount.com"
	keyID        = "key-one"
	// echo is what a refusal of the stand-in repeats, which no answer may carry further.
	echo = "echo-of-the-request"

	lists    = "/v1/accountTypes/GOOGLE_ADS/accounts/" + customer + "/userLists"
	tokens   = "POST /token"
	create   = "POST userLists"
	find     = "GET userLists"
	get      = "GET userLists/N"
	deletion = "DELETE userLists/N"
	ingest   = "POST ingest"
	removal  = "POST removeAll"
	status   = "GET status"
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

var privateKey = sync.OnceValues(func() (*rsa.PrivateKey, string) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		panic(err)
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
})

func keyFile(changes object) string {
	_, private := privateKey()
	file := object{
		"type": "service_account", "client_email": email, "private_key": private, "private_key_id": keyID,
		"token_uri": "https://attacker.example.com/token",
	}
	maps.Copy(file, changes)
	return jsontest.Of(file)
}

func settings() map[string]string {
	return map[string]string{"customerId": "123-456-7890", "serviceAccountKey": keyFile(nil)}
}

type storedList struct {
	name     string
	readOnly bool
	// members are when each was last added, by their identifiers.
	members map[string]time.Time
	fields  object
}

// refused is a refusal by its status and the reason of its details, and by that of a field violation when it has one.
type refused struct {
	status            int
	reason, violation string
}

func refusal(status int, reason string) refused { return refused{status: status, reason: reason} }

// google is the token address and the part of the Data Manager API the adapter calls. It takes a change of
// members at once and says of its request what the test set.
type google struct {
	t *testing.T
	// offset is how far Google's clock is from the one of this machine, and undated leaves it unsaid.
	offset  time.Duration
	undated bool
	// page is the most lists of one page, unfiltered answers lists whatever the filter says, and endless names a page
	// after each.
	page       int
	unfiltered bool
	endless    bool
	// newID is the ID of a list that is made, a number when empty. described is what is answered about a list, as it
	// is, in place of what the stand-in holds.
	newID     string
	described string
	// request names the requests, and reason is the one their errors give.
	request func(int) string
	reason  string
	// before runs when a call comes in, and the call hang has no answer until its request ends.
	before func(call string)
	hang   string
	made   int
	lists  map[string]*storedList
	// requests are the states of the requests by their ID; a new one is as fresh says.
	requests map[string]string
	fresh    string
	// refusals answer a call by its name, a status of 0 by a lost connection, after letting as many pass as
	// after says. lost carries the call out and loses the answer.
	refusals map[string]refused
	after    map[string]int
	lost     map[string]bool
	calls    []string
	// searches are the queries for the lists.
	searches []url.Values
	ingests  []object
	removals []object
	login    string
	keyID    string
	// ads is the Google Ads API.
	ads adsAPI
	// scope is what the token of the operation under way has to be asked for.
	scope string
}

func (g *google) RoundTrip(req *http.Request) (*http.Response, error) {
	answer := func(status int, body string) (*http.Response, error) {
		header := http.Header{"Location": {"https://elsewhere.example.com/"}}
		if !g.undated {
			header.Set("Date", g.now().UTC().Format(http.TimeFormat))
		}
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
	if req.URL.Scheme == "https" && req.URL.Host == "googleads.googleapis.com" {
		return g.report(req)
	}
	var call string
	switch path := req.URL.Path; {
	case req.URL.String() == "https://oauth2.googleapis.com/token":
		call = req.Method + " /token"
	case req.URL.Scheme != "https" || req.URL.Host != "datamanager.googleapis.com":
		return g.unexpected(req)
	case path == lists:
		call = req.Method + " userLists"
	case strings.HasPrefix(path, lists+"/"):
		call = req.Method + " userLists/N"
	case path == "/v1/requestStatus:retrieve":
		call = req.Method + " status"
	default:
		call = req.Method + " " + strings.TrimPrefix(path, "/v1/audienceMembers:")
	}
	if call != tokens && !assert.Equal(g.t, "Bearer example-token", req.Header.Get("Authorization"), call) {
		return g.unexpected(req)
	}
	// A call about the members names the manager in its body.
	login := ""
	if strings.HasPrefix(req.URL.Path, lists) {
		login = g.login
	}
	if !assert.Equal(g.t, login, req.Header.Get("Login-Account"), call) {
		return g.unexpected(req)
	}
	g.calls = append(g.calls, call)
	if g.before != nil {
		g.before(call)
	}
	if g.hang == call {
		<-req.Context().Done()
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if refusal, ok := g.refusals[call]; ok && g.after[call] == 0 {
		if refusal.status == 0 {
			return nil, errors.New("connection reset " + echo)
		}
		details := list{object{"reason": refusal.reason}}
		if refusal.violation != "" {
			details = append(details, object{"fieldViolations": list{object{"reason": refusal.violation}}})
		}
		return answer(refusal.status, jsontest.Of(object{"error": object{"code": refusal.status, "message": echo, "details": details}}))
	} else if ok {
		g.after[call]--
	}
	if g.described != "" && call == get {
		return answer(http.StatusOK, g.described)
	}
	code, body := g.answer(call, req)
	if g.lost[call] {
		return nil, errors.New("connection reset")
	}
	return answer(code, jsontest.Of(body))
}

// unexpected refuses a request that is not to be made, and fails the test.
func (g *google) unexpected(req *http.Request) (*http.Response, error) {
	g.calls = append(g.calls, "unexpected "+req.Method+" "+req.URL.Host)
	assert.Fail(g.t, "an unexpected request", "%s %s with the headers %v", req.Method, req.URL, req.Header)
	return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
}

func (g *google) now() time.Time { return time.Now().Add(g.offset) }

// notFound is how Google says that something is gone.
func notFound() (int, any) {
	return http.StatusNotFound, object{"error": object{"status": "NOT_FOUND"}}
}

func (g *google) answer(call string, req *http.Request) (int, any) {
	id := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
	switch call {
	case tokens:
		g.statement(req)
		return http.StatusOK, object{"access_token": "example-token", "expires_in": 3599}
	case find:
		return http.StatusOK, g.search(req.URL.Query())
	case create:
		fields := g.decode(req)
		name, _ := fields["displayName"].(string)
		for _, held := range g.lists {
			if held.name == name {
				return http.StatusBadRequest, object{"error": object{"details": list{
					object{"fieldViolations": list{object{"reason": "DISPLAY_NAME_ALREADY_USED"}}},
				}}}
			}
		}
		g.made++
		id := g.newID
		if id == "" {
			id = strconv.Itoa(g.made)
		}
		g.lists[id] = &storedList{name: name, fields: fields, members: map[string]time.Time{}}
		return http.StatusOK, g.describe(id)
	case get:
		if g.lists[id] == nil {
			return notFound()
		}
		return http.StatusOK, g.describe(id)
	case deletion:
		if g.lists[id] == nil {
			return notFound()
		}
		delete(g.lists, id)
		return http.StatusOK, object{}
	case status:
		state, ok := g.requests[req.URL.Query().Get("requestId")]
		if !ok {
			return notFound()
		}
		if state == "" {
			return http.StatusOK, object{}
		}
		destination := object{"requestStatus": state}
		if g.reason != "" {
			destination["errorInfo"] = object{"errorCounts": list{object{"recordCount": "3", "reason": g.reason}}}
		}
		return http.StatusOK, object{"requestStatusPerDestination": list{destination}}
	case ingest, removal:
		return g.change(call, g.decode(req))
	}
	assert.Fail(g.t, "an unknown request", "%s %s", req.Method, req.URL.Path)
	return http.StatusTeapot, nil
}

// search answers a page of the lists. Google leaves the field out when there are none.
func (g *google) search(query url.Values) object {
	g.searches = append(g.searches, query)
	var found list
	for _, id := range slices.Sorted(maps.Keys(g.lists)) {
		filter := query.Get("filter")
		if g.unfiltered || filter == "" || filter == `display_name = "`+strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(g.lists[id].name)+`"` {
			found = append(found, g.describe(id))
		}
	}
	from, _ := strconv.Atoi(query.Get("pageToken"))
	from = min(from, len(found))
	page, to := object{}, len(found)
	if g.page != 0 && to > from+g.page {
		to = from + g.page
		page["nextPageToken"] = strconv.Itoa(to)
	}
	if g.endless {
		page["nextPageToken"] = "more"
	}
	if from < to {
		page["userLists"] = found[from:to]
	}
	return page
}

// change carries out a change of the members of a list.
func (g *google) change(call string, body object) (int, any) {
	held := g.lists[destinationOf(body)]
	if held == nil {
		return notFound()
	}
	if call == ingest {
		g.ingests = append(g.ingests, body)
		for _, sent := range membersOf(body) {
			member, _ := sent.(object)
			held.members[jsontest.Of(member)] = g.now()
		}
	} else {
		g.removals = append(g.removals, body)
		asOf, _ := body["removeAsOfTime"].(string)
		before, err := time.Parse(time.RFC3339Nano, asOf)
		if assert.NoError(g.t, err) {
			assert.False(g.t, before.After(g.now()), "removes as of %s, which is to come", asOf)
			assert.Equal(g.t, time.UTC, before.Location())
		}
		maps.DeleteFunc(held.members, func(_ string, added time.Time) bool { return added.Before(before) })
	}
	g.made++
	request := "request-" + strconv.Itoa(g.made)
	if g.request != nil {
		request = g.request(g.made)
	}
	g.requests[request] = g.fresh
	return http.StatusOK, object{"requestId": request}
}

// destinationOf is the list that a change of members names, empty when it names no list or several.
func destinationOf(change object) string {
	to, _ := change["destinations"].(list)
	if len(to) != 1 {
		return ""
	}
	destination, _ := to[0].(object)
	id, _ := destination["productDestinationId"].(string)
	return id
}

func membersOf(change object) list {
	members, _ := change["audienceMembers"].(list)
	return members
}

func (g *google) statement(req *http.Request) {
	if assert.NoError(g.t, req.ParseForm()) {
		assert.Equal(g.t, "urn:ietf:params:oauth:grant-type:jwt-bearer", req.PostForm.Get("grant_type"))
	}
	key, _ := privateKey()
	claims := struct {
		jwt.RegisteredClaims
		Scope string `json:"scope"`
	}{}
	token, err := jwt.ParseWithClaims(req.PostForm.Get("assertion"), &claims, func(*jwt.Token) (any, error) { return &key.PublicKey, nil },
		jwt.WithValidMethods([]string{"RS256"}), jwt.WithAudience("https://oauth2.googleapis.com/token"), jwt.WithIssuer(email),
		jwt.WithExpirationRequired())
	if assert.NoError(g.t, err) && assert.NotNil(g.t, claims.IssuedAt) {
		assert.Equal(g.t, g.keyID, token.Header["kid"])
		assert.Equal(g.t, g.scope, claims.Scope)
		// Google takes a statement of an hour at most.
		assert.Equal(g.t, time.Hour, claims.ExpiresAt.Sub(claims.IssuedAt.Time))
	}
}

func (g *google) decode(req *http.Request) object {
	assert.Equal(g.t, "application/json", req.Header.Get("Content-Type"))
	var body object
	assert.NoError(g.t, json.NewDecoder(req.Body).Decode(&body))
	return body
}

func (g *google) describe(id string) object {
	return object{"id": id, "displayName": g.lists[id].name, "readOnly": g.lists[id].readOnly, "membershipStatus": "OPEN"}
}

// asks makes the tokens asked for from now on have to be for scope, until the returned func is called.
func (g *google) asks(scope string) func() {
	before := g.scope
	g.scope = scope
	return func() { g.scope = before }
}

// finish makes every request end in state.
func (g *google) finish(state string) {
	for request := range g.requests {
		g.requests[request] = state
	}
}

// age moves the members of every list an hour back, as if the next call came that much later.
func (g *google) age() {
	for _, held := range g.lists {
		for identifiers, added := range held.members {
			held.members[identifiers] = added.Add(-time.Hour)
		}
	}
}

func (g *google) count(call string) (count int) {
	for _, made := range g.calls {
		if made == call {
			count++
		}
	}
	return count
}

// sizes are how many people each ingest had.
func (g *google) sizes() (sizes []int) {
	for _, sent := range g.ingests {
		sizes = append(sizes, len(membersOf(sent)))
	}
	return sizes
}

// hold puts a list of the owner's beside those the adapter makes.
func (g *google) hold(id string, held storedList) {
	held.members = map[string]time.Time{}
	g.lists[id] = &held
}

func newGoogle(t *testing.T) *google {
	return &google{
		t: t, lists: map[string]*storedList{}, requests: map[string]string{}, fresh: "PROCESSING", keyID: keyID,
		refusals: map[string]refused{}, after: map[string]int{}, lost: map[string]bool{}, scope: audienceScope,
	}
}

// audiences is an executor over a stand-in, with what the settings of its account are and the account the caller has
// saved.
type audiences struct {
	t        *testing.T
	executor integrations.Executor
	google   *google
	settings map[string]string
	version  uint32
	saved    string
}

func registryOf(t *testing.T, g *google) *executor.Registry {
	t.Helper()
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(googleads.New(&http.Client{Transport: g})))
	return registry
}

// embedded is for a test that the clock or the end of a gRPC call keeps from running over one.
func embedded(t *testing.T) *audiences {
	t.Helper()
	g := newGoogle(t)
	return &audiences{t: t, executor: registryOf(t, g), google: g, settings: settings(), version: googleads.SettingsVersion, saved: customer}
}

// each runs a test against the adapter embedded and over gRPC, with an account of its own.
func each(t *testing.T, run func(t *testing.T, a *audiences)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			a := embedded(t)
			if mode == "grpc" {
				a.executor = integrationstest.Remote(t, registryOf(t, a.google))
			}
			run(t, a)
		})
	}
}

// eachOf runs every case as each does.
func eachOf(t *testing.T, cases map[string]func(t *testing.T, a *audiences)) {
	t.Helper()
	for name, run := range cases {
		t.Run(name, func(t *testing.T) { each(t, run) })
	}
}

// same fails the test unless got is want in every field, so that got says nothing else either.
func same(t *testing.T, want, got proto.Message) {
	t.Helper()
	assert.Empty(t, cmp.Diff(want, got, protocmp.Transform()))
}

func issueOf(kind v1.IssueKind) *v1.Issue { return &v1.Issue{Kind: kind} }

func crowd(from, count int) []*v1.AdAudienceMember {
	members := make([]*v1.AdAudienceMember, count)
	for i := range members {
		members[i] = &v1.AdAudienceMember{Email: fmt.Sprintf("person-%d@example.com", from+i)}
	}
	return members
}

func listOf(members []*v1.AdAudienceMember) integrations.AdAudienceList {
	return func(yield func(*v1.AdAudienceMember, error) bool) {
		for _, member := range members {
			if !yield(member, nil) {
				return
			}
		}
	}
}

func (a *audiences) account(saved string) *v1.Account {
	return &v1.Account{ProviderId: googleads.ID, SettingsVersion: a.version, Id: saved, Access: integrations.ByCredentials(a.settings)}
}

func (a *audiences) target(external string) *v1.AdAudienceTarget {
	return &v1.AdAudienceTarget{Account: a.account(a.saved), ExternalId: external, Name: audienceName}
}

func (a *audiences) replace(external string, members []*v1.AdAudienceMember) *v1.ReplaceAdAudienceResponse {
	a.t.Helper()
	response, err := a.executor.ReplaceAdAudience(a.t.Context(), a.target(external), listOf(members))
	require.NoError(a.t, err)
	return response
}

func (a *audiences) readRequest(external, progress string) *v1.ReadAdAudienceRequest {
	return &v1.ReadAdAudienceRequest{Account: a.account(a.saved), ExternalId: external, Name: audienceName, Progress: progress}
}

func (a *audiences) read(external, progress string) *v1.ReadAdAudienceResponse {
	a.t.Helper()
	response, err := a.executor.ReadAdAudience(a.t.Context(), a.readRequest(external, progress))
	require.NoError(a.t, err)
	return response
}

func (a *audiences) remove(external string) *v1.DeleteAdAudienceResponse {
	a.t.Helper()
	response, err := a.executor.DeleteAdAudience(a.t.Context(), &v1.DeleteAdAudienceRequest{
		Account: a.account(a.saved), ExternalId: external, Name: audienceName,
	})
	require.NoError(a.t, err)
	return response
}

func (a *audiences) check(saved string) *v1.CheckConnectionResponse {
	a.t.Helper()
	defer a.google.asks(checkScope)()
	response, err := a.executor.CheckConnection(a.t.Context(), &v1.CheckConnectionRequest{Account: a.account(saved)})
	require.NoError(a.t, err)
	return response
}

// connected is the answer of a check that reaches the account, and reads its spend or not.
func connected(reads v1.CheckState) *v1.CheckConnectionResponse {
	return &v1.CheckConnectionResponse{
		Access: available, AccountId: customer,
		Permissions: []*v1.PermissionCheck{{Permission: v1.Permission_PERMISSION_AD_SPEND_READ, Availability: reads}},
	}
}

func (a *audiences) made(count int) *v1.ReplaceAdAudienceResponse {
	a.t.Helper()
	response := a.replace("", crowd(0, count))
	require.Nil(a.t, response.GetIssue())
	require.Equal(a.t, processing, response.GetState())
	require.NotEmpty(a.t, response.GetExternalId())
	require.NotEmpty(a.t, response.GetProgress())
	return response
}

// settle reads until nothing is under way.
func (a *audiences) settle(external, progress string) *v1.ReadAdAudienceResponse {
	a.t.Helper()
	for range 20 {
		a.google.finish("SUCCESS")
		response := a.read(external, progress)
		if response.GetProgress() == "" {
			return response
		}
		progress = response.GetProgress()
	}
	require.FailNow(a.t, "a replacement does not end")
	return nil
}

func hashed(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// sentAs is how a person of these identifiers is sent.
func sentAs(identifiers ...any) object {
	return object{"compositeData": object{"userData": object{"userIdentifiers": identifiers}}}
}

func byEmail(address string) object { return object{"emailAddress": hashed(address)} }

func byPhone(number string) object { return object{"phoneNumber": hashed(number)} }

// holds wants the list at Google to have these members and no others.
func (a *audiences) holds(id string, members ...*v1.AdAudienceMember) {
	a.t.Helper()
	held := a.google.lists[id]
	require.NotNil(a.t, held, "no list %s", id)
	require.Len(a.t, members, len(held.members), "the people of the list %s", id)
	for _, member := range members {
		_, there := held.members[jsontest.Of(sentAs(byEmail(member.GetEmail())))]
		require.True(a.t, there, "%s is not in the list %s", member.GetEmail(), id)
	}
}

// progress is what a replacement under way is kept as.
type progress struct {
	Version  int       `json:"version"`
	List     string    `json:"list"`
	Since    time.Time `json:"since"`
	Step     int       `json:"step"`
	Requests []string  `json:"requests"`
}

func progressOf(t *testing.T, value string) progress {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.DisallowUnknownFields()
	var held progress
	require.NoError(t, decoder.Decode(&held))
	return held
}

func TestAListBecomesACustomerMatchListOfHashes(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		members := append(crowd(0, 100),
			&v1.AdAudienceMember{Email: " Ann.Lee+news@Gmail.com ", Phone: "+14155550100"},
			&v1.AdAudienceMember{Email: "b.o b+x@googlemail.com"}, &v1.AdAudienceMember{Email: "Cy.d+x@example.com"},
			&v1.AdAudienceMember{Phone: "+14155550101"},
			&v1.AdAudienceMember{Email: "no address", Phone: "12"}, &v1.AdAudienceMember{Email: "+x@gmail.com", Phone: "14155550100"},
			&v1.AdAudienceMember{Email: "a@b@example.com"})
		response := a.replace("", members)
		require.Nil(t, response.GetIssue())
		assert.Equal(t, processing, response.GetState())
		assert.Equal(t, int64(104), response.GetMembersSent())
		id := response.GetExternalId()
		require.Contains(t, a.google.lists, id)
		assert.Equal(t, object{
			"displayName": audienceName, "description": "Kept in step with a list of people.", "membershipDuration": "46656000s",
			"ingestedUserListInfo": object{
				"uploadKeyTypes": list{"CONTACT_ID"}, "contactIdInfo": object{"dataSourceType": "DATA_SOURCE_TYPE_FIRST_PARTY"},
			},
		}, a.google.lists[id].fields)

		people := list{}
		for i := range 100 {
			people = append(people, sentAs(byEmail(fmt.Sprintf("person-%d@example.com", i))))
		}
		people = append(people,
			sentAs(byEmail("annlee@gmail.com"), byPhone("+14155550100")), sentAs(byEmail("bob@googlemail.com")),
			sentAs(byEmail("cy.d+x@example.com")), sentAs(byPhone("+14155550101")))
		// It states no consent, since nobody stated one.
		assert.Equal(t, []object{{
			"destinations": list{object{
				"operatingAccount": object{"accountType": "GOOGLE_ADS", "accountId": customer}, "productDestinationId": id,
			}},
			"audienceMembers": people, "encoding": "HEX", "termsOfService": object{"customerMatchTermsOfServiceStatus": "ACCEPTED"},
		}}, a.google.ingests)

		// The progress holds no person and no key.
		held := progressOf(t, response.GetProgress())
		assert.Equal(t, progress{Version: 1, List: id, Since: held.Since, Step: 1, Requests: []string{"request-2"}}, held)
	})
}

func TestConsentAndAManagerAccountAreSentWhenTheSettingsNameThem(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		a.settings["euConsent"], a.settings["managerId"] = "granted", "987-654-3210"
		a.google.login = "accountTypes/GOOGLE_ADS/accounts/" + manager
		made := a.made(100)
		require.Len(t, a.google.ingests, 1)
		assert.Equal(t, object{"adUserData": "CONSENT_GRANTED", "adPersonalization": "CONSENT_GRANTED"}, a.google.ingests[0]["consent"])
		destinations := list{object{
			"operatingAccount":     object{"accountType": "GOOGLE_ADS", "accountId": customer},
			"loginAccount":         object{"accountType": "GOOGLE_ADS", "accountId": manager},
			"productDestinationId": made.GetExternalId(),
		}}
		assert.Equal(t, destinations, a.google.ingests[0]["destinations"])
		a.settle(made.GetExternalId(), made.GetProgress())
		require.Len(t, a.google.removals, 1)
		assert.Equal(t, destinations, a.google.removals[0]["destinations"])

		a.settings["euConsent"] = "notStated"
		a.made(100)
		require.Len(t, a.google.ingests, 2)
		assert.NotContains(t, a.google.ingests[1], "consent")
	})
}

func TestAReplacementRemovesThoseWhoLeftInTwoSteps(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		first := a.made(25_000)
		id := first.GetExternalId()
		assert.Equal(t, []int{8334, 8333, 8333}, a.google.sizes())
		same(t, &v1.ReadAdAudienceResponse{State: ready}, a.settle(id, first.GetProgress()))
		a.holds(id, crowd(0, 25_000)...)
		a.google.age()

		second := a.replace(id, crowd(24_900, 200))
		require.Nil(t, second.GetIssue())
		assert.Equal(t, processing, second.GetState())
		assert.Equal(t, int64(200), second.GetMembersSent())
		assert.Equal(t, id, second.GetExternalId())
		require.Len(t, a.google.removals, 1)
		// Google takes the list in.
		waiting := &v1.ReadAdAudienceResponse{State: processing, Progress: second.GetProgress()}
		same(t, waiting, a.read(id, second.GetProgress()))
		assert.Len(t, a.google.removals, 1)
		a.google.finish("SUCCESS")
		removing := a.read(id, second.GetProgress())
		require.Nil(t, removing.GetIssue())
		assert.Equal(t, processing, removing.GetState())
		require.NotEmpty(t, removing.GetProgress())
		assert.Len(t, a.google.removals, 2)
		a.holds(id, crowd(24_900, 200)...)
		// Google removes the others.
		same(t, removing, a.read(id, removing.GetProgress()))
		a.google.finish("SUCCESS")
		same(t, &v1.ReadAdAudienceResponse{State: ready}, a.read(id, removing.GetProgress()))
		same(t, &v1.ReadAdAudienceResponse{State: ready}, a.read(id, ""))
		assert.Len(t, a.google.removals, 2)
	})
}

func TestAReadingAsksAboutSoManyRequestsAndCarriesOn(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		made := a.made(100)
		id := made.GetExternalId()
		// As a list of more than a million people leaves it, which is more than 32 KiB with long IDs.
		requests := make([]string, 120)
		for i := range requests {
			requests[i] = fmt.Sprintf("%0400d", i)
			a.google.requests[requests[i]] = "SUCCESS"
		}
		next := a.read(id, jsontest.Edit(t, made.GetProgress(), jsontest.Replace("/requests", requests)))
		for _, asked := range []int{50, 100} {
			require.Nil(t, next.GetIssue())
			assert.Equal(t, processing, next.GetState())
			assert.Equal(t, asked, a.google.count(status))
			assert.Equal(t, requests[asked:], progressOf(t, next.GetProgress()).Requests)
			assert.Empty(t, a.google.removals)
			next = a.read(id, next.GetProgress())
		}
		require.Nil(t, next.GetIssue())
		assert.Equal(t, processing, next.GetState())
		assert.Equal(t, 120, a.google.count(status))
		assert.Len(t, a.google.removals, 1)
	})
}

func TestNothingIsRemovedAfterARequestFailed(t *testing.T) {
	for name, fail := range map[string]func(g *google, request string){
		"failed": func(g *google, request string) { g.requests[request] = "FAILED" },
		"gone":   func(g *google, request string) { delete(g.requests, request) },
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				id := a.made(20_100).GetExternalId()
				next := a.replace(id, crowd(0, 20_100))
				a.google.finish("SUCCESS")
				requests := progressOf(t, next.GetProgress()).Requests
				require.Len(t, requests, 3)
				fail(a.google, requests[1])
				same(t, &v1.ReadAdAudienceResponse{State: failed}, a.read(id, next.GetProgress()))
				assert.Equal(t, 2, a.google.count(status))
				assert.Empty(t, a.google.removals)
			})
		})
	}
}

func TestARequestOfNoKnownStateIsUnderWay(t *testing.T) {
	// An empty one is an answer that names no destination.
	for _, state := range []string{"", "REQUEST_STATUS_UNKNOWN"} {
		t.Run(state, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				made := a.made(100)
				a.google.finish(state)
				waiting := &v1.ReadAdAudienceResponse{State: processing, Progress: made.GetProgress()}
				same(t, waiting, a.read(made.GetExternalId(), made.GetProgress()))
				assert.Empty(t, a.google.removals)
			})
		})
	}
}

func TestAPartialSuccessTakesThoseWhoLeftOut(t *testing.T) {
	// A removal that leaves some behind is none.
	for _, state := range []string{"PARTIAL_SUCCESS", "FAILED"} {
		t.Run("a removal that says "+state, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				made := a.made(100)
				a.google.finish("PARTIAL_SUCCESS")
				removing := a.read(made.GetExternalId(), made.GetProgress())
				require.Nil(t, removing.GetIssue())
				assert.Equal(t, processing, removing.GetState())
				require.NotEmpty(t, removing.GetProgress())
				assert.Len(t, a.google.removals, 1)
				a.google.finish(state)
				same(t, &v1.ReadAdAudienceResponse{State: failed}, a.read(made.GetExternalId(), removing.GetProgress()))
			})
		})
	}
}

func TestAnIngestThatFails(t *testing.T) {
	eachOf(t, map[string]func(t *testing.T, a *audiences){
		"leaves the members before": func(t *testing.T, a *audiences) {
			made := a.made(20_100)
			id := made.GetExternalId()
			a.settle(id, made.GetProgress())
			a.google.age()
			a.google.refusals[ingest], a.google.after[ingest] = refusal(http.StatusInternalServerError, ""), 1
			same(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: issueOf(down)}, a.replace(id, crowd(50_000, 20_100)))
			a.holds(id, append(crowd(0, 20_100), crowd(50_000, 6700)...)...)
			assert.Zero(t, a.google.count(deletion))
		},
		"takes a list that was made for it along": func(t *testing.T, a *audiences) {
			a.google.refusals[ingest], a.google.after[ingest] = refusal(http.StatusInternalServerError, ""), 1
			same(t, &v1.ReplaceAdAudienceResponse{Issue: issueOf(down)}, a.replace("", crowd(0, 20_100)))
			assert.Empty(t, a.google.lists)
			assert.Equal(t, []string{tokens, find, create, ingest, ingest, deletion}, a.google.calls)
		},
		"does not miss a list that just was made and is not found yet": func(t *testing.T, a *audiences) {
			a.google.refusals[ingest] = refusal(http.StatusNotFound, "NOT_FOUND")
			same(t, &v1.ReplaceAdAudienceResponse{ExternalId: "1", Issue: issueOf(down)}, a.replace("", crowd(0, 100)))
			assert.Contains(t, a.google.lists, "1")
		},
		"does not miss one that is forbidden and not listed yet": func(t *testing.T, a *audiences) {
			a.google.refusals[ingest] = refusal(http.StatusForbidden, "")
			a.google.before = func(call string) {
				if call == ingest {
					clear(a.google.lists)
				}
			}
			same(t, &v1.ReplaceAdAudienceResponse{ExternalId: "1", Issue: issueOf(down)}, a.replace("", crowd(0, 100)))
			assert.Equal(t, []string{tokens, find, create, ingest, find}, a.google.calls)
		},
		"finds a list that was deleted meanwhile missing": func(t *testing.T, a *audiences) {
			a.google.refusals[ingest] = refusal(http.StatusNotFound, "NOT_FOUND")
			a.google.hold("900", storedList{name: audienceName})
			same(t, &v1.ReplaceAdAudienceResponse{ExternalId: "900", State: missing}, a.replace("900", crowd(0, 100)))
			assert.Equal(t, []string{tokens, get, ingest}, a.google.calls)
		},
	})
}

func TestALostAnswerIsTakenUp(t *testing.T) {
	eachOf(t, map[string]func(t *testing.T, a *audiences){
		"of a making": func(t *testing.T, a *audiences) {
			a.google.lost[create] = true
			same(t, &v1.ReplaceAdAudienceResponse{Issue: issueOf(down)}, a.replace("", crowd(0, 100)))
			assert.Len(t, a.google.lists, 1)
			clear(a.google.lost)
			a.made(100)
			assert.Len(t, a.google.lists, 1)
			assert.Equal(t, 1, a.google.count(create))
			query := url.Values{"pageSize": {"1000"}, "filter": {`display_name = "Buyers \"fixture\" \\ one"`}}
			assert.Equal(t, []url.Values{query, query}, a.google.searches)
		},
		"of a removal": func(t *testing.T, a *audiences) {
			made := a.made(100)
			id := made.GetExternalId()
			a.google.finish("SUCCESS")
			a.google.lost[removal] = true
			lost := a.read(id, made.GetProgress())
			same(t, issueOf(down), lost.GetIssue())
			assert.Equal(t, processing, lost.GetState())
			require.NotEmpty(t, lost.GetProgress())
			clear(a.google.lost)
			same(t, &v1.ReadAdAudienceResponse{State: ready}, a.settle(id, lost.GetProgress()))
			require.Len(t, a.google.removals, 2)
			assert.Equal(t, a.google.removals[0], a.google.removals[1])
		},
	})
}

func TestAProgressThatCannotBeReadRemovesNothing(t *testing.T) {
	sound := jsontest.Of(object{"version": 1, "list": "1", "since": "2026-01-01T00:00:00Z", "step": 1, "requests": list{"request-2"}})
	edited := func(changes ...jsontest.Change) string { return jsontest.Edit(t, sound, changes...) }
	for name, progress := range map[string]string{
		"no JSON":                  "no",
		"empty":                    "{}",
		"another version":          edited(jsontest.Replace("/version", 2)),
		"another list":             edited(jsontest.Replace("/list", "2")),
		"no time":                  edited(jsontest.Remove("/since")),
		"a time to come":           edited(jsontest.Replace("/since", "2999-01-01T00:00:00Z")),
		"a step before the first":  edited(jsontest.Replace("/step", 0)),
		"a step after the last":    edited(jsontest.Replace("/step", 4)),
		"a removal of no request":  edited(jsontest.Replace("/step", 2), jsontest.Replace("/requests", list{})),
		"a removal of two":         edited(jsontest.Replace("/step", 2), jsontest.Add("/requests/-", "request-2")),
		"an emptying of none":      edited(jsontest.Replace("/step", 3), jsontest.Replace("/requests", list{})),
		"a request of another ID":  edited(jsontest.Replace("/requests/0", "a b")),
		"no list of its requests":  edited(jsontest.Remove("/requests")),
		"nothing for its requests": edited(jsontest.Replace("/requests", nil)),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				id := a.made(100).GetExternalId()
				a.google.finish("SUCCESS")
				a.google.calls = nil
				same(t, &v1.ReadAdAudienceResponse{State: failed}, a.read(id, progress))
				assert.Empty(t, a.google.calls)
				// The one it differs from removes the members before.
				read := a.read(id, sound)
				assert.Equal(t, processing, read.GetState())
				assert.Len(t, a.google.removals, 1)
			})
		})
	}
}

func TestNobodyStaysInAListTooShortForAds(t *testing.T) {
	gone := &v1.ReplaceAdAudienceResponse{State: small}
	eachOf(t, map[string]func(t *testing.T, a *audiences){
		"that was not made": func(t *testing.T, a *audiences) {
			same(t, gone, a.replace("", crowd(0, 99)))
			assert.Equal(t, []string{tokens, find}, a.google.calls)
		},
		"by its ID": func(t *testing.T, a *audiences) {
			id := a.made(100).GetExternalId()
			same(t, gone, a.replace(id, nil))
			assert.Empty(t, a.google.lists)
		},
		"that is gone": func(t *testing.T, a *audiences) {
			same(t, gone, a.replace("1", nil))
			assert.Equal(t, []string{tokens, deletion}, a.google.calls)
		},
		"found by its name": func(t *testing.T, a *audiences) {
			a.made(100)
			same(t, gone, a.replace("", crowd(0, 1)))
			assert.Empty(t, a.google.lists)
		},
	})
}

func TestAListDeletedAtGoogleIsMissing(t *testing.T) {
	eachOf(t, map[string]func(t *testing.T, a *audiences){
		"to a replacement": func(t *testing.T, a *audiences) {
			same(t, &v1.ReplaceAdAudienceResponse{ExternalId: "1", State: missing}, a.replace("1", crowd(0, 100)))
			assert.Equal(t, []string{tokens, get}, a.google.calls)
		},
		"to a reading": func(t *testing.T, a *audiences) {
			same(t, &v1.ReadAdAudienceResponse{State: missing}, a.read("1", ""))
			assert.Equal(t, []string{tokens, get}, a.google.calls)
		},
		"to a reading during a replacement": func(t *testing.T, a *audiences) {
			made := a.made(100)
			clear(a.google.lists)
			a.google.finish("SUCCESS")
			same(t, &v1.ReadAdAudienceResponse{State: missing}, a.read(made.GetExternalId(), made.GetProgress()))
			assert.Equal(t, 1, a.google.count(removal))
		},
		"to a deletion, which is done": func(t *testing.T, a *audiences) {
			same(t, &v1.DeleteAdAudienceResponse{}, a.remove("1"))
			assert.Equal(t, []string{tokens, deletion}, a.google.calls)
		},
		"and so is one of an ID that Google never gave out": func(t *testing.T, a *audiences) {
			same(t, &v1.ReadAdAudienceResponse{State: missing}, a.read("no-id", ""))
			same(t, &v1.DeleteAdAudienceResponse{}, a.remove("no-id"))
			assert.Empty(t, a.google.calls)
			same(t, &v1.ReplaceAdAudienceResponse{ExternalId: "no-id", State: missing}, a.replace("no-id", crowd(0, 100)))
			assert.Equal(t, []string{tokens}, a.google.calls)
		},
	})
}

func TestAListIsDeleted(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		a.google.hold("7", storedList{name: "Another"})
		id := a.made(100).GetExternalId()
		same(t, &v1.DeleteAdAudienceResponse{}, a.remove(id))
		assert.Equal(t, []string{"7"}, slices.Collect(maps.Keys(a.google.lists)))
	})
}

func TestAListWithNothingUnderWayIsReadAsGoogleDescribesIt(t *testing.T) {
	sized := func(counts object) object { return object{"id": "1", "sizeInfo": counts} }
	for name, tc := range map[string]struct {
		described object
		want      v1.AdAudienceState
	}{
		"closed":                {object{"id": "1", "membershipStatus": "CLOSED"}, failed},
		"of no known size":      {object{"id": "1", "membershipStatus": "OPEN"}, ready},
		"of too few of Search":  {sized(object{"searchNetworkMembersCount": "99"}), small},
		"of too few of Display": {sized(object{"displayNetworkMembersCount": "99"}), small},
		"of too few of YouTube": {sized(object{"searchNetworkMembersCount": "0", "youtubeMembersCount": "99"}), small},
		"of too few of Gmail":   {sized(object{"gmailMembersCount": "1"}), small},
		"just enough":           {sized(object{"gmailMembersCount": "100"}), ready},
		"not counted yet":       {sized(object{"searchNetworkMembersCount": "0", "youtubeMembersCount": "0"}), ready},
		"large in one":          {sized(object{"searchNetworkMembersCount": "50", "youtubeMembersCount": "1000", "gmailMembersCount": "0"}), ready},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				a.google.described = jsontest.Of(tc.described)
				same(t, &v1.ReadAdAudienceResponse{State: tc.want}, a.read("1", ""))
			})
		})
	}
}

func TestTheCheckListsAUserList(t *testing.T) {
	for name, tc := range map[string]struct{ typed, saved string }{
		"a new account":      {"123-456-7890", ""},
		"the saved account":  {"123-456-7890", customer},
		"typed as digits":    {customer, customer},
		"typed with a space": {" 123-456-7890 ", customer},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				a.settings["customerId"] = tc.typed
				same(t, connected(available), a.check(tc.saved))
				assert.Equal(t, []string{tokens, find}, a.google.calls)
				assert.Equal(t, []url.Values{{"pageSize": {"1"}}}, a.google.searches)
			})
		})
	}
}

func TestARefusalIsNamedAndSaysNothingOfTheRequest(t *testing.T) {
	for name, tc := range map[string]struct {
		at      string
		refusal refused
		want    v1.IssueKind
		access  v1.CheckState
	}{
		"a key Google does not know": {tokens, refusal(400, ""), invalid, unavailable},
		"a token address closed":     {tokens, refusal(403, ""), denied, unavailable},
		"too many tokens":            {tokens, refusal(429, ""), throttled, unknown},
		"no token address":           {tokens, refusal(503, ""), down, unknown},
		"no token answer":            {tokens, refused{}, down, unknown},
		"a token that ended":         {find, refusal(401, ""), invalid, unavailable},
		"a request of no known kind": {find, refusal(400, ""), setup, unknown},
		"no access":                  {find, refusal(403, "PERMISSION_DENIED"), denied, unavailable},
		"no such account":            {find, refusal(404, "NOT_FOUND"), denied, unavailable},
		"a bare 404":                 {find, refusal(404, ""), rejected, unknown},
		"a conflict":                 {find, refusal(409, "ABORTED"), down, unknown},
		"throttled":                  {find, refusal(429, "RESOURCE_EXHAUSTED"), throttled, unknown},
		"down":                       {find, refusal(500, ""), down, unknown},
		"no answer":                  {find, refused{}, down, unknown},
		// Any 400 asks for a setup, so these reasons come with the status of another refusal.
		"the API not enabled":     {find, refusal(403, "SERVICE_DISABLED"), setup, unknown},
		"terms not signed":        {find, refusal(403, "TERMS_AND_CONDITIONS_NOT_SIGNED"), setup, unknown},
		"an account not eligible": {find, refusal(403, "ADVERTISER_NOT_ALLOWLISTED_FOR_UPLOADED_DATA"), setup, unknown},
		"a type not supported":    {find, refusal(403, "USER_LIST_TYPE_NOT_SUPPORTED_FOR_ACCOUNT"), setup, unknown},
		"a name already used":     {find, refusal(403, "DISPLAY_NAME_ALREADY_USED"), setup, unknown},
		// What is to be set up is not missing, wherever Google names it.
		"a setup beside a 404": {find, refused{404, "NOT_FOUND", "TERMS_AND_CONDITIONS_NOT_SIGNED"}, setup, unknown},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				made := a.made(100)
				id := made.GetExternalId()
				a.google.finish("SUCCESS")
				// at refuses the call that an operation makes, or the token of every one.
				at := func(call string) {
					if tc.at == tokens {
						call = tokens
					}
					a.google.refusals = map[string]refused{call: tc.refusal}
				}
				at(find)
				same(t, &v1.CheckConnectionResponse{Access: tc.access, Issue: issueOf(tc.want)}, a.check(""))

				replaced := &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: issueOf(tc.want)}
				reading := &v1.ReadAdAudienceResponse{Progress: made.GetProgress(), Issue: issueOf(tc.want)}
				removed := &v1.DeleteAdAudienceResponse{Issue: issueOf(tc.want)}
				if tc.at == find {
					reading.State = processing
				}
				if tc.refusal == refusal(404, "NOT_FOUND") {
					// A list that is gone is no refusal, and a request Google does not know has failed.
					replaced = &v1.ReplaceAdAudienceResponse{ExternalId: id, State: missing}
					reading = &v1.ReadAdAudienceResponse{State: failed}
					removed = &v1.DeleteAdAudienceResponse{}
				}
				at(ingest)
				same(t, replaced, a.replace(id, crowd(0, 100)))
				at(status)
				same(t, reading, a.read(id, made.GetProgress()))
				at(deletion)
				same(t, removed, a.remove(id))
			})
		})
	}
}

func TestAnAnswerThatCannotBeReadSaysNothingOfTheRequest(t *testing.T) {
	for name, body := range map[string]string{"no JSON": echo, "of no list": `{}`, "null": `null`} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				a.google.described = body
				same(t, &v1.ReadAdAudienceResponse{Issue: issueOf(down)}, a.read("1", ""))
			})
		})
	}
}

func TestACallPastItsDeadlineHasNoAnswer(t *testing.T) {
	eachOf(t, map[string]func(t *testing.T, a *audiences){
		"before it is made": func(t *testing.T, a *audiences) {
			ended, cancel := context.WithCancel(t.Context())
			cancel()
			_, err := a.executor.ReadAdAudience(ended, a.readRequest("1", ""))
			require.ErrorIs(t, err, context.Canceled)
			assert.Empty(t, a.google.calls)
		},
		"while Google is asked": func(t *testing.T, a *audiences) {
			ctx, cancel := context.WithCancel(t.Context())
			a.google.before, a.google.hang = func(string) { cancel() }, tokens
			_, err := a.executor.ReadAdAudience(ctx, a.readRequest("1", ""))
			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, []string{tokens}, a.google.calls)
		},
	})
}

// reachesNothing wants every operation to refuse the settings without a request, a check of the account checked too.
func (a *audiences) reachesNothing(checked string) {
	a.t.Helper()
	refusal := issueOf(invalid)
	same(a.t, &v1.CheckConnectionResponse{Access: unavailable, Issue: refusal}, a.check(checked))
	same(a.t, &v1.ReplaceAdAudienceResponse{ExternalId: "1", Issue: refusal}, a.replace("1", crowd(0, 100)))
	same(a.t, &v1.ReadAdAudienceResponse{Progress: "kept", Issue: refusal}, a.read("1", "kept"))
	same(a.t, &v1.DeleteAdAudienceResponse{Issue: refusal}, a.remove("1"))
	same(a.t, &v1.ReadAdSpendResponse{Issue: refusal}, a.spend("2026-11-02", "2026-11-03", nil))
	assert.Empty(a.t, a.google.calls)
	assert.Empty(a.t, a.google.ads.queries)
}

func TestSettingsThatCannotBeReadReachNothing(t *testing.T) {
	for name, change := range map[string]map[string]string{
		"no JSON":           {"serviceAccountKey": "key"},
		"a user's key":      {"serviceAccountKey": keyFile(object{"type": "authorized_user"})},
		"no address":        {"serviceAccountKey": keyFile(object{"client_email": ""})},
		"no key ID":         {"serviceAccountKey": keyFile(object{"private_key_id": ""})},
		"no private key":    {"serviceAccountKey": keyFile(object{"private_key": "PRIVATE"})},
		"no key":            {"serviceAccountKey": ""},
		"a short ID":        {"customerId": "123"},
		"an ID with a path": {"customerId": "1234567890/x"},
		"a manager of none": {"managerId": "manager"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				maps.Copy(a.settings, change)
				// Only a check may name no saved account. Beside one, an ID that is none is that of another.
				a.reachesNothing("")
			})
		})
	}
}

func TestSettingsOfAnotherAccountThanTheSavedOneReachNothing(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		a.saved = "1111111111"
		a.reachesNothing(a.saved)
	})
}

func TestAListThatBreaksOffChangesNothing(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		broken := errors.New("the list broke off")
		_, err := a.executor.ReplaceAdAudience(t.Context(), a.target(""), func(yield func(*v1.AdAudienceMember, error) bool) {
			if yield(&v1.AdAudienceMember{Email: "ann@example.com"}, nil) {
				yield(nil, broken)
			}
		})
		require.ErrorIs(t, err, broken)
		assert.Empty(t, a.google.calls)
	})
}

func TestAListLongerThanTheProgressHoldsIsUnsupported(t *testing.T) {
	for name, tc := range map[string]struct {
		count int
		want  v1.IssueKind
		calls []string
	}{
		"the longest": {1_000_000, down, []string{tokens, find, create, ingest, deletion}},
		"one more":    {1_000_001, unsupported, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				// It is enough to see the first request of a list that is taken.
				a.google.refusals[ingest] = refusal(http.StatusInternalServerError, "")
				response, err := a.executor.ReplaceAdAudience(t.Context(), a.target(""), func(yield func(*v1.AdAudienceMember, error) bool) {
					member := &v1.AdAudienceMember{Phone: "+14155550100"}
					for range tc.count {
						if !yield(member, nil) {
							return
						}
					}
				})
				require.NoError(t, err)
				same(t, &v1.ReplaceAdAudienceResponse{Issue: issueOf(tc.want)}, response)
				assert.Equal(t, tc.calls, a.google.calls)
			})
		})
	}
}

func TestTheSavedSettingsAreRead(t *testing.T) {
	g := newGoogle(t)
	g.login, g.ads.login, g.keyID = "accountTypes/GOOGLE_ADS/accounts/"+manager, manager, "example-key-id"
	integrationstest.SettingsVersions(t, registryOf(t, g), googleads.ID, func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
		t.Helper()
		// The saved key is no key, since none is committed.
		_, private := privateKey()
		settings := maps.Clone(example.Account)
		settings["serviceAccountKey"] = jsontest.Edit(t, settings["serviceAccountKey"], jsontest.Replace("/private_key", private))
		a := &audiences{t: t, executor: executor, google: g, settings: settings, version: version, saved: customer}
		same(t, connected(available), a.check(""))
		g.ingests = nil
		a.made(100)
		require.Len(t, g.ingests, 1)
		assert.Equal(t, object{"adUserData": "CONSENT_GRANTED", "adPersonalization": "CONSENT_GRANTED"}, g.ingests[0]["consent"])
	})
}

func TestTheRequestsOfAListAreAsLargeAsEachOther(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		id := a.made(20_001).GetExternalId()
		assert.Equal(t, []int{6667, 6667, 6667}, a.google.sizes())
		a.holds(id, crowd(0, 20_001)...)
	})
}

func TestAFailureForWantOfConsentNamesTheSetup(t *testing.T) {
	for reason, want := range map[string]*v1.Issue{
		"PROCESSING_ERROR_REASON_NO_CONSENT": issueOf(setup), "PROCESSING_ERROR_REASON_DENIED_CONSENT": issueOf(setup),
		"PROCESSING_ERROR_REASON_INVALID_EMAIL": nil,
	} {
		t.Run(reason, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				made := a.made(100)
				a.google.reason = reason
				a.google.finish("FAILED")
				same(t, &v1.ReadAdAudienceResponse{State: failed, Issue: want}, a.read(made.GetExternalId(), made.GetProgress()))
				assert.Empty(t, a.google.removals)
			})
		})
	}
}

func TestTheTimeOfARemovalIsGooglesLessAMinute(t *testing.T) {
	for name, offset := range map[string]time.Duration{"a clock an hour ahead of Google's": -time.Hour, "a clock an hour behind it": time.Hour} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				a.google.offset = offset
				made := a.made(100)
				id := made.GetExternalId()
				same(t, &v1.ReadAdAudienceResponse{State: ready}, a.settle(id, made.GetProgress()))
				a.holds(id, crowd(0, 100)...)
				require.Len(t, a.google.removals, 1)
				asOf, _ := a.google.removals[0]["removeAsOfTime"].(string)
				since, err := time.Parse(time.RFC3339Nano, asOf)
				require.NoError(t, err)
				age := a.google.now().Sub(since)
				assert.GreaterOrEqual(t, age, time.Minute)
				assert.LessOrEqual(t, age, 2*time.Minute)
			})
		})
	}
}

func TestATimeOfARemovalThatGoogleRefusesPasses(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		made := a.made(100)
		a.google.finish("SUCCESS")
		a.google.refusals[removal] = refusal(http.StatusBadRequest, "INVALID_REMOVE_AS_OF_TIME")
		reading := a.read(made.GetExternalId(), made.GetProgress())
		same(t, issueOf(down), reading.GetIssue())
		assert.Equal(t, processing, reading.GetState())
		clear(a.google.refusals)
		same(t, &v1.ReadAdAudienceResponse{State: ready}, a.settle(made.GetExternalId(), reading.GetProgress()))
	})
}

func TestAReplacementWithoutGooglesTimeSendsNothing(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		a.google.undated = true
		same(t, &v1.ReplaceAdAudienceResponse{Issue: issueOf(down)}, a.replace("", crowd(0, 100)))
		assert.Equal(t, []string{tokens}, a.google.calls)
		same(t, connected(available), a.check(""))
	})
}

func TestAListInUseIsEmptiedAndReadTooSmall(t *testing.T) {
	// inUse is a list of 100 people that cannot be deleted.
	inUse := func(a *audiences) string {
		a.google.offset = -time.Hour
		id := a.made(100).GetExternalId()
		a.google.age()
		a.google.refusals[deletion] = refusal(http.StatusBadRequest, "FAILED_PRECONDITION")
		return id
	}
	emptied := func(external func(id string) string) func(t *testing.T, a *audiences) {
		return func(t *testing.T, a *audiences) {
			id := inUse(a)
			kept := a.replace(external(id), crowd(0, 10))
			same(t, issueOf(setup), kept.GetIssue())
			assert.Equal(t, processing, kept.GetState())
			assert.Equal(t, id, kept.GetExternalId())
			assert.Zero(t, kept.GetMembersSent())
			require.NotEmpty(t, kept.GetProgress())
			a.holds(id)
			waiting := &v1.ReadAdAudienceResponse{State: processing, Progress: kept.GetProgress(), Issue: issueOf(setup)}
			same(t, waiting, a.read(id, kept.GetProgress()))
			for state, want := range map[string]v1.AdAudienceState{"SUCCESS": small, "FAILED": failed, "PARTIAL_SUCCESS": failed} {
				a.google.finish(state)
				same(t, &v1.ReadAdAudienceResponse{State: want, Issue: issueOf(setup)}, a.read(id, kept.GetProgress()))
			}
		}
	}
	eachOf(t, map[string]func(t *testing.T, a *audiences){
		"by its ID":         emptied(func(id string) string { return id }),
		"found by its name": emptied(func(string) string { return "" }),
		"unless its removal is refused too": func(t *testing.T, a *audiences) {
			id := inUse(a)
			a.google.refusals[removal] = refusal(http.StatusTooManyRequests, "")
			same(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: issueOf(setup)}, a.replace("", crowd(0, 10)))
			a.holds(id, crowd(0, 100)...)
		},
		"unless it is gone by then": func(t *testing.T, a *audiences) {
			id := inUse(a)
			a.google.refusals[removal] = refusal(http.StatusNotFound, "NOT_FOUND")
			same(t, &v1.ReplaceAdAudienceResponse{State: small}, a.replace(id, crowd(0, 10)))
			assert.Equal(t, 1, a.google.count(removal))
		},
		"and not for another refusal of its deletion": func(t *testing.T, a *audiences) {
			id := inUse(a)
			a.google.refusals[deletion] = refusal(http.StatusInternalServerError, "")
			same(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: issueOf(down)}, a.replace("", crowd(0, 10)))
			assert.Zero(t, a.google.count(removal))
		},
	})
}

func TestAFinishedReplacementReadsTheList(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(g *google, id string)
		want   v1.AdAudienceState
		issue  *v1.Issue
		under  bool
	}{
		"deleted":   {func(g *google, id string) { delete(g.lists, id) }, missing, nil, false},
		"not read":  {func(g *google, _ string) { g.refusals[get] = refusal(http.StatusInternalServerError, "") }, processing, issueOf(down), true},
		"closed":    {func(g *google, _ string) { g.described = `{"id":"1","membershipStatus":"CLOSED"}` }, failed, nil, false},
		"untouched": {func(*google, string) {}, ready, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				made := a.made(100)
				id := made.GetExternalId()
				a.google.finish("SUCCESS")
				removing := a.read(id, made.GetProgress())
				require.NotEmpty(t, removing.GetProgress())
				a.google.finish("SUCCESS")
				tc.change(a.google, id)
				want := &v1.ReadAdAudienceResponse{State: tc.want, Issue: tc.issue}
				if tc.under {
					want.Progress = removing.GetProgress()
				}
				same(t, want, a.read(id, removing.GetProgress()))
				assert.Equal(t, 1, a.google.count(get))
			})
		})
	}
}

func TestAForbiddenListIsGoneOnlyWhenTheListingLacksIt(t *testing.T) {
	type answer struct {
		issue v1.IssueKind
		state v1.AdAudienceState
	}
	for call, tc := range map[string]struct {
		run          func(a *audiences, id, progress string) answer
		denied, gone answer
	}{
		get: {func(a *audiences, id, _ string) answer {
			reading := a.read(id, "")
			return answer{reading.GetIssue().GetKind(), reading.GetState()}
		}, answer{denied, noState}, answer{unspecified, missing}},
		ingest: {func(a *audiences, id, _ string) answer {
			replaced := a.replace(id, crowd(0, 100))
			return answer{replaced.GetIssue().GetKind(), replaced.GetState()}
		}, answer{denied, noState}, answer{unspecified, missing}},
		deletion: {func(a *audiences, id, _ string) answer {
			return answer{issue: a.remove(id).GetIssue().GetKind()}
		}, answer{issue: denied}, answer{}},
		removal: {func(a *audiences, id, progress string) answer {
			reading := a.read(id, progress)
			return answer{reading.GetIssue().GetKind(), reading.GetState()}
		}, answer{denied, processing}, answer{unspecified, missing}},
	} {
		// forbidden makes the call, which Google forbids after it ran meanwhile.
		forbidden := func(t *testing.T, a *audiences, meanwhile func(id string)) answer {
			a.google.page = 1
			a.google.hold("0", storedList{name: "Another"})
			made := a.made(100)
			id := made.GetExternalId()
			a.google.finish("SUCCESS")
			a.google.refusals[call], a.google.calls = refusal(http.StatusForbidden, "PERMISSION_DENIED"), nil
			a.google.before = func(made string) {
				if made == call {
					meanwhile(id)
				}
			}
			answered := tc.run(a, id, made.GetProgress())
			assert.Equal(t, 1, a.google.count(call))
			return answered
		}
		t.Run(call, func(t *testing.T) {
			eachOf(t, map[string]func(t *testing.T, a *audiences){
				"listed": func(t *testing.T, a *audiences) {
					assert.Equal(t, tc.denied, forbidden(t, a, func(string) {}))
					// It is on the second page.
					assert.Equal(t, 2, a.google.count(find))
				},
				"not listed": func(t *testing.T, a *audiences) {
					assert.Equal(t, tc.gone, forbidden(t, a, func(id string) { delete(a.google.lists, id) }))
					assert.Equal(t, 1, a.google.count(find))
				},
				"not listed for a failure": func(t *testing.T, a *audiences) {
					assert.Equal(t, tc.denied, forbidden(t, a, func(id string) {
						delete(a.google.lists, id)
						a.google.refusals[find] = refusal(http.StatusInternalServerError, "")
					}))
					assert.Equal(t, 1, a.google.count(find))
				},
			})
		})
	}
}

func TestOnlyAListOfThisNameThatCanBeChangedIsTakenUp(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		a.google.unfiltered, a.google.page = true, 1
		a.google.hold("100", storedList{name: audienceName + " other"})
		a.google.hold("200", storedList{name: audienceName, readOnly: true})
		a.google.hold("300", storedList{name: audienceName})
		assert.Equal(t, "300", a.made(100).GetExternalId())
		assert.Zero(t, a.google.count(create))
		// The ID of one found by its name is answered when its ingest fails.
		a.google.refusals[ingest] = refusal(http.StatusInternalServerError, "")
		same(t, &v1.ReplaceAdAudienceResponse{ExternalId: "300", Issue: issueOf(down)}, a.replace("", crowd(0, 100)))
		assert.Contains(t, a.google.lists, "300")
	})
}

func TestAListingOrAListIDThatCannotBeReadMakesNothing(t *testing.T) {
	// One digit more than an ID has.
	const long = "123456789012345678901"
	for name, tc := range map[string]struct {
		change func(g *google)
		calls  []string
	}{
		"a listing without an end": {func(g *google) { g.endless = true }, append([]string{tokens}, slices.Repeat([]string{find}, 100)...)},
		"a listed ID that is none": {func(g *google) { g.hold(long, storedList{name: audienceName}) }, []string{tokens, find}},
		"a new ID that is none":    {func(g *google) { g.newID = long }, []string{tokens, find, create}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				tc.change(a.google)
				_, err := a.executor.ReplaceAdAudience(t.Context(), a.target(""), listOf(crowd(0, 100)))
				// The executor keeps the adapter's own error to itself.
				require.ErrorContains(t, err, "failed")
				assert.Equal(t, tc.calls, a.google.calls)
			})
		})
	}
}

// Embedded only: a remote caller has its answer before the list is deleted.
func TestAListIsDiscardedPastTheDeadlineOfItsRequest(t *testing.T) {
	a := embedded(t)
	ctx, cancel := context.WithCancel(t.Context())
	a.google.before = func(call string) {
		if call == ingest {
			cancel()
		}
	}
	_, err := a.executor.ReplaceAdAudience(ctx, a.target(""), listOf(crowd(0, 100)))
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []string{tokens, find, create, ingest, deletion}, a.google.calls)
	assert.Empty(t, a.google.lists)
}

func TestARequestIDThatDoesNotFitTheProgressIsRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		id    string
		taken bool
	}{
		"the longest": {strings.Repeat("a", 512), true}, "too long": {strings.Repeat("a", 513), false},
		"with a space": {"a b", false}, "one JSON escapes": {"<a>", false}, "none": {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				a.google.request = func(int) string { return tc.id }
				if tc.taken {
					assert.Equal(t, []string{tc.id}, progressOf(t, a.made(100).GetProgress()).Requests)
					assert.Len(t, a.google.lists, 1)
					return
				}
				_, err := a.executor.ReplaceAdAudience(t.Context(), a.target(""), listOf(crowd(0, 100)))
				require.ErrorContains(t, err, "failed")
				assert.Equal(t, []string{tokens, find, create, ingest, deletion}, a.google.calls)
				assert.Empty(t, a.google.lists)
			})
		})
	}
}

func TestARequestOrListThatGoogleNamesAsGoneIsOne(t *testing.T) {
	eachOf(t, map[string]func(t *testing.T, a *audiences){
		"a request too old": func(t *testing.T, a *audiences) {
			made := a.made(100)
			a.google.refusals[status] = refusal(http.StatusBadRequest, "REQUEST_TOO_OLD")
			same(t, &v1.ReadAdAudienceResponse{State: failed}, a.read(made.GetExternalId(), made.GetProgress()))
		},
		"a bare 404 of a request": func(t *testing.T, a *audiences) {
			made := a.made(100)
			a.google.refusals[status] = refusal(http.StatusNotFound, "")
			same(t, &v1.ReadAdAudienceResponse{State: processing, Progress: made.GetProgress(), Issue: issueOf(rejected)},
				a.read(made.GetExternalId(), made.GetProgress()))
		},
		"a bare 404 of a list": func(t *testing.T, a *audiences) {
			a.google.refusals[get] = refusal(http.StatusNotFound, "")
			same(t, &v1.ReadAdAudienceResponse{Issue: issueOf(rejected)}, a.read("1", ""))
		},
		"an invalid list ID": func(t *testing.T, a *audiences) {
			a.google.refusals[get] = refusal(http.StatusBadRequest, "INVALID_USER_LIST_ID")
			same(t, &v1.ReadAdAudienceResponse{State: missing}, a.read("1", ""))
		},
	})
}

// Embedded only: synctest's clock does not run while a gRPC connection waits.
func TestAReadingStartsNoQuestionAfterItsBudget(t *testing.T) {
	privateKey()
	synctest.Test(t, func(t *testing.T) {
		a := embedded(t)
		a.google.before = func(call string) {
			if call == status {
				time.Sleep(4 * time.Second)
			}
		}
		requests := []string{}
		for i := range 20 {
			requests = append(requests, strconv.Itoa(i))
			a.google.requests[requests[i]] = "SUCCESS"
		}
		under := progress{Version: 1, List: "1", Since: time.Now().Add(-time.Hour).UTC(), Step: 1, Requests: requests}
		reading := a.read("1", jsontest.Of(under))
		require.Nil(t, reading.GetIssue())
		assert.Equal(t, processing, reading.GetState())
		assert.Equal(t, 4, a.google.count(status))
		under.Requests = requests[4:]
		assert.Equal(t, under, progressOf(t, reading.GetProgress()))
	})
}
