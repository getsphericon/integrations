package integrations

import (
	"context"
	"errors"
	"io"
	"iter"
	"time"
	"unicode/utf8"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// AdAudienceExecutor keeps audiences of an advertising platform in step with lists of the caller.
type AdAudienceExecutor interface {
	// ReplaceAdAudience makes the audience hold members and nobody else. An adapter reads members to the
	// end before it changes anything at the platform, and returns the error they yield.
	ReplaceAdAudience(ctx context.Context, target *v1.AdAudienceTarget, members AdAudienceList) (*v1.ReplaceAdAudienceResponse, error)
	ReadAdAudience(context.Context, *v1.ReadAdAudienceRequest) (*v1.ReadAdAudienceResponse, error)
	DeleteAdAudience(context.Context, *v1.DeleteAdAudienceRequest) (*v1.DeleteAdAudienceResponse, error)
}

// AdAudienceList yields the people of an audience once. An error ends it and leaves the list incomplete.
type AdAudienceList = iter.Seq2[*v1.AdAudienceMember, error]

const (
	// MaxCallDuration is the longest a call of an executor lasts: a list is as long as the caller reads
	// it, and then takes one upload.
	MaxCallDuration = 15 * time.Minute

	adAudienceTimeout = 30 * time.Second
	// maxAdAudienceProgress is in bytes.
	maxAdAudienceProgress = 64 << 10
	// maxAdAudienceName is in characters.
	maxAdAudienceName = 200
	// adAudienceBatch is how many people one message of the stream carries.
	adAudienceBatch = 1000
	// maxAdIdentifier is longer than any address or number, in bytes.
	maxAdIdentifier = 320
)

func (r *Registry) ReplaceAdAudience(ctx context.Context, target *v1.AdAudienceTarget, members AdAudienceList) (*v1.ReplaceAdAudienceResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, MaxCallDuration)
	defer cancel()
	entry, executor := r.adAudiences(target)
	if executor == nil || !validAdAudienceCall(target) {
		return unsupportedAdAudience(), nil
	}
	list := &trackedList{members: sendable(members)}
	response, err := observeProviderCall(ctx, r, entry, "ReplaceAdAudience", target,
		func(ctx context.Context, target *v1.AdAudienceTarget) (*v1.ReplaceAdAudienceResponse, error) {
			return executor.ReplaceAdAudience(ctx, target, list.all)
		})
	// The caller's own error goes back to it, whatever the adapter made of it.
	if list.err != nil {
		return nil, list.err
	}
	if err != nil {
		return nil, safeOperationError(err)
	}
	if !validAdAudienceReplacement(response) || (response.GetIssue() == nil && !list.read) {
		return nil, errExecutorOperation
	}
	return response, nil
}

func (r *Registry) ReadAdAudience(ctx context.Context, req *v1.ReadAdAudienceRequest) (*v1.ReadAdAudienceResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, adAudienceTimeout)
	defer cancel()
	entry, executor := r.adAudiences(req)
	if executor == nil || !validAdAudienceRequest(req) {
		return &v1.ReadAdAudienceResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	response, err := observeProviderCall(ctx, r, entry, "ReadAdAudience", req, executor.ReadAdAudience)
	if err != nil {
		return nil, safeOperationError(err)
	}
	if !validAdAudienceReading(response) {
		return nil, errExecutorOperation
	}
	return response, nil
}

func (r *Registry) DeleteAdAudience(ctx context.Context, req *v1.DeleteAdAudienceRequest) (*v1.DeleteAdAudienceResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, adAudienceTimeout)
	defer cancel()
	entry, executor := r.adAudiences(req)
	if executor == nil || !validAdAudienceRequest(req) {
		return &v1.DeleteAdAudienceResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	response, err := observeProviderCall(ctx, r, entry, "DeleteAdAudience", req, executor.DeleteAdAudience)
	if err != nil {
		return nil, safeOperationError(err)
	}
	if response == nil {
		return nil, errExecutorOperation
	}
	return response, nil
}

// adAudiences is the Provider of req, with no executor when it keeps no audiences or does not read the
// settings of req.
func (r *Registry) adAudiences(req interface {
	GetProviderId() string
	GetSettingsVersion() uint32
},
) (registration, AdAudienceExecutor) {
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	executor, ok := entry.provider.(AdAudienceExecutor)
	if !ok || entry.manifest.GetAdAudiences() == nil || !ReadsSettings(entry.manifest, req.GetSettingsVersion()) {
		return entry, nil
	}
	return entry, executor
}

