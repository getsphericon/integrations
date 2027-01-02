package ses_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"code.dny.dev/ssrf"
	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/ses"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/durationpb"
)

const (
	// amazon and compatible are the endpoint setting of an account of Amazon SES and of a service with its API.
	amazon     = ""
	compatible = "https://ses.example.com"

	sendCall = "POST ses.example.com/v2/email/outbound-emails"

	// workingAccount is the answer about an account that may send.
	workingAccount = `{"SendingEnabled":true,"ProductionAccessEnabled":true,"SendQuota":{"Max24HourSend":50000,"MaxSendRate":14,"SentLast24Hours":0}}`
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

func account(endpoint string) *v1.Account {
	return accountOf(map[string]string{
		"region": "eu-west-1", "accessKeyId": "fixture", "secretAccessKey": "fixture-secret", "endpoint": endpoint,
	})
}

func accountOf(credentials map[string]string) *v1.Account {
	return &v1.Account{ProviderId: ses.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}
}

// call is what a service was asked: its name is "METHOD host/path".
type call struct {
	name   string
	header http.Header
	body   []byte
}

// service answers for every host and keeps what it was asked.
type service struct {
	server *httptest.Server
	mu     sync.Mutex
	asked  []call
}

func serve(t *testing.T, answer http.HandlerFunc) *service {
	t.Helper()
	s := &service{}
	s.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		s.mu.Lock()
		s.asked = append(s.asked, call{name: r.Method + " " + r.Host + r.URL.Path, header: r.Header.Clone(), body: body})
		s.mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(s.server.Close)
	return s
}

// client reaches the service whatever host it is asked for.
func (s *service) client() *http.Client {
	transport := s.server.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, s.server.Listener.Addr().String())
	}
	return &http.Client{Transport: transport}
}

func (s *service) calls() []call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.asked)
}

func (s *service) names() []string {
	var names []string
	for _, call := range s.calls() {
		names = append(names, call.name)
	}
	return names
}

// answer gives one answer to every call, with the code of an error when there is one.
func answer(status int, code, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Amzn-Errortype", code)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// routes answers by the path of a call.
func routes(answers map[string]http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if answer, ok := answers[r.URL.Path]; ok {
			answer(w, r)
			return
		}
		w.WriteHeader(http.StatusTeapot)
	}
}

// each runs a test against the adapter embedded and over gRPC, with a service of its own.
func each(t *testing.T, answer http.HandlerFunc, run func(t *testing.T, executor integrations.Executor, s *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := serve(t, answer)
			run(t, executorOf(t, mode, ses.New(s.client())), s)
		})
	}
}

func executorOf(t *testing.T, mode string, provider integrations.Provider, options ...grpc.ServerOption) integrations.Executor {
	t.Helper()
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(provider))
	if mode == "grpc" {
		return integrationstest.Remote(t, registry, options...)
	}
	return registry
}

func check(t *testing.T, executor integrations.Executor, request *v1.CheckConnectionRequest) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), request)
	require.NoError(t, err)
	return report
}

func send(t *testing.T, executor integrations.Executor, request *v1.SendEmailRequest) *v1.SendEmailResponse {
	t.Helper()
	response, err := executor.SendEmail(t.Context(), request)
	require.NoError(t, err)
	return response
}

// failedCheck is the report of a check that stopped at an issue.
func failedCheck(kind v1.IssueKind) *v1.CheckConnectionResponse {
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: &v1.Issue{Kind: kind}}
}

