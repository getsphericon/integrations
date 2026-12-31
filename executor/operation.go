package executor

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor/internal/manifest"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// maxRequestBytes bounds the request of every operation that names no bound of its own, embedded as
// well as remote. A subscription is the largest of them: it carries every set of parameters asked for
// since its last success, and past the bound it could be neither changed nor removed.
const maxRequestBytes = 256 << 10

type message interface {
	comparable
	proto.Message
}

// operation is one operation of the executor: what is its own is declared here, and run, call and
// serve carry it out for the Registry, the remote client and the server.
type operation[Adapter comparable, Request, Response message] struct {
	// name is that of the RPC, and of the operation in telemetry.
	name    string
	timeout time.Duration
	// timeoutOf is set for an operation whose time depends on what is asked, and then stands for timeout.
	timeoutOf func(Request) time.Duration
	// limit bounds the request in bytes, maxRequestBytes when it is zero.
	limit int
	// to is the provider and the settings version that a request names, by its account where it has one, and
	// whether that account is one the operation takes. account.go has the functions for it.
	to func(Request) (addressee, bool)
	// of is the adapter a provider has for the operation, nil when it does not offer it.
	of     func(integrations.Provider) Adapter
	method func(Adapter, context.Context, Request) (Response, error)
	rpc    func(v1.ExecutorV6ServiceClient, context.Context, Request, ...grpc.CallOption) (Response, error)
	// options are those of the RPC.
	options []grpc.CallOption
	// refuse answers a call that reaches no adapter. For what is wrong with the request itself it may
	// have no answer, and the caller gets ErrInvalidRequest.
	refuse func(v1.Diagnostic) Response
	// check names what is wrong with a request beside what every operation asks of one.
	check func(Request) v1.Diagnostic
	// sound says whether an answer that is there can be passed on.
	sound func(Response) bool
	// events are the operations of an answer that may say something of a deal. It is nil for an operation
	// whose answer has none.
	events func(Response) []*v1.EventSourceResult
	// declared says whether a manifest declares the operation, which takes an adapter for it. It is nil
	// for an operation that a manifest has no word for.
	declared func(*v1.ProviderManifest) bool
	// unsaid is set for an operation that a provider may offer undeclared.
	unsaid bool
	// accepts says whether what the request asks for is among what the manifest declares.
	accepts func(*v1.ProviderManifest, Request) bool
	// complete says whether the request has what the manifest asks the caller for.
	complete func(*v1.ProviderManifest, Request) bool
}

// operations are those Register holds a manifest to.
var operations = []interface {
	validate(provider integrations.Provider) error
}{
	checkConnection, listOptions, migrateSettings, oauth,
	sendSMS, sendEmail, sendWhatsApp, listWhatsAppTemplates, sendMobilePush, sendTelegram, acknowledgeTelegram,
	verifyCallback, configureHook, inspectHook,
	normalizeEventSource, resolveNotification, listConsentForms, setTopicSubscription, readImportPage,
	replaceAdAudience, readAdAudience, deleteAdAudience, readAdSpend, loadWarehouseTable, swapWarehouseTable,
}

func (op operation[Adapter, Request, Response]) validate(provider integrations.Provider) error {
	var none Adapter
	declared, offered := op.declared != nil && op.declared(provider.Manifest), op.of(provider) != none
	switch {
	case declared && !offered:
		return fmt.Errorf("declares %s without an adapter for it", op.name)
	case offered && !declared && !op.unsaid:
		return fmt.Errorf("has an adapter for %s without declaring it", op.name)
	default:
		return nil
	}
}

func (op operation[Adapter, Request, Response]) timeoutFor(req Request) time.Duration {
	if op.timeoutOf == nil {
		return op.timeout
	}
	return op.timeoutOf(req)
}

// run calls the adapter that registry holds.
func (op operation[Adapter, Request, Response]) run(ctx context.Context, registry *Registry, req Request) (Response, error) {
	ctx, cancel := context.WithTimeout(ctx, op.timeoutFor(req))
	defer cancel()
	if refusal, refused, err := op.refused(ctx, req); refused {
		return refusal, err
	}
	to, _ := op.to(req)
	registry.mu.RLock()
	provider := registry.providers[to.GetProviderId()]
	registry.mu.RUnlock()
	var none Adapter
	adapter := op.of(provider)
	if adapter == none || !integrations.ReadsSettings(provider.Manifest, to.GetSettingsVersion()) || (op.accepts != nil && !op.accepts(provider.Manifest, req)) {
		return op.refuse(v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER), nil
	}
	if op.complete != nil && !op.complete(provider.Manifest, req) {
		var none Response
		return none, integrations.ErrInvalidRequest
	}
	response, err := observe(ctx, registry.telemetry, to.GetProviderId(), op.name, func(ctx context.Context) (Response, error) {
		response, err := op.method(adapter, ctx, req)
		if err == nil && (!op.passes(response) || op.saysUndeclared(provider.Manifest, response)) {
			err = errExecutorOperation
		}
		return response, err
	})
	if err != nil {
		var none Response
		return none, safeOperationError(err)
	}
	return response, nil
}

