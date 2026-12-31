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
	"github.com/getsphericon/integrations/providers/googleads"
	"github.com/golang-jwt/jwt/v5"
)

const (
	ready      = v1.AdAudienceState_AD_AUDIENCE_STATE_READY
	processing = v1.AdAudienceState_AD_AUDIENCE_STATE_PROCESSING
	small      = v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL
	failed     = v1.AdAudienceState_AD_AUDIENCE_STATE_FAILED
	missing    = v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING
	noState    = v1.AdAudienceState_AD_AUDIENCE_STATE_UNSPECIFIED

	unspecified = v1.IssueKind_ISSUE_KIND_UNSPECIFIED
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

func keyFile(changes map[string]any) string {
	_, private := privateKey()
	file := map[string]any{
		"type": "service_account", "client_email": email, "private_key": private, "private_key_id": "key-one",
		"token_uri": "https://attacker.example.com/token",
	}
	maps.Copy(file, changes)
	body, _ := json.Marshal(file)
	return string(body)
}

func settings() map[string]string {
	return map[string]string{"customerId": "123-456-7890", "serviceAccountKey": keyFile(nil)}
}

type storedList struct {
	name     string
	readOnly bool
	// members are when each was last added, by their identifiers.
	members map[string]time.Time
	fields  map[string]any
}

type refused struct {
	status int
	reason string
}

// google is the token address and the part of the Data Manager API the adapter calls. It takes a change of
// members at once and says of its request what the test set.
type google struct {
	t *testing.T
	// offset is how far Google's clock is from the one of this machine, and undated leaves it unsaid.
	offset  time.Duration
	undated bool
	// page is the most lists of one page, and unfiltered answers lists whatever the filter says.
	page       int
	unfiltered bool
	// request names the requests, and consent is the reason their errors give.
	request func(int) string
	reason  string
	// before runs when a call comes in.
	before func(call string)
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
	ingests  []map[string]any
	removals []map[string]any
	login    string
	// ads is the Google Ads API, and scope is what the last token was asked for.
	ads adsAPI
	// scope is what the token of the operation under way has to be asked for.
	scope string
}

func (g *google) RoundTrip(req *http.Request) (*http.Response, error) {
	answer := func(status int, body any) (*http.Response, error) {
		encoded, _ := json.Marshal(body)
		header := http.Header{"Location": {"https://elsewhere.example.com/"}}
		if !g.undated {
			header.Set("Date", g.now().UTC().Format(http.TimeFormat))
		}
		return &http.Response{
			StatusCode: status, Header: header,
			Body: io.NopCloser(strings.NewReader(string(encoded))), Request: req,
		}, nil
	}
	if req.URL.Scheme == "https" && req.URL.Host == "googleads.googleapis.com" {
		return g.report(req)
	}
	var call string
	switch path := req.URL.Path; {
	case req.URL.String() == "https://oauth2.googleapis.com/token":
		call = tokens
	case req.URL.Scheme != "https" || req.URL.Host != "datamanager.googleapis.com":
		g.t.Errorf("a request to %s", req.URL)
		return answer(http.StatusTeapot, nil)
	case path == lists:
		call = req.Method + " userLists"
	case strings.HasPrefix(path, lists+"/"):
		call = req.Method + " userLists/N"
	case path == "/v1/requestStatus:retrieve":
		call = status
	default:
		call = req.Method + " " + strings.TrimPrefix(path, "/v1/audienceMembers:")
	}
	g.calls = append(g.calls, call)
	if g.before != nil {
		g.before(call)
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if call != tokens {
		if req.Header.Get("Authorization") != "Bearer example-token" {
			g.t.Errorf("%s is sent with %q", call, req.Header.Get("Authorization"))
		}
		if strings.HasPrefix(call, req.Method+" userLists") && req.Header.Get("Login-Account") != g.login {
			g.t.Errorf("%s logs in as %q", call, req.Header.Get("Login-Account"))
		}
	}
	if refusal, ok := g.refusals[call]; ok && g.after[call] == 0 {
		if refusal.status == 0 {
			return nil, errors.New("connection reset " + echo)
		}
		return answer(refusal.status, map[string]any{"error": map[string]any{
			"code": refusal.status, "message": echo, "details": []any{map[string]any{"reason": refusal.reason}},
		}})
	} else if ok {
		g.after[call]--
	}
	code, body := g.answer(call, req)
	if g.lost[call] {
		return nil, errors.New("connection reset")
	}
	return answer(code, body)
}

func (g *google) now() time.Time { return time.Now().Add(g.offset) }

// notFound is how Google says that something is gone.
func notFound() (int, any) {
	return http.StatusNotFound, map[string]any{"error": map[string]any{"status": "NOT_FOUND"}}
}

func (g *google) answer(call string, req *http.Request) (int, any) {
	id := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
	switch call {
	case tokens:
		g.statement(req)
		return http.StatusOK, map[string]any{"access_token": "example-token", "expires_in": 3599}
	case find:
		var found []any
		for _, id := range slices.Sorted(maps.Keys(g.lists)) {
			filter := req.URL.Query().Get("filter")
			if g.unfiltered || filter == "" || filter == `display_name = "`+strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(g.lists[id].name)+`"` {
				found = append(found, g.describe(id))
			}
		}
		from, _ := strconv.Atoi(req.URL.Query().Get("pageToken"))
		page := map[string]any{"userLists": found[min(from, len(found)):]}
		if g.page != 0 && len(found) > from+g.page {
			page["userLists"], page["nextPageToken"] = found[from:from+g.page], strconv.Itoa(from+g.page)
		}
		return http.StatusOK, page
	case create:
		fields := g.decode(req)
		name, _ := fields["displayName"].(string)
		for _, list := range g.lists {
			if list.name == name {
				return http.StatusBadRequest, map[string]any{"error": map[string]any{"details": []any{
					map[string]any{"fieldViolations": []any{map[string]any{"reason": "DISPLAY_NAME_ALREADY_USED"}}},
				}}}
			}
		}
		g.made++
		id := strconv.Itoa(g.made)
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
		return http.StatusOK, map[string]any{}
	case status:
		state, ok := g.requests[req.URL.Query().Get("requestId")]
		if !ok {
			return notFound()
		}
		destination := map[string]any{"requestStatus": state}
		if g.reason != "" {
			destination["errorInfo"] = map[string]any{"errorCounts": []any{map[string]any{"recordCount": "3", "reason": g.reason}}}
		}
		return http.StatusOK, map[string]any{"requestStatusPerDestination": []any{destination}}
	case ingest, removal:
		body := g.decode(req)
		to, _ := body["destinations"].([]any)
		list := g.lists[to[0].(map[string]any)["productDestinationId"].(string)]
		if list == nil {
			return notFound()
		}
		if call == ingest {
			g.ingests = append(g.ingests, body)
			for _, sent := range body["audienceMembers"].([]any) {
				identifiers, _ := json.Marshal(sent.(map[string]any)["compositeData"])
				list.members[string(identifiers)] = g.now()
			}
		} else {
			g.removals = append(g.removals, body)
			before, err := time.Parse(time.RFC3339Nano, body["removeAsOfTime"].(string))
			if err != nil || before.After(g.now()) || before.Location() != time.UTC {
				g.t.Errorf("removes as of %v", body["removeAsOfTime"])
			}
			maps.DeleteFunc(list.members, func(_ string, added time.Time) bool { return added.Before(before) })
		}
		g.made++
		request := "request-" + strconv.Itoa(g.made)
		if g.request != nil {
			request = g.request(g.made)
		}
		g.requests[request] = g.fresh
		return http.StatusOK, map[string]any{"requestId": request}
	}
	g.t.Errorf("an unknown request: %s %s", req.Method, req.URL.Path)
	return http.StatusTeapot, nil
}

func (g *google) statement(req *http.Request) {
	if err := req.ParseForm(); err != nil || req.PostForm.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
		g.t.Errorf("asks for a token with %v", req.PostForm)
	}
	key, _ := privateKey()
	claims := jwt.MapClaims{}
	token, err := jwt.ParseWithClaims(req.PostForm.Get("assertion"), claims, func(*jwt.Token) (any, error) { return &key.PublicKey, nil },
		jwt.WithValidMethods([]string{"RS256"}), jwt.WithAudience("https://oauth2.googleapis.com/token"), jwt.WithIssuer(email),
		jwt.WithExpirationRequired())
	if err != nil || token.Header["kid"] != "key-one" || claims["scope"] != g.scope {
		g.t.Errorf("a statement %v %v", claims, err)
	}
}

func (g *google) decode(req *http.Request) map[string]any {
	var body map[string]any
	if req.Header.Get("Content-Type") != "application/json" || json.NewDecoder(req.Body).Decode(&body) != nil {
		g.t.Errorf("a body that cannot be read: %s", req.Header.Get("Content-Type"))
	}
	return body
}

func (g *google) describe(id string) map[string]any {
	return map[string]any{"id": id, "displayName": g.lists[id].name, "readOnly": g.lists[id].readOnly, "membershipStatus": "OPEN"}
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
	for _, list := range g.lists {
		for identifiers, added := range list.members {
			list.members[identifiers] = added.Add(-time.Hour)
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

func newGoogle(t *testing.T) *google {
	return &google{
		t: t, lists: map[string]*storedList{}, requests: map[string]string{}, fresh: "PROCESSING",
		refusals: map[string]refused{}, after: map[string]int{}, lost: map[string]bool{}, scope: audienceScope,
	}
}

// audiences is an executor over a stand-in, with what the settings of its account are.
type audiences struct {
	t        *testing.T
	executor integrations.Executor
	google   *google
	settings map[string]string
}

func each(t *testing.T, run func(t *testing.T, a *audiences)) {
	t.Helper()
	for _, remote := range []bool{false, true} {
		t.Run(map[bool]string{false: "embedded", true: "grpc"}[remote], func(t *testing.T) {
			g := newGoogle(t)
			registry := executor.NewRegistry()
			if err := registry.Register(googleads.New(&http.Client{Transport: g})); err != nil {
				t.Fatal(err)
			}
			var executor integrations.Executor = registry
			if remote {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, &audiences{t: t, executor: executor, google: g, settings: settings()})
		})
	}
}

func crowd(from, count int) []*v1.AdAudienceMember {
	members := make([]*v1.AdAudienceMember, count)
	for i := range members {
		members[i] = &v1.AdAudienceMember{Email: fmt.Sprintf("person-%d@example.com", from+i)}
	}
	return members
}

func list(members []*v1.AdAudienceMember) integrations.AdAudienceList {
	return func(yield func(*v1.AdAudienceMember, error) bool) {
		for _, member := range members {
			if !yield(member, nil) {
				return
			}
		}
	}
}

func (a *audiences) target(external string) *v1.AdAudienceTarget {
	return &v1.AdAudienceTarget{
		Account:    &v1.Account{ProviderId: googleads.ID, SettingsVersion: googleads.SettingsVersion, Id: customer, Access: integrations.ByCredentials(a.settings)},
		ExternalId: external, Name: audienceName,
	}
}

func (a *audiences) replace(external string, members []*v1.AdAudienceMember) *v1.ReplaceAdAudienceResponse {
	a.t.Helper()
	response, err := a.executor.ReplaceAdAudience(a.t.Context(), a.target(external), list(members))
	if err != nil {
		a.t.Fatal(err)
	}
	return response
}

func (a *audiences) read(external, progress string) *v1.ReadAdAudienceResponse {
	a.t.Helper()
	response, err := a.executor.ReadAdAudience(a.t.Context(), &v1.ReadAdAudienceRequest{
		Account:    &v1.Account{ProviderId: googleads.ID, SettingsVersion: googleads.SettingsVersion, Id: customer, Access: integrations.ByCredentials(a.settings)},
		ExternalId: external, Name: audienceName, Progress: progress,
	})
	if err != nil {
		a.t.Fatal(err)
	}
	return response
}

func (a *audiences) remove(external string) v1.IssueKind {
	a.t.Helper()
	response, err := a.executor.DeleteAdAudience(a.t.Context(), &v1.DeleteAdAudienceRequest{
		Account:    &v1.Account{ProviderId: googleads.ID, SettingsVersion: googleads.SettingsVersion, Id: customer, Access: integrations.ByCredentials(a.settings)},
		ExternalId: external, Name: audienceName,
	})
	if err != nil {
		a.t.Fatal(err)
	}
	return response.GetIssue().GetKind()
}

func (a *audiences) check(account string) *v1.CheckConnectionResponse {
	a.t.Helper()
	defer a.google.asks(checkScope)()
	response, err := a.executor.CheckConnection(a.t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: googleads.ID, SettingsVersion: googleads.SettingsVersion, Id: account, Access: integrations.ByCredentials(a.settings)},
	})
	if err != nil {
		a.t.Fatal(err)
	}
	return response
}

func (a *audiences) made(count int) *v1.ReplaceAdAudienceResponse {
	a.t.Helper()
	response := a.replace("", crowd(0, count))
	if response.GetState() != processing || response.GetIssue().GetKind() != unspecified || response.GetExternalId() == "" || response.GetProgress() == "" {
		a.t.Fatalf("made %v", response)
	}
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
	a.t.Fatal("a replacement does not end")
	return nil
}

func hashed(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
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
		if response.GetMembersSent() != 104 || response.GetState() != processing {
			t.Fatalf("made %v", response)
		}
		held := a.google.lists[response.GetExternalId()]
		if held.name != audienceName || held.fields["membershipDuration"] != "46656000s" {
			t.Errorf("made %v", held.fields)
		}
		if got, _ := json.Marshal(held.fields["ingestedUserListInfo"]); string(got) !=
			`{"contactIdInfo":{"dataSourceType":"DATA_SOURCE_TYPE_FIRST_PARTY"},"uploadKeyTypes":["CONTACT_ID"]}` {
			t.Errorf("made a list of %s", got)
		}
		sent := a.google.ingests[0]
		if got, _ := json.Marshal(sent["destinations"]); string(got) !=
			`[{"operatingAccount":{"accountId":"1234567890","accountType":"GOOGLE_ADS"},"productDestinationId":"`+response.GetExternalId()+`"}]` {
			t.Errorf("sent to %s", got)
		}
		if got, _ := json.Marshal(sent["termsOfService"]); string(got) != `{"customerMatchTermsOfServiceStatus":"ACCEPTED"}` || sent["encoding"] != "HEX" {
			t.Errorf("sent %s as %v", got, sent["encoding"])
		}
		if _, stated := sent["consent"]; stated {
			t.Error("states a consent nobody stated")
		}
		got, _ := json.Marshal(sent["audienceMembers"].([]any)[100:])
		want := fmt.Sprintf(`[{"compositeData":{"userData":{"userIdentifiers":[{"emailAddress":%q},{"phoneNumber":%q}]}}},`+
			`{"compositeData":{"userData":{"userIdentifiers":[{"emailAddress":%q}]}}},`+
			`{"compositeData":{"userData":{"userIdentifiers":[{"emailAddress":%q}]}}},`+
			`{"compositeData":{"userData":{"userIdentifiers":[{"phoneNumber":%q}]}}}]`,
			hashed("annlee@gmail.com"), hashed("+14155550100"), hashed("bob@googlemail.com"), hashed("cy.d+x@example.com"), hashed("+14155550101"))
		if string(got) != want {
			t.Errorf("sent\n%s\nwant\n%s", got, want)
		}
		for _, secret := range []string{"example.com", "+1415", "PRIVATE"} {
			if strings.Contains(response.GetProgress(), secret) {
				t.Errorf("the progress holds %q", secret)
			}
		}
	})
}

