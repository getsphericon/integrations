package integrations

import (
	"context"
	"errors"
	"fmt"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// ErrInvalidRequest means that the caller built a request no adapter takes, so that no adapter saw it.
// A send answers such a request with a refusal instead, since an error leaves its acceptance unknown.
var ErrInvalidRequest = errors.New("invalid executor request")

// maxRequestBytes bounds the request of every operation that names no bound of its own, embedded as
// well as remote. A subscription is the largest of them: it carries every set of parameters asked for
// since its last success, and past the bound it could be neither changed nor removed.
const maxRequestBytes = 256 << 10

type message interface {
	comparable
	proto.Message
}

type request interface {
	message
	GetProviderId() string
	// GetSettingsVersion is the version of the settings the request carries.
	GetSettingsVersion() uint32
}

// operation is one operation of the executor: what is its own is declared here, and run, call and
// serve carry it out for the Registry, the remote client and the server.
type operation[Adapter comparable, Request request, Response message] struct {
	// name is that of the RPC, and of the operation in telemetry.
	name    string
	timeout time.Duration
	// longer is the timeout of a request that needs more time than others, and zero for any other. It is nil when
	// all are alike.
	longer func(Request) time.Duration
	// limit bounds the request in bytes, maxRequestBytes when it is zero.
	limit int
	// of is the adapter a provider has for the operation, nil when it does not offer it.
	of     func(Provider) Adapter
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
	validate(provider Provider) error
}{
	checkConnection, listOptions, migrateSettings, oauth,
	sendSMS, sendEmail, sendWhatsApp, listWhatsAppTemplates, sendMobilePush, sendTelegram, acknowledgeTelegram,
	verifyCallback, configureHook, inspectHook,
	normalizeEventSource, resolveNotification, listConsentForms, setTopicSubscription, readImportPage,
	replaceAdAudience, readAdAudience, deleteAdAudience, loadWarehouseTable, swapWarehouseTable,
}

func (op operation[Adapter, Request, Response]) validate(provider Provider) error {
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

func (op operation[Adapter, Request, Response]) lasts(req Request) time.Duration {
	if op.longer != nil {
		return max(op.timeout, op.longer(req))
	}
	return op.timeout
}

// run calls the adapter that registry holds.
func (op operation[Adapter, Request, Response]) run(ctx context.Context, registry *Registry, req Request) (Response, error) {
	ctx, cancel := context.WithTimeout(ctx, op.lasts(req))
	defer cancel()
	if refusal, refused, err := op.refused(ctx, req); refused {
		return refusal, err
	}
	registry.mu.RLock()
	provider := registry.providers[req.GetProviderId()]
	registry.mu.RUnlock()
	var none Adapter
	adapter := op.of(provider)
	if adapter == none || !ReadsSettings(provider.Manifest, req.GetSettingsVersion()) || (op.accepts != nil && !op.accepts(provider.Manifest, req)) {
		return op.refuse(v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER), nil
	}
	if op.complete != nil && !op.complete(provider.Manifest, req) {
		var none Response
		return none, ErrInvalidRequest
	}
	response, err := observe(ctx, registry.telemetry, req.GetProviderId(), op.name, func(ctx context.Context) (Response, error) {
		response, err := op.method(adapter, ctx, req)
		if err == nil && !op.passes(response) {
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
	ctx, cancel := context.WithTimeout(ctx, op.lasts(req))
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
	return none, true, ErrInvalidRequest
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
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 {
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

// invalidUnless is the check of an operation that tells its bad requests apart no further.
func invalidUnless[Request request](valid func(Request) bool) func(Request) v1.Diagnostic {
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
func withRefusal[Response message](response func(v1.SendOutcome, v1.Diagnostic, v1.FailureKind) Response) func(v1.Diagnostic) Response {
	return func(diagnostic v1.Diagnostic) Response {
		kind := v1.FailureKind_FAILURE_KIND_VALIDATION
		if diagnostic == v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER {
			kind = v1.FailureKind_FAILURE_KIND_UNSUPPORTED
		}
		return response(v1.SendOutcome_SEND_OUTCOME_REFUSED, diagnostic, kind)
	}
}

// withCapability is the declaration of an operation by any of the capabilities.
func withCapability(capabilities ...v1.Capability) func(*v1.ProviderManifest) bool {
	return func(manifest *v1.ProviderManifest) bool {
		return hasCapability(manifest, capabilities...)
	}
}