// sendable is members as every executor takes them. An identifier that no message of the contract can
// carry is left out, so that one bad record does not keep the rest of the list from the platform. Each
// person is a copy, since the caller may use one value for all.
func sendable(members AdAudienceList) AdAudienceList {
	identifier := func(value string) string {
		if len(value) > maxAdIdentifier || !utf8.ValidString(value) {
			return ""
		}
		return value
	}
	return func(yield func(*v1.AdAudienceMember, error) bool) {
		for member, err := range members {
			if err != nil {
				yield(nil, err)
				return
			}
			if !yield(&v1.AdAudienceMember{Email: identifier(member.GetEmail()), Phone: identifier(member.GetPhone())}, nil) {
				return
			}
		}
	}
}

// trackedList knows whether a list was read to its end and the error that ended it before.
type trackedList struct {
	members AdAudienceList
	read    bool
	err     error
}

func (l *trackedList) all(yield func(*v1.AdAudienceMember, error) bool) {
	for member, err := range l.members {
		if err != nil {
			l.err = err
			yield(nil, err)
			return
		}
		if !yield(member, nil) {
			return
		}
	}
	l.read = true
}

func (r *remote) ReplaceAdAudience(ctx context.Context, target *v1.AdAudienceTarget, members AdAudienceList) (*v1.ReplaceAdAudienceResponse, error) {
	// Canceling the stream is what tells the server that a list broke off.
	ctx, cancel := context.WithTimeout(ctx, MaxCallDuration)
	defer cancel()
	if !validAdAudienceCall(target) {
		return unsupportedAdAudience(), nil
	}
	stream, err := r.client.ReplaceAdAudience(ctx)
	if err != nil {
		return nil, safeRPCError(err)
	}
	if err := sendAdAudience(stream, target, members); err != nil {
		return nil, err
	}
	response, err := stream.CloseAndRecv()
	if err != nil {
		return nil, safeRPCError(err)
	}
	if !validAdAudienceReplacement(response) {
		return nil, errExecutorOperation
	}
	return response, nil
}

// sendAdAudience streams the list until the server has answered, which it may do before the end to
// refuse it.
func sendAdAudience(stream grpc.ClientStreamingClient[v1.ReplaceAdAudienceRequest, v1.ReplaceAdAudienceResponse], target *v1.AdAudienceTarget, members AdAudienceList) error {
	answered := false
	send := func(message *v1.ReplaceAdAudienceRequest) error {
		err := stream.Send(message)
		if errors.Is(err, io.EOF) {
			answered = true
			return nil
		}
		if err != nil {
			return safeRPCError(err)
		}
		return nil
	}
	if err := send(&v1.ReplaceAdAudienceRequest{Part: &v1.ReplaceAdAudienceRequest_Target{Target: target}}); err != nil || answered {
		return err
	}
	batch := make([]*v1.AdAudienceMember, 0, adAudienceBatch)
	flush := func() error {
		err := send(&v1.ReplaceAdAudienceRequest{Part: &v1.ReplaceAdAudienceRequest_Members{Members: &v1.AdAudienceMembers{Items: batch}}})
		batch = batch[:0]
		return err
	}
	for member, err := range sendable(members) {
		if err != nil {
			return err
		}
		if batch = append(batch, member); len(batch) < adAudienceBatch {
			continue
		}
		if err := flush(); err != nil || answered {
			return err
		}
	}
	if len(batch) == 0 {
		return nil
	}
	return flush()
}

func (r *remote) ReadAdAudience(ctx context.Context, req *v1.ReadAdAudienceRequest) (*v1.ReadAdAudienceResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, adAudienceTimeout)
	defer cancel()
	if !validAdAudienceRequest(req) {
		return &v1.ReadAdAudienceResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	response, err := r.client.ReadAdAudience(ctx, req)
	if err != nil {
		return nil, safeRPCError(err)
	}
	if !validAdAudienceReading(response) {
		return nil, errExecutorOperation
	}
	return response, nil
}

func (r *remote) DeleteAdAudience(ctx context.Context, req *v1.DeleteAdAudienceRequest) (*v1.DeleteAdAudienceResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, adAudienceTimeout)
	defer cancel()
	if !validAdAudienceRequest(req) {
		return &v1.DeleteAdAudienceResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	response, err := r.client.DeleteAdAudience(ctx, req)
	if err != nil {
		return nil, safeRPCError(err)
	}
	return response, nil
}