func TestConsentAndAManagerAccountAreSentWhenTheSettingsNameThem(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		a.settings["euConsent"], a.settings["managerId"] = "granted", "987-654-3210"
		a.google.login = "accountTypes/GOOGLE_ADS/accounts/" + manager
		a.made(100)
		sent := a.google.ingests[0]
		if got, _ := json.Marshal(sent["consent"]); string(got) != `{"adPersonalization":"CONSENT_GRANTED","adUserData":"CONSENT_GRANTED"}` {
			t.Errorf("states %s", got)
		}
		if got, _ := json.Marshal(sent["destinations"].([]any)[0].(map[string]any)["loginAccount"]); string(got) != `{"accountId":"9876543210","accountType":"GOOGLE_ADS"}` {
			t.Errorf("logs in as %s", got)
		}
		a.settings["euConsent"] = "notStated"
		a.made(100)
		if _, stated := a.google.ingests[1]["consent"]; stated {
			t.Error("states a consent nobody stated")
		}
	})
}

func TestAReplacementRemovesThoseWhoLeftInTwoSteps(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		first := a.made(25_000)
		id := first.GetExternalId()
		if len(a.google.ingests) != 3 || len(a.google.ingests[2]["audienceMembers"].([]any)) != 8333 {
			t.Fatalf("%d requests", len(a.google.ingests))
		}
		if reading := a.settle(id, first.GetProgress()); reading.GetState() != ready || len(a.google.lists[id].members) != 25_000 {
			t.Fatalf("reads %v", reading)
		}
		a.google.age()

		second := a.replace(id, crowd(24_900, 200))
		if second.GetState() != processing || second.GetMembersSent() != 200 || second.GetExternalId() != id {
			t.Fatalf("replaced %v", second)
		}
		removals := len(a.google.removals)
		waiting := a.read(id, second.GetProgress())
		if waiting.GetState() != processing || waiting.GetProgress() != second.GetProgress() || len(a.google.removals) != removals {
			t.Fatalf("reads %v while Google takes the list in", waiting)
		}
		a.google.finish("SUCCESS")
		removing := a.read(id, waiting.GetProgress())
		if removing.GetState() != processing || removing.GetProgress() == "" || len(a.google.removals) != removals+1 || len(a.google.lists[id].members) != 200 {
			t.Fatalf("reads %v and holds %d", removing, len(a.google.lists[id].members))
		}
		still := a.read(id, removing.GetProgress())
		if still.GetState() != processing || still.GetProgress() != removing.GetProgress() {
			t.Fatalf("reads %v while Google removes", still)
		}
		a.google.finish("SUCCESS")
		if done := a.read(id, still.GetProgress()); done.GetState() != ready || done.GetProgress() != "" {
			t.Fatalf("reads %v", done)
		}
		if reading := a.read(id, ""); reading.GetState() != ready {
			t.Errorf("reads %v with nothing under way", reading)
		}
	})
}