func TestSESRawEmail(t *testing.T) {
	tag := func(name, value string) object { return object{"Name": name, "Value": value} }
	base := tag("sphericon-origin", "test")
	a := tag("ses:feedback-id-a", "test")
	b := tag("ses:feedback-id-b", "w_example")
	raw := []byte("From: sender@example.com\r\nTo: recipient@example.com\r\nX-Custom: signed\r\n\r\n\xff\r\n")
	for name, tc := range map[string]struct {
		origin, workspace string
		want              list
	}{
		"both":              {"test", "w_example", list{base, a, b}},
		"workspace only":    {"", "w_example", list{base, b}},
		"invalid origin":    {"bad:origin", "w_example", list{base, b}},
		"invalid workspace": {"test", "bad:workspace", list{base, a}},
		"duplicate":         {"test", "test", list{base, a}},
	} {
		t.Run(name, func(t *testing.T) {
			accepted := jsontest.Of(object{"MessageId": "message-accepted"})
			each(t, answer(http.StatusOK, "", accepted), func(t *testing.T, executor integrations.Executor, s *service) {
				response := send(t, executor, &v1.SendEmailRequest{
					Account: account(compatible),
					Settings: map[string]string{
						"configurationSet": "verified-set", "testSend": "true", "feedbackIdA": tc.origin, "feedbackIdB": tc.workspace,
					},
					EnvelopeFrom: "sender@example.com", EnvelopeTo: []string{"recipient@example.com"},
					Mime: raw,
				})
				assert.Empty(t, cmp.Diff(&v1.SendEmailResponse{
					Result: &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}, MessageId: "message-accepted",
				}, response, protocmp.Transform()))
				require.Equal(t, []string{sendCall}, s.names())
				jsontest.Same(t, s.calls()[0].body, jsontest.Of(object{
					"FromEmailAddress":     "sender@example.com",
					"Destination":          object{"ToAddresses": list{"recipient@example.com"}},
					"Content":              object{"Raw": object{"Data": raw}},
					"ConfigurationSetName": "verified-set",
					"EmailTags":            tc.want,
				}))
			})
		})
	}
}

func TestSESPeriodicSendQuotaManifest(t *testing.T) {
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			manifests, err := executorOf(t, mode, ses.New(nil)).ListProviders(t.Context())
			require.NoError(t, err)
			require.Len(t, manifests, 1)
			assert.Equal(t, ses.ID, manifests[0].GetProviderId())
			assert.True(t, manifests[0].GetPeriodicSendQuota())
		})
	}
}

func TestSESCheckWarnsOfAMissingConfigurationSet(t *testing.T) {
	sets := routes(map[string]http.HandlerFunc{
		"/v2/email/configuration-sets/missing-set": answer(http.StatusNotFound, "NotFoundException", `{"message":"not found"}`),
		"/v2/email/configuration-sets/known-set":   answer(http.StatusOK, "", `{"ConfigurationSetName":"known-set"}`),
	})
	for set, warnings := range map[string][]*v1.CheckWarning{
		"missing-set": {{Code: v1.CheckWarningCode_CHECK_WARNING_CODE_SETTING_NOT_FOUND, Property: "configurationSet"}},
		"known-set":   nil,
	} {
		t.Run(set, func(t *testing.T) {
			each(t, sets, func(t *testing.T, executor integrations.Executor, s *service) {
				report := check(t, executor, &v1.CheckConnectionRequest{
					Account: account(compatible), UseSettings: map[string]string{"configurationSet": set},
				})
				assert.Empty(t, cmp.Diff(&v1.CheckConnectionResponse{
					Access: v1.CheckState_CHECK_STATE_AVAILABLE, Warnings: warnings,
				}, report, protocmp.Transform()))
				assert.Equal(t, []string{"GET ses.example.com/v2/email/configuration-sets/" + set}, s.names())
			})
		})
	}
}