func (s *server) ReplaceAdAudience(stream grpc.ClientStreamingServer[v1.ReplaceAdAudienceRequest, v1.ReplaceAdAudienceResponse]) error {
	first, err := stream.Recv()
	if err != nil {
		return serverError(err)
	}
	executor, ok := s.executor.(AdAudienceExecutor)
	if !ok || first.GetTarget() == nil {
		return stream.SendAndClose(unsupportedAdAudience())
	}
	response, err := executor.ReplaceAdAudience(stream.Context(), first.GetTarget(), receivedAdAudience(stream))
	if err != nil {
		return serverError(err)
	}
	return stream.SendAndClose(response)
}

// receivedAdAudience is the list of a stream, whose end is the client's own.
func receivedAdAudience(stream grpc.ClientStreamingServer[v1.ReplaceAdAudienceRequest, v1.ReplaceAdAudienceResponse]) AdAudienceList {
	return func(yield func(*v1.AdAudienceMember, error) bool) {
		for {
			message, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				return
			}
			if err == nil && message.GetMembers() == nil {
				err = errExecutorOperation
			}
			if err != nil {
				yield(nil, err)
				return
			}
			for _, member := range message.GetMembers().GetItems() {
				if !yield(member, nil) {
					return
				}
			}
		}
	}
}

func (s *server) ReadAdAudience(ctx context.Context, req *v1.ReadAdAudienceRequest) (*v1.ReadAdAudienceResponse, error) {
	executor, ok := s.executor.(AdAudienceExecutor)
	if !ok {
		return &v1.ReadAdAudienceResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	response, err := executor.ReadAdAudience(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return response, nil
}

func (s *server) DeleteAdAudience(ctx context.Context, req *v1.DeleteAdAudienceRequest) (*v1.DeleteAdAudienceResponse, error) {
	executor, ok := s.executor.(AdAudienceExecutor)
	if !ok {
		return &v1.DeleteAdAudienceResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	response, err := executor.DeleteAdAudience(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return response, nil
}

func validateAdAudiences(provider Provider, manifest *v1.ProviderManifest) error {
	if manifest.GetAdAudiences() == nil {
		return nil
	}
	if _, ok := provider.(AdAudienceExecutor); !ok {
		return errors.New("missing operations for ad audiences")
	}
	if _, ok := provider.(ConnectionChecker); !ok || (manifest.GetOauth() == nil && manifest.GetAccountSchemaJson() == "") {
		return errors.New("ad audiences require an account that can be checked")
	}
	return nil
}

type adAudienceRequest interface {
	proto.Message
	GetProviderId() string
	GetSettingsVersion() uint32
	GetAccountId() string
	GetExternalId() string
	GetName() string
}

func validAdAudienceRequest(req adAudienceRequest) bool {
	return validAdAudienceCall(req) && req.GetExternalId() != ""
}

func validAdAudienceCall(req adAudienceRequest) bool {
	progress := ""
	if reading, ok := req.(interface{ GetProgress() string }); ok {
		progress = reading.GetProgress()
	}
	// The progress has a bound of its own, beside that of the rest of the request.
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 || req.GetAccountId() == "" ||
		len(progress) > maxAdAudienceProgress || proto.Size(req)-len(progress) > 32<<10 ||
		req.GetName() == "" || utf8.RuneCountInString(req.GetName()) > maxAdAudienceName {
		return false
	}
	_, err := proto.Marshal(req)
	return err == nil
}

// validAdAudienceReplacement refuses an answer that leaves unsaid what became of the audience.
func validAdAudienceReplacement(response *v1.ReplaceAdAudienceResponse) bool {
	if response == nil || response.GetMembersSent() < 0 || len(response.GetProgress()) > maxAdAudienceProgress {
		return false
	}
	if response.GetIssue() != nil {
		return true
	}
	switch response.GetState() {
	case v1.AdAudienceState_AD_AUDIENCE_STATE_UNSPECIFIED:
		return false
	case v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL, v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING:
		return true
	default:
		return response.GetExternalId() != ""
	}
}

func validAdAudienceReading(response *v1.ReadAdAudienceResponse) bool {
	return response != nil && len(response.GetProgress()) <= maxAdAudienceProgress &&
		(response.GetIssue() != nil ||
			response.GetState() != v1.AdAudienceState_AD_AUDIENCE_STATE_UNSPECIFIED)
}

func unsupportedAdAudience() *v1.ReplaceAdAudienceResponse {
	return &v1.ReplaceAdAudienceResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}
}