func TestAReadingAsksAboutSoManyRequestsAndCarriesOn(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		made := a.made(100)
		id := made.GetExternalId()
		var progress map[string]any
		if err := json.Unmarshal([]byte(made.GetProgress()), &progress); err != nil {
			t.Fatal(err)
		}
		// As a list of more than a million people leaves it, which is more than 32 KiB with long IDs.
		requests := make([]string, 120)
		for i := range requests {
			requests[i] = fmt.Sprintf("%0400d", i)
			a.google.requests[requests[i]] = "SUCCESS"
		}
		progress["requests"] = requests
		long, _ := json.Marshal(progress)
		next := a.read(id, string(long))
		if next.GetState() != processing || a.google.count(status) != 50 || len(next.GetProgress()) >= len(long) {
			t.Fatalf("asks %d times, reads %v", a.google.count(status), next.GetState())
		}
		next = a.read(id, a.read(id, next.GetProgress()).GetProgress())
		if a.google.count(status) != 120 || len(a.google.removals) != 1 || next.GetState() != processing {
			t.Fatalf("asks %d times, reads %v", a.google.count(status), next)
		}
	})
}

func TestNothingIsRemovedAfterARequestFailed(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		id := a.made(20_100).GetExternalId()
		for _, state := range []string{"FAILED", "gone"} {
			next := a.replace(id, crowd(0, 20_100))
			a.google.finish("SUCCESS")
			var progress struct{ Requests []string }
			if err := json.Unmarshal([]byte(next.GetProgress()), &progress); err != nil {
				t.Fatal(err)
			}
			if state == "gone" {
				delete(a.google.requests, progress.Requests[1])
			} else {
				a.google.requests[progress.Requests[1]] = state
			}
			if reading := a.read(id, next.GetProgress()); reading.GetState() != failed || reading.GetProgress() != "" || len(a.google.removals) != 0 {
				t.Errorf("%s reads %v after %d removals", state, reading, len(a.google.removals))
			}
		}
	})
}