func TestSESCheckSuppliesMailFromExpectations(t *testing.T) {
	identity := func(attributes object) http.HandlerFunc {
		return answer(http.StatusOK, "", jsontest.Of(object{"MailFromAttributes": attributes}))
	}
	identities := routes(map[string]http.HandlerFunc{
		"/v2/email/identities/reject.example.com": identity(object{
			"MailFromDomain": "bounce.reject.example.com", "MailFromDomainStatus": "FAILED", "BehaviorOnMxFailure": "REJECT_MESSAGE",
		}),
		"/v2/email/identities/fallback.example.com": identity(object{
			"MailFromDomain": "bounce.fallback.example.com", "MailFromDomainStatus": "SUCCESS", "BehaviorOnMxFailure": "USE_DEFAULT_VALUE",
		}),
		"/v2/email/identities/default.example.com": answer(http.StatusOK, "", `{}`),
		"/v2/email/identities/denied.example.com":  answer(http.StatusForbidden, "AccessDeniedException", `{"message":"denied"}`),
	})
	type records struct{ mxTarget, spfInclude, txt string }
	for domain, identity := range map[string]struct {
		owner    string
		status   v1.MailFromStatus
		behavior v1.MxFailureBehavior
		denied   bool
	}{
		"reject.example.com": {
			owner: "bounce.reject.example.com", status: v1.MailFromStatus_MAIL_FROM_STATUS_FAILED,
			behavior: v1.MxFailureBehavior_MX_FAILURE_BEHAVIOR_REJECT,
		},
		"fallback.example.com": {
			owner: "bounce.fallback.example.com", status: v1.MailFromStatus_MAIL_FROM_STATUS_SUCCESS,
			behavior: v1.MxFailureBehavior_MX_FAILURE_BEHAVIOR_FALL_BACK,
		},
		"default.example.com": {},
		"denied.example.com":  {denied: true},
	} {
		for name, sender := range map[string]struct {
			endpoint, host string
			preference     uint32
			records        records
		}{
			"Amazon": {amazon, "email.eu-west-1.amazonaws.com", 10, records{
				"feedback-smtp.eu-west-1.amazonses.com", "amazonses.com", "v=spf1 include:amazonses.com ~all",
			}},
			"compatible service": {compatible, "ses.example.com", 0, records{}},
		} {
			t.Run(domain+" "+name, func(t *testing.T) {
				each(t, identities, func(t *testing.T, executor integrations.Executor, s *service) {
					want := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, MailFrom: &v1.MailFromCheck{
						MxTarget: sender.records.mxTarget, MxPreference: sender.preference,
						SpfInclude: sender.records.spfInclude, RecommendedTxt: sender.records.txt,
						Domain: identity.owner, Status: identity.status, MxFailureBehavior: identity.behavior,
					}}
					if identity.denied {
						want = failedCheck(v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED)
					}
					report := check(t, executor, &v1.CheckConnectionRequest{Account: account(sender.endpoint), EmailDomain: domain})
					assert.Empty(t, cmp.Diff(want, report, protocmp.Transform()))
					assert.Equal(t, []string{"GET " + sender.host + "/v2/email/identities/" + domain}, s.names())
				})
			})
		}
	}
}

func TestSESCheckReadsTheAccount(t *testing.T) {
	edited := func(changes ...jsontest.Change) http.HandlerFunc {
		return answer(http.StatusOK, "", jsontest.Edit(t, workingAccount, changes...))
	}
	throttled := failedCheck(v1.IssueKind_ISSUE_KIND_THROTTLED)
	throttled.Issue.RetryAfter = durationpb.New(30 * time.Second)
	// report is that of an account with the quota of workingAccount.
	report := func(sandbox bool, enforcement string, sending v1.CheckState) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{
			Access: v1.CheckState_CHECK_STATE_AVAILABLE,
			SendQuota: &v1.SendQuota{
				PerSecond: proto.Int64(14), PerDay: proto.Int64(50000), Sandbox: sandbox, Enforcement: enforcement,
			},
			Features: []*v1.FeatureCheck{{Capability: v1.Capability_CAPABILITY_EMAIL_SEND, Availability: sending}},
		}
	}
	const available, unavailable = v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNAVAILABLE
	unlimited := report(false, "", available)
	unlimited.SendQuota.PerSecond, unlimited.SendQuota.PerDay = nil, nil
	for name, tc := range map[string]struct {
		endpoint string
		answer   http.HandlerFunc
		want     *v1.CheckConnectionResponse
	}{
		"in the sandbox":                   {amazon, edited(jsontest.Replace("/ProductionAccessEnabled", false)), report(true, "", available)},
		"sending paused":                   {amazon, edited(jsontest.Replace("/SendingEnabled", false)), report(false, "", unavailable)},
		"on probation":                     {amazon, edited(jsontest.Add("/EnforcementStatus", "PROBATION")), report(false, "PROBATION", available)},
		"shut down":                        {amazon, edited(jsontest.Add("/EnforcementStatus", "SHUTDOWN")), report(false, "SHUTDOWN", unavailable)},
		"without a quota":                  {amazon, edited(jsontest.Remove("/SendQuota")), failedCheck(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)},
		"a compatible one":                 {compatible, edited(jsontest.Replace("/ProductionAccessEnabled", false)), report(false, "", available)},
		"a compatible one without a quota": {compatible, edited(jsontest.Remove("/SendQuota")), unlimited},
		"a quota without a limit": {
			amazon, edited(jsontest.Replace("/SendQuota/Max24HourSend", -1), jsontest.Replace("/SendQuota/MaxSendRate", 0)), unlimited,
		},
		"without the permission": {
			amazon, answer(http.StatusForbidden, "AccessDeniedException", `{"message":"denied"}`),
			failedCheck(v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED),
		},
		"throttled": {
			amazon, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "30")
				answer(http.StatusTooManyRequests, "TooManyRequestsException", `{"message":"slow down"}`)(w, r)
			}, throttled,
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, tc.answer, func(t *testing.T, executor integrations.Executor, _ *service) {
				got := check(t, executor, &v1.CheckConnectionRequest{Account: account(tc.endpoint)})
				assert.Empty(t, cmp.Diff(tc.want, got, protocmp.Transform()))
			})
		})
	}
}