// call asks a remote executor. It is held to the same rules as run, so that what the adapter's side
// would refuse does not travel and what an executor answers is not trusted.
func (op operation[Adapter, Request, Response]) call(ctx context.Context, r *remote, req Request) (Response, error) {
	ctx, cancel := context.WithTimeout(ctx, op.timeoutFor(req))
	defer cancel()
	if refusal, refused, err := op.refused(ctx, req); refused {
		return refusal, err
	}
	// Only the caller decides whether a call is repeated. This commits the RPC when the request is sent,
	// so that a configured gRPC retry policy cannot replay it after the remote executor may have run it.
	options := append([]grpc.CallOption{grpc.MaxRetryRPCBufferSize(0)}, op.options...)
	response, err := op.rpc(r.client, ctx, req, options...)
	if status.Code(err) == codes.Unimplemented {
		// An executor older than the operation: gRPC answered, and nothing ran.
		return op.refuse(v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER), nil
	}
	var none Response
	if err != nil {
		return none, safeRPCError(err)
	}
	if !op.passes(response) {
		return none, errExecutorOperation
	}
	return response, nil
}

// serve answers an RPC through executor, which checks the request.
func (op operation[Adapter, Request, Response]) serve(ctx context.Context, executor Adapter, req Request) (Response, error) {
	var none Response
	response, err := op.method(executor, ctx, req)
	if err == nil && response == none {
		// gRPC would send it as an answer with nothing set, which reads as a success.
		err = errExecutorOperation
	}
	if err != nil {
		return none, serverError(err)
	}
	return response, nil
}

// refused is the answer to a request that is not to be passed on.
func (op operation[Adapter, Request, Response]) refused(ctx context.Context, req Request) (refusal Response, refused bool, err error) {
	var none Response
	if err := ctx.Err(); err != nil {
		return none, true, err
	}
	defect := op.defect(req)
	if defect == v1.Diagnostic_DIAGNOSTIC_UNSPECIFIED {
		return none, false, nil
	}
	if refusal := op.refuse(defect); refusal != none {
		return refusal, true, nil
	}
	return none, true, integrations.ErrInvalidRequest
}

func (op operation[Adapter, Request, Response]) defect(req Request) v1.Diagnostic {
	limit := op.limit
	if limit == 0 {
		limit = maxRequestBytes
	}
	if proto.Size(req) > limit {
		return v1.Diagnostic_DIAGNOSTIC_MESSAGE_TOO_LARGE
	}
	// The strings of a message must be UTF-8, which the codec of an RPC checks and an embedded call would not.
	if _, err := proto.Marshal(req); err != nil {
		return v1.Diagnostic_DIAGNOSTIC_INVALID_UTF8
	}
	if to, valid := op.to(req); !valid || to.GetProviderId() == "" || to.GetSettingsVersion() == 0 {
		return v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST
	}
	if op.check == nil {
		return v1.Diagnostic_DIAGNOSTIC_UNSPECIFIED
	}
	return op.check(req)
}

func (op operation[Adapter, Request, Response]) passes(response Response) bool {
	var none Response
	return response != none && (op.sound == nil || op.sound(response))
}

// saysUndeclared tells whether an answer says something of a deal though its manifest declares no won deals. A
// caller takes such facts only from a Provider that declares them.
func (op operation[Adapter, Request, Response]) saysUndeclared(manifest *v1.ProviderManifest, response Response) bool {
	return op.events != nil && !manifest.GetDataSource().GetWonDeals() &&
		slices.ContainsFunc(op.events(response), func(event *v1.EventSourceResult) bool { return event.GetTrack().GetDeal() != nil })
}

// invalidUnless is the check of an operation that tells its bad requests apart no further.
func invalidUnless[Request message](valid func(Request) bool) func(Request) v1.Diagnostic {
	return func(req Request) v1.Diagnostic {
		if valid(req) {
			return v1.Diagnostic_DIAGNOSTIC_UNSPECIFIED
		}
		return v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST
	}
}

// withIssue refuses with an issue what a provider does not offer. It has no answer for a bad request.
func withIssue[Response message](response func(*v1.Issue) Response) func(v1.Diagnostic) Response {
	return func(diagnostic v1.Diagnostic) Response {
		if diagnostic != v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER {
			var none Response
			return none
		}
		return response(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED})
	}
}

// withRefusal refuses a send.
func withRefusal[Response message](response func(*v1.SendResult) Response) func(v1.Diagnostic) Response {
	return func(diagnostic v1.Diagnostic) Response {
		kind := v1.FailureKind_FAILURE_KIND_VALIDATION
		if diagnostic == v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER {
			kind = v1.FailureKind_FAILURE_KIND_UNSUPPORTED
		}
		return response(&v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind})
	}
}

// sendAnswer is the answer of every send, and of the acknowledgement of a button query.
type sendAnswer interface{ GetResult() *v1.SendResult }

// validSend is what every send is held to. An answer that fails it becomes an error, which leaves acceptance
// unknown: a caller may send a refused message again, so nothing is a refusal by default.
func validSend[Response sendAnswer](response Response) bool {
	switch result := response.GetResult(); result.GetOutcome() {
	case v1.SendOutcome_SEND_OUTCOME_ACCEPTED, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED:
		return true
	case v1.SendOutcome_SEND_OUTCOME_REFUSED:
		return result.GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_UNSPECIFIED || result.GetFailureKind() != v1.FailureKind_FAILURE_KIND_UNSPECIFIED
	default:
		return false
	}
}

// validSendWithID is validSend for a send whose service names every message it accepts.
func validSendWithID[Response interface {
	sendAnswer
	GetMessageId() string
}](response Response) bool {
	return validSend(response) &&
		(response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED || response.GetMessageId() != "")
}

// withCapability is the declaration of an operation by any of the capabilities.
func withCapability(capabilities ...v1.Capability) func(*v1.ProviderManifest) bool {
	return func(m *v1.ProviderManifest) bool {
		return manifest.HasCapability(m, capabilities...)
	}
}