func TestAPartialSuccessTakesThoseWhoLeftOut(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		made := a.made(100)
		a.google.finish("PARTIAL_SUCCESS")
		removing := a.read(made.GetExternalId(), made.GetProgress())
		if removing.GetState() != processing || len(a.google.removals) != 1 {
			t.Fatalf("reads %v", removing)
		}
		// A removal that leaves some behind is none.
		for _, state := range []string{"PARTIAL_SUCCESS", "FAILED"} {
			a.google.finish(state)
			if reading := a.read(made.GetExternalId(), removing.GetProgress()); reading.GetState() != failed || reading.GetProgress() != "" {
				t.Errorf("a removal that says %s reads %v", state, reading)
			}
		}
	})
}

func TestAnIngestThatFailsLeavesTheMembersBefore(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		made := a.made(20_100)
		id := made.GetExternalId()
		a.settle(id, made.GetProgress())
		a.google.age()
		a.google.refusals[ingest], a.google.after[ingest] = refused{http.StatusInternalServerError, ""}, 1
		response := a.replace(id, crowd(50_000, 20_100))
		if response.GetIssue().GetKind() != down || response.GetExternalId() != id || response.GetProgress() != "" || response.GetState() != noState {
			t.Errorf("answers %v", response)
		}
		if len(a.google.lists[id].members) != 26_800 || a.google.count(deletion) != 0 {
			t.Errorf("holds %d", len(a.google.lists[id].members))
		}
		// A list made for this call and not filled goes.
		delete(a.google.lists, id)
		a.google.after[ingest] = 1
		response = a.replace("", crowd(0, 20_100))
		if response.GetIssue().GetKind() != down || response.GetExternalId() != "" || len(a.google.lists) != 0 {
			t.Errorf("answers %v, %d lists stand", response, len(a.google.lists))
		}
		// One that just was made and is not found yet is not missing.
		a.google.refusals[ingest], a.google.after[ingest] = refused{http.StatusNotFound, "NOT_FOUND"}, 0
		if response = a.replace("", crowd(0, 100)); response.GetIssue().GetKind() != down || response.GetState() != noState || a.google.lists[response.GetExternalId()] == nil {
			t.Errorf("answers %v, %d lists stand", response, len(a.google.lists))
		}
		// So is one that is forbidden and not listed yet.
		clear(a.google.lists)
		a.google.refusals[ingest] = refused{http.StatusForbidden, ""}
		a.google.before = func(call string) {
			if call == ingest {
				clear(a.google.lists)
			}
		}
		if response = a.replace("", crowd(0, 100)); response.GetIssue().GetKind() != down || response.GetExternalId() == "" || response.GetState() != noState {
			t.Errorf("answers %v", response)
		}
		a.google.before, a.google.refusals[ingest] = nil, refused{http.StatusNotFound, "NOT_FOUND"}
		a.google.lists["900"] = &storedList{name: audienceName, members: map[string]time.Time{}}
		if response = a.replace("900", crowd(0, 100)); response.GetState() != missing {
			t.Errorf("a list deleted during its ingest answers %v", response)
		}
	})
}

func TestALostAnswerIsTakenUp(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		a.google.lost[create] = true
		if lost := a.replace("", crowd(0, 100)); lost.GetIssue().GetKind() != down || len(a.google.lists) != 1 {
			t.Fatalf("answers %v", lost)
		}
		clear(a.google.lost)
		made := a.made(100)
		id := made.GetExternalId()
		if len(a.google.lists) != 1 || a.google.count(create) != 1 {
			t.Fatalf("%d lists", len(a.google.lists))
		}

		a.google.finish("SUCCESS")
		a.google.lost[removal] = true
		lost := a.read(id, made.GetProgress())
		if lost.GetIssue().GetKind() != down || lost.GetState() != processing || lost.GetProgress() == "" {
			t.Fatalf("answers %v", lost)
		}
		clear(a.google.lost)
		if reading := a.settle(id, lost.GetProgress()); reading.GetState() != ready {
			t.Fatalf("reads %v", reading)
		}
		if len(a.google.removals) != 2 || a.google.removals[0]["removeAsOfTime"] != a.google.removals[1]["removeAsOfTime"] {
			t.Errorf("removed %v", a.google.removals)
		}
	})
}

func TestAProgressThatCannotBeReadRemovesNothing(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		id := a.made(100).GetExternalId()
		since := `"since":"2026-01-01T00:00:00Z"`
		for _, progress := range []string{
			"no", "{}", `{"version":2,"list":"1",` + since + `,"step":1,"requests":[]}`,
			`{"version":1,"list":"2",` + since + `,"step":1,"requests":[]}`,
			`{"version":1,"list":"1","step":1,"requests":[]}`,
			`{"version":1,"list":"1","since":"2999-01-01T00:00:00Z","step":1,"requests":[]}`,
			`{"version":1,"list":"1",` + since + `,"step":3,"requests":[]}`,
			`{"version":1,"list":"1",` + since + `,"step":2,"requests":[]}`,
			`{"version":1,"list":"1",` + since + `,"step":1,"requests":["a b"]}`,
			`{"version":1,"list":"1",` + since + `,"step":1}`,
		} {
			if reading := a.read(id, progress); reading.GetState() != failed || reading.GetProgress() != "" {
				t.Errorf("%s reads %v", progress, reading)
			}
		}
		if len(a.google.removals) != 0 || a.google.count(status) != 0 {
			t.Errorf("%d removals", len(a.google.removals))
		}
	})
}