// An SES-compatible service may have no account call.
func TestSESCheckOfAnAccountWithoutGetAccount(t *testing.T) {
	const refusedKey = "signed-with-a-wrong-secret"
	accounts := func(w http.ResponseWriter, r *http.Request) {
		refuse := answer(http.StatusNotFound, "NotFoundException", `{"message":"refused"}`)
		if strings.Contains(r.Header.Get("Authorization"), "Credential="+refusedKey+"/") {
			refuse = answer(http.StatusForbidden, "SignatureDoesNotMatch", `{"message":"refused"}`)
		}
		refuse(w, r)
	}
	for name, tc := range map[string]struct {
		endpoint, key, call string
		want                *v1.CheckConnectionResponse
	}{
		"compatible service": {
			compatible, "fixture", "GET ses.example.com/v2/email/account",
			&v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE},
		},
		"compatible service, wrong secret": {
			compatible, refusedKey, "GET ses.example.com/v2/email/account",
			failedCheck(v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS),
		},
		"Amazon": {
			amazon, "fixture", "GET email.eu-west-1.amazonaws.com/v2/email/account",
			failedCheck(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE),
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, accounts, func(t *testing.T, executor integrations.Executor, s *service) {
				report := check(t, executor, &v1.CheckConnectionRequest{Account: accountOf(map[string]string{
					"region": "eu-west-1", "accessKeyId": tc.key, "secretAccessKey": "fixture-secret", "endpoint": tc.endpoint,
				})})
				assert.Empty(t, cmp.Diff(tc.want, report, protocmp.Transform()))
				assert.Equal(t, []string{tc.call}, s.names())
			})
		})
	}
}

func TestTheDefaultClientRefusesAPrivateAddress(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254"} {
		t.Run(host, func(t *testing.T) {
			for _, mode := range []string{"embedded", "grpc"} {
				t.Run(mode, func(t *testing.T) {
					// The issue is that of any service that does not answer, so the dial shows who refused it.
					var dialed []error
					traced := func(ctx context.Context) context.Context {
						return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
							ConnectDone: func(_, _ string, err error) { dialed = append(dialed, err) },
						})
					}
					executor := executorOf(t, mode, ses.New(nil), grpc.UnaryInterceptor(
						func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
							return handler(traced(ctx), req)
						}))
					report, err := executor.CheckConnection(traced(t.Context()), &v1.CheckConnectionRequest{Account: account("https://" + host)})
					require.NoError(t, err)
					assert.Empty(t, cmp.Diff(failedCheck(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE), report, protocmp.Transform()))
					require.Len(t, dialed, 1)
					assert.ErrorIs(t, dialed[0], ssrf.ErrProhibitedIP)
				})
			}
		})
	}
}