func TestNobodyStaysInAListTooShortForAds(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		if short := a.replace("", crowd(0, 99)); short.GetState() != small || short.GetExternalId() != "" || a.google.made != 0 {
			t.Errorf("made %v of 99 people", short)
		}
		id := a.made(100).GetExternalId()
		for name, external := range map[string]string{"by its ID": id, "that is gone": id, "by no ID": ""} {
			if short := a.replace(external, nil); short.GetState() != small || short.GetExternalId() != "" || short.GetIssue().GetKind() != unspecified || len(a.google.lists) != 0 {
				t.Errorf("%s answers %v, %d lists stand", name, short, len(a.google.lists))
			}
		}
		// A list of the name is found without its ID and goes too.
		a.made(100)
		if short := a.replace("", crowd(0, 1)); short.GetState() != small || len(a.google.lists) != 0 {
			t.Errorf("answers %v", short)
		}
	})
}

func TestAListDeletedAtGoogleIsMissing(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		made := a.made(100)
		id := made.GetExternalId()
		clear(a.google.lists)
		if response := a.replace(id, crowd(0, 100)); response.GetState() != missing || len(a.google.lists) != 0 {
			t.Errorf("replaces %v", response)
		}
		if reading := a.read(id, ""); reading.GetState() != missing {
			t.Errorf("reads %v", reading)
		}
		a.google.finish("SUCCESS")
		if reading := a.read(id, made.GetProgress()); reading.GetState() != missing || reading.GetProgress() != "" {
			t.Errorf("reads %v during a replacement", reading)
		}
		if reading := a.read("no-id", ""); reading.GetState() != missing {
			t.Errorf("an ID of nothing reads %v", reading)
		}
		if response := a.replace("no-id", crowd(0, 100)); response.GetState() != missing {
			t.Errorf("an ID of nothing replaces %v", response)
		}
		for _, external := range []string{id, "no-id"} {
			if issue := a.remove(external); issue != unspecified {
				t.Errorf("a deletion of what is gone answers %v", issue)
			}
		}
		id = a.made(100).GetExternalId()
		if issue := a.remove(id); issue != unspecified || len(a.google.lists) != 0 {
			t.Errorf("a deletion answers %v", issue)
		}
	})
}

type describing struct {
	http.RoundTripper
	list string
}

func (d describing) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path == lists+"/1" {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(d.list))}, nil
	}
	return d.RoundTripper.RoundTrip(req)
}

func TestAListWithNothingUnderWayIsReadAsGoogleDescribesIt(t *testing.T) {
	for name, tc := range map[string]struct {
		list string
		want v1.AdAudienceState
	}{
		"closed":           {`{"id":"1","membershipStatus":"CLOSED"}`, failed},
		"of no known size": {`{"id":"1","membershipStatus":"OPEN"}`, ready},
		"of too few":       {`{"id":"1","sizeInfo":{"searchNetworkMembersCount":"0","youtubeMembersCount":"99"}}`, small},
		"not counted yet":  {`{"id":"1","sizeInfo":{"searchNetworkMembersCount":"0","youtubeMembersCount":"0"}}`, ready},
		"large in one":     {`{"id":"1","sizeInfo":{"searchNetworkMembersCount":"0","youtubeMembersCount":"1000"}}`, ready},
	} {
		t.Run(name, func(t *testing.T) {
			adapter := googleads.New(&http.Client{Transport: describing{newGoogle(t), tc.list}})
			reading, err := adapter.AdAudiences.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{Account: &v1.Account{Id: customer, Access: integrations.ByCredentials(settings())}, ExternalId: "1"})
			if err != nil || reading.GetState() != tc.want {
				t.Errorf("reads %v, %v", reading, err)
			}
		})
	}
}

func TestTheCheckListsAUserList(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		for _, account := range []string{"", customer} {
			if report := a.check(account); report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || report.GetAccountId() != customer {
				t.Errorf("answers %v", report)
			}
		}
		if report := a.check("1111111111"); report.GetIssue().GetKind() != invalid {
			t.Errorf("another account answers %v", report)
		}
	})
}

func TestARefusalIsNamedAndSaysNothingOfTheRequest(t *testing.T) {
	const unknown, unavailable = v1.CheckState_CHECK_STATE_UNKNOWN, v1.CheckState_CHECK_STATE_UNAVAILABLE
	for name, tc := range map[string]struct {
		at      string
		refusal refused
		want    v1.IssueKind
		access  v1.CheckState
	}{
		"a key Google does not know": {tokens, refused{400, ""}, invalid, unavailable},
		"a token address closed":     {tokens, refused{403, ""}, denied, unavailable},
		"too many tokens":            {tokens, refused{429, ""}, throttled, unknown},
		"no token address":           {tokens, refused{503, ""}, down, unknown},
		"no token answer":            {tokens, refused{}, down, unknown},
		"a token that ended":         {find, refused{401, ""}, invalid, unavailable},
		"a request of no known kind": {find, refused{400, ""}, setup, unknown},
		"no access":                  {find, refused{403, "PERMISSION_DENIED"}, denied, unavailable},
		"no such account":            {find, refused{404, "NOT_FOUND"}, denied, unavailable},
		"a bare 404":                 {find, refused{404, ""}, rejected, unknown},
		"the API not enabled":        {find, refused{403, "SERVICE_DISABLED"}, setup, unknown},
		"a conflict":                 {find, refused{409, "ABORTED"}, down, unknown},
		"terms not signed":           {find, refused{400, "TERMS_AND_CONDITIONS_NOT_SIGNED"}, setup, unknown},
		"an account not eligible":    {find, refused{400, "ADVERTISER_NOT_ALLOWLISTED_FOR_UPLOADED_DATA"}, setup, unknown},
		"throttled":                  {find, refused{429, "RESOURCE_EXHAUSTED"}, throttled, unknown},
		"down":                       {find, refused{500, ""}, down, unknown},
		"no answer":                  {find, refused{}, down, unknown},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				made := a.made(100)
				id := made.GetExternalId()
				a.google.refusals[tc.at] = tc.refusal
				report := a.check("")
				if report.GetIssue().GetKind() != tc.want || report.GetAccess() != tc.access {
					t.Errorf("a check answers %v", report)
				}
				if tc.at == find {
					a.google.refusals = map[string]refused{ingest: tc.refusal}
				}
				replaced := a.replace(id, crowd(0, 100))
				if replaced.GetIssue().GetKind() != tc.want && replaced.GetState() != missing && tc.refusal.reason != "NOT_FOUND" {
					t.Errorf("a replacement answers %v", replaced)
				}
				if tc.at == find {
					a.google.refusals = map[string]refused{status: tc.refusal}
					a.google.finish("SUCCESS")
				}
				reading := a.read(id, made.GetProgress())
				switch {
				case tc.at == find && tc.refusal.reason == "NOT_FOUND":
					// A request Google does not know.
					if reading.GetState() != failed {
						t.Errorf("a reading answers %v", reading)
					}
				case reading.GetIssue().GetKind() != tc.want || reading.GetProgress() != made.GetProgress():
					t.Errorf("a reading answers %v", reading)
				}
				if tc.at == find {
					a.google.refusals = map[string]refused{deletion: tc.refusal}
				}
				if issue := a.remove(id); issue != tc.want && tc.refusal.reason != "NOT_FOUND" {
					t.Errorf("a deletion answers %v", issue)
				}
				for _, answer := range []string{report.String(), replaced.String(), reading.String()} {
					if strings.Contains(answer, echo) || strings.Contains(answer, "PRIVATE") {
						t.Errorf("an answer says %s", answer)
					}
				}
			})
		})
	}
}

func TestAnAnswerThatCannotBeReadSaysNothingOfTheRequest(t *testing.T) {
	adapter := googleads.New(&http.Client{Transport: describing{newGoogle(t), echo}})
	reading, err := adapter.AdAudiences.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{Account: &v1.Account{Id: customer, Access: integrations.ByCredentials(settings())}, ExternalId: "1"})
	if err != nil || reading.GetIssue().GetKind() != down || strings.Contains(reading.String(), echo) {
		t.Errorf("reads %v, %v", reading, err)
	}
}

func TestACallPastItsDeadlineHasNoAnswer(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		ended, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := a.executor.ReadAdAudience(ended, &v1.ReadAdAudienceRequest{
			Account: &v1.Account{ProviderId: googleads.ID, SettingsVersion: googleads.SettingsVersion, Id: customer, Access: integrations.ByCredentials(a.settings)}, ExternalId: "1", Name: audienceName,
		}); err == nil {
			t.Error("has an answer")
		}
	})
}

func TestAKeyThatIsNoServiceAccountKeyReachesNothing(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		for name, change := range map[string]map[string]string{
			"no JSON":           {"serviceAccountKey": "key"},
			"a user's key":      {"serviceAccountKey": keyFile(map[string]any{"type": "authorized_user"})},
			"no address":        {"serviceAccountKey": keyFile(map[string]any{"client_email": ""})},
			"no key ID":         {"serviceAccountKey": keyFile(map[string]any{"private_key_id": ""})},
			"no private key":    {"serviceAccountKey": keyFile(map[string]any{"private_key": "PRIVATE"})},
			"no key":            {"serviceAccountKey": ""},
			"a short ID":        {"customerId": "123"},
			"an ID with a path": {"customerId": "1234567890/x"},
			"a manager of none": {"managerId": "manager"},
		} {
			a.settings = settings()
			maps.Copy(a.settings, change)
			if got := a.check(""); got.GetIssue().GetKind() != invalid {
				t.Errorf("%s: a check answers %v", name, got)
			}
			if got := a.replace("", crowd(0, 100)); got.GetIssue().GetKind() != invalid {
				t.Errorf("%s: a replacement answers %v", name, got)
			}
			if got := a.read("1", "kept"); got.GetIssue().GetKind() != invalid || got.GetProgress() != "kept" {
				t.Errorf("%s: a reading answers %v", name, got)
			}
			if got := a.remove("1"); got != invalid {
				t.Errorf("%s: a deletion answers %v", name, got)
			}
		}
		if len(a.google.calls) != 0 {
			t.Errorf("called %v", a.google.calls)
		}
	})
}

func TestAListThatBreaksOffOrIsTooLongChangesNothing(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		broken := errors.New("the list broke off")
		_, err := a.executor.ReplaceAdAudience(t.Context(), a.target(""), func(yield func(*v1.AdAudienceMember, error) bool) {
			if yield(&v1.AdAudienceMember{Email: "ann@example.com"}, nil) {
				yield(nil, broken)
			}
		})
		if !errors.Is(err, broken) || len(a.google.calls) != 0 {
			t.Errorf("%v after %v", err, a.google.calls)
		}
	})
}

func TestAListLongerThanTheProgressHoldsIsUnsupported(t *testing.T) {
	g := newGoogle(t)
	response, err := googleads.New(&http.Client{Transport: g}).AdAudiences.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{Account: &v1.Account{Id: customer, Access: integrations.ByCredentials(settings())}},
		func(yield func(*v1.AdAudienceMember, error) bool) {
			member := &v1.AdAudienceMember{Phone: "+14155550100"}
			for range 1_000_001 {
				if !yield(member, nil) {
					return
				}
			}
		})
	if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED || len(g.calls) != 0 {
		t.Errorf("%v, %v", response, err)
	}
}

func TestTheSavedSettingsAreRead(t *testing.T) {
	g := newGoogle(t)
	g.scope = checkScope
	g.login, g.ads.login = "accountTypes/GOOGLE_ADS/accounts/"+manager, manager
	registry := executor.NewRegistry()
	if err := registry.Register(googleads.New(&http.Client{Transport: g})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, googleads.ID, func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
		t.Helper()
		// The saved key is no key, since none is committed.
		var file map[string]any
		if err := json.Unmarshal([]byte(example.Account["serviceAccountKey"]), &file); err != nil {
			t.Fatal(err)
		}
		file["private_key_id"], file["private_key"] = "key-one", func() string { _, private := privateKey(); return private }()
		key, _ := json.Marshal(file)
		settings := maps.Clone(example.Account)
		settings["serviceAccountKey"] = string(key)
		report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
			Account: &v1.Account{ProviderId: googleads.ID, SettingsVersion: version, Access: integrations.ByCredentials(settings)},
		})
		if err != nil || report.GetAccountId() != customer {
			t.Errorf("answers %v, %v", report, err)
		}
	})
}

func (a *audiences) list(id string, list *storedList) {
	if list.members == nil {
		list.members = map[string]time.Time{}
	}
	a.google.lists[id] = list
}

func TestTheRequestsOfAListAreAsLargeAsEachOther(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		a.made(20_001)
		var sizes []int
		for _, request := range a.google.ingests {
			sizes = append(sizes, len(request["audienceMembers"].([]any)))
		}
		if !slices.Equal(sizes, []int{6667, 6667, 6667}) || len(a.google.lists["1"].members) != 20_001 {
			t.Errorf("sent %v, %d people", sizes, len(a.google.lists["1"].members))
		}
	})
}

func TestAFailureForWantOfConsentNamesTheSetup(t *testing.T) {
	for reason, want := range map[string]v1.IssueKind{
		"PROCESSING_ERROR_REASON_NO_CONSENT": setup, "PROCESSING_ERROR_REASON_DENIED_CONSENT": setup,
		"PROCESSING_ERROR_REASON_INVALID_EMAIL": unspecified,
	} {
		each(t, func(t *testing.T, a *audiences) {
			made := a.made(100)
			a.google.reason = reason
			a.google.finish("FAILED")
			if reading := a.read(made.GetExternalId(), made.GetProgress()); reading.GetState() != failed || reading.GetIssue().GetKind() != want || reading.GetProgress() != "" {
				t.Errorf("%s reads %v", reason, reading)
			}
		})
	}
}

func TestTheTimeOfARemovalIsGooglesLessAMinute(t *testing.T) {
	// The clock of this machine is an hour ahead of Google's, or behind it.
	for _, offset := range []time.Duration{-time.Hour, time.Hour} {
		each(t, func(t *testing.T, a *audiences) {
			a.google.offset = offset
			made := a.made(100)
			id := made.GetExternalId()
			if reading := a.settle(id, made.GetProgress()); reading.GetState() != ready || len(a.google.lists[id].members) != 100 {
				t.Fatalf("%v: reads %v and holds %d", offset, reading, len(a.google.lists[id].members))
			}
			since, err := time.Parse(time.RFC3339Nano, a.google.removals[0]["removeAsOfTime"].(string))
			if age := a.google.now().Sub(since); err != nil || age < time.Minute || age > 2*time.Minute {
				t.Errorf("%v: removes what is %v old", offset, age)
			}
		})
	}
}

func TestAReplacementWithoutGooglesTimeSendsNothing(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		a.google.undated = true
		if response := a.replace("", crowd(0, 100)); response.GetIssue().GetKind() != down || response.GetState() != noState || !slices.Equal(a.google.calls, []string{tokens}) {
			t.Errorf("answers %v after %v", response, a.google.calls)
		}
		if report := a.check(""); report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
			t.Errorf("a check answers %v", report)
		}
	})
}

func TestAListInUseIsEmptiedAndReadTooSmall(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		a.google.offset = -time.Hour
		id := a.made(100).GetExternalId()
		a.google.age()
		a.google.refusals[deletion] = refused{http.StatusBadRequest, "FAILED_PRECONDITION"}
		// The ID of one found by its name is answered too.
		for _, external := range []string{id, ""} {
			a.google.fresh = "PROCESSING"
			kept := a.replace(external, crowd(0, 10))
			if kept.GetIssue().GetKind() != setup || kept.GetState() != processing || kept.GetExternalId() != id || kept.GetProgress() == "" || len(a.google.lists[id].members) != 0 {
				t.Fatalf("answers %v, holds %d", kept, len(a.google.lists[id].members))
			}
			waiting := a.read(id, kept.GetProgress())
			if waiting.GetState() != processing || waiting.GetIssue().GetKind() != setup || waiting.GetProgress() != kept.GetProgress() {
				t.Errorf("reads %v", waiting)
			}
			a.google.finish("SUCCESS")
			if done := a.read(id, waiting.GetProgress()); done.GetState() != small || done.GetIssue().GetKind() != setup || done.GetProgress() != "" {
				t.Errorf("reads %v", done)
			}
			a.google.finish("FAILED")
			if reading := a.read(id, kept.GetProgress()); reading.GetState() != failed || reading.GetIssue().GetKind() != setup {
				t.Errorf("a removal that failed reads %v", reading)
			}
		}
		// The people stay when the removal is refused too.
		a.google.refusals[removal] = refused{http.StatusTooManyRequests, ""}
		if kept := a.replace("", crowd(0, 10)); kept.GetIssue().GetKind() != setup || kept.GetState() != noState || kept.GetExternalId() != id {
			t.Errorf("answers %v", kept)
		}
		// Another refusal of a deletion removes nobody.
		removals := len(a.google.removals)
		a.google.refusals = map[string]refused{deletion: {http.StatusInternalServerError, ""}}
		if kept := a.replace("", crowd(0, 10)); kept.GetIssue().GetKind() != down || kept.GetExternalId() != id || len(a.google.removals) != removals {
			t.Errorf("answers %v", kept)
		}
	})
}

func TestAFinishedReplacementReadsTheList(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(a *audiences, id string)
		want   v1.AdAudienceState
		issue  v1.IssueKind
		under  bool
	}{
		"deleted":   {func(a *audiences, id string) { delete(a.google.lists, id) }, missing, unspecified, false},
		"not read":  {func(a *audiences, _ string) { a.google.refusals[get] = refused{http.StatusInternalServerError, ""} }, processing, down, true},
		"untouched": {func(*audiences, string) {}, ready, unspecified, false},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				made := a.made(100)
				id := made.GetExternalId()
				a.google.finish("SUCCESS")
				removing := a.read(id, made.GetProgress())
				a.google.finish("SUCCESS")
				tc.change(a, id)
				reading := a.read(id, removing.GetProgress())
				if reading.GetState() != tc.want || reading.GetIssue().GetKind() != tc.issue || (reading.GetProgress() != "") != tc.under {
					t.Errorf("reads %v", reading)
				}
			})
		})
	}
	closed := newGoogle(t)
	adapter := googleads.New(&http.Client{Transport: describing{closed, `{"id":"1","membershipStatus":"CLOSED"}`}})
	closed.requests["r"] = "SUCCESS"
	reading, err := adapter.AdAudiences.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{
		Account: &v1.Account{Id: customer, Access: integrations.ByCredentials(settings())}, ExternalId: "1",
		Progress: `{"version":1,"list":"1","since":"2026-01-01T00:00:00Z","step":2,"requests":["r"]}`,
	})
	if err != nil || reading.GetState() != failed {
		t.Errorf("a closed list reads %v, %v", reading, err)
	}
}

func TestAForbiddenListIsGoneOnlyWhenTheListingLacksIt(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		a.google.page = 1
		a.list("0", &storedList{name: "Another"})
		made := a.made(100)
		id := made.GetExternalId()
		a.google.finish("SUCCESS")
		forbidden := refused{http.StatusForbidden, "PERMISSION_DENIED"}
		calls := func() (answers []v1.IssueKind, states []v1.AdAudienceState) {
			for _, call := range []string{get, ingest, deletion, removal} {
				a.google.refusals = map[string]refused{call: forbidden}
				switch call {
				case get:
					reading := a.read(id, "")
					answers, states = append(answers, reading.GetIssue().GetKind()), append(states, reading.GetState())
				case ingest:
					replaced := a.replace(id, crowd(0, 100))
					answers, states = append(answers, replaced.GetIssue().GetKind()), append(states, replaced.GetState())
				case deletion:
					answers = append(answers, a.remove(id))
				case removal:
					reading := a.read(id, made.GetProgress())
					answers, states = append(answers, reading.GetIssue().GetKind()), append(states, reading.GetState())
				}
			}
			return answers, states
		}
		answers, states := calls()
		if !slices.Equal(answers, []v1.IssueKind{denied, denied, denied, denied}) || !slices.Equal(states, []v1.AdAudienceState{noState, noState, processing}) {
			t.Errorf("a list that is listed answers %v %v", answers, states)
		}
		held := a.google.lists[id]
		delete(a.google.lists, id)
		// The stand-in refuses the call before it looks for the list.
		answers, states = calls()
		if !slices.Equal(answers, []v1.IssueKind{unspecified, unspecified, unspecified, unspecified}) ||
			!slices.Equal(states, []v1.AdAudienceState{missing, missing, missing}) {
			t.Errorf("a list that is not listed answers %v %v", answers, states)
		}
		a.google.lists[id] = held
		a.google.refusals = map[string]refused{get: forbidden, find: {http.StatusInternalServerError, ""}}
		delete(a.google.lists, id)
		if reading := a.read(id, ""); reading.GetIssue().GetKind() != denied || reading.GetState() != noState {
			t.Errorf("a listing that fails reads %v", reading)
		}
	})
}

func TestOnlyAListOfThisNameThatCanBeChangedIsTakenUp(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		a.google.unfiltered, a.google.page = true, 1
		a.list("100", &storedList{name: audienceName + " other"})
		a.list("200", &storedList{name: audienceName, readOnly: true})
		a.list("300", &storedList{name: audienceName})
		if made := a.made(100); made.GetExternalId() != "300" || a.google.count(create) != 0 {
			t.Errorf("made %v", made)
		}
		// The ID of one found by its name is answered when its ingest fails.
		a.google.refusals[ingest] = refused{http.StatusInternalServerError, ""}
		if response := a.replace("", crowd(0, 100)); response.GetIssue().GetKind() != down || response.GetExternalId() != "300" {
			t.Errorf("answers %v", response)
		}
	})
}

func TestAListIsDiscardedPastTheDeadlineOfItsRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	g := newGoogle(t)
	g.before = func(call string) {
		if call == ingest {
			cancel()
		}
	}
	_, err := googleads.New(&http.Client{Transport: g}).AdAudiences.ReplaceAdAudience(ctx,
		&v1.AdAudienceTarget{Account: &v1.Account{Id: customer, Access: integrations.ByCredentials(settings())}, Name: audienceName}, list(crowd(0, 100)))
	if !errors.Is(err, context.Canceled) || g.made != 1 || len(g.lists) != 0 {
		t.Errorf("%v, %d lists stand", err, len(g.lists))
	}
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
			g := newGoogle(t)
			g.request = func(int) string { return tc.id }
			response, err := googleads.New(&http.Client{Transport: g}).AdAudiences.ReplaceAdAudience(t.Context(),
				&v1.AdAudienceTarget{Account: &v1.Account{Id: customer, Access: integrations.ByCredentials(settings())}, Name: audienceName}, list(crowd(0, 100)))
			if tc.taken != (err == nil && response.GetProgress() != "") || tc.taken != (len(g.lists) == 1) {
				t.Errorf("answers %v, %v", response, err)
			}
		})
	}
}

func TestARequestOrListThatGoogleNamesAsGoneIsOne(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		made := a.made(100)
		id := made.GetExternalId()
		a.google.refusals[status] = refused{http.StatusBadRequest, "REQUEST_TOO_OLD"}
		if reading := a.read(id, made.GetProgress()); reading.GetState() != failed || reading.GetIssue().GetKind() != unspecified {
			t.Errorf("a request too old reads %v", reading)
		}
		a.google.refusals[status] = refused{http.StatusNotFound, ""}
		if reading := a.read(id, made.GetProgress()); reading.GetState() != processing || reading.GetIssue().GetKind() != rejected || reading.GetProgress() != made.GetProgress() {
			t.Errorf("a bare 404 of a request reads %v", reading)
		}
		a.google.refusals = map[string]refused{get: {http.StatusNotFound, ""}}
		if reading := a.read(id, ""); reading.GetState() != noState || reading.GetIssue().GetKind() != rejected {
			t.Errorf("a bare 404 of a list reads %v", reading)
		}
		a.google.refusals[get] = refused{http.StatusBadRequest, "INVALID_USER_LIST_ID"}
		if reading := a.read(id, ""); reading.GetState() != missing {
			t.Errorf("an invalid list ID reads %v", reading)
		}
	})
}

// slow answers a status after four seconds.
type slow struct{ *google }

func (s slow) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "requestStatus:retrieve") {
		time.Sleep(4 * time.Second)
	}
	return s.google.RoundTrip(req)
}

// Embedded only: synctest's clock does not run while a gRPC connection waits.
func TestAReadingStartsNoQuestionAfterItsBudget(t *testing.T) {
	privateKey()
	synctest.Test(t, func(t *testing.T) {
		g := newGoogle(t)
		requests := []string{}
		for i := range 20 {
			requests = append(requests, strconv.Itoa(i))
			g.requests[requests[i]] = "SUCCESS"
		}
		since, _ := json.Marshal(time.Now().Add(-time.Hour))
		list, _ := json.Marshal(requests)
		reading, err := googleads.New(&http.Client{Transport: slow{g}}).AdAudiences.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{
			Account: &v1.Account{Id: customer, Access: integrations.ByCredentials(settings())}, ExternalId: "1",
			Progress: fmt.Sprintf(`{"version":1,"list":"1","since":%s,"step":1,"requests":%s}`, since, list),
		})
		if err != nil || reading.GetState() != processing || g.count(status) != 4 || reading.GetProgress() == "" {
			t.Errorf("asks %d times, reads %v, %v", g.count(status), reading, err)
		}
	})
}
