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
	// it, and then takes one upload. A load of a Warehouse feed is bounded by it too.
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

// replaceAdAudience has no method and no RPC of its own: both take a list beside the request, which the
// three callers below add.
var replaceAdAudience = operation[AdAudienceExecutor, *v1.AdAudienceTarget, *v1.ReplaceAdAudienceResponse]{
	name: "ReplaceAdAudience", timeout: MaxCallDuration,
	of:       func(p Provider) AdAudienceExecutor { return p.AdAudiences },
	declared: declaresAdAudiences,
	refuse: withIssue(func(issue *v1.Issue) *v1.ReplaceAdAudienceResponse {
		return &v1.ReplaceAdAudienceResponse{Issue: issue}
	}),
	check: invalidUnless(func(target *v1.AdAudienceTarget) bool { return namesAdAudience(target) }),
	sound: validAdAudienceReplacement,
}

var readAdAudience = operation[AdAudienceExecutor, *v1.ReadAdAudienceRequest, *v1.ReadAdAudienceResponse]{
	name: "ReadAdAudience", timeout: adAudienceTimeout,
	of:     func(p Provider) AdAudienceExecutor { return p.AdAudiences },
	method: AdAudienceExecutor.ReadAdAudience, rpc: v1.ExecutorV6ServiceClient.ReadAdAudience,
	declared: declaresAdAudiences,
	refuse:   withIssue(func(issue *v1.Issue) *v1.ReadAdAudienceResponse { return &v1.ReadAdAudienceResponse{Issue: issue} }),
	check: invalidUnless(func(req *v1.ReadAdAudienceRequest) bool {
		return namesAdAudience(req) && req.GetExternalId() != "" && len(req.GetProgress()) <= maxAdAudienceProgress
	}),
	sound: validAdAudienceReading,
}

var deleteAdAudience = operation[AdAudienceExecutor, *v1.DeleteAdAudienceRequest, *v1.DeleteAdAudienceResponse]{
	name: "DeleteAdAudience", timeout: adAudienceTimeout,
	of:     func(p Provider) AdAudienceExecutor { return p.AdAudiences },
	method: AdAudienceExecutor.DeleteAdAudience, rpc: v1.ExecutorV6ServiceClient.DeleteAdAudience,
	declared: declaresAdAudiences,
	refuse:   withIssue(func(issue *v1.Issue) *v1.DeleteAdAudienceResponse { return &v1.DeleteAdAudienceResponse{Issue: issue} }),
	check:    invalidUnless(func(req *v1.DeleteAdAudienceRequest) bool { return namesAdAudience(req) && req.GetExternalId() != "" }),
}

func declaresAdAudiences(manifest *v1.ProviderManifest) bool { return manifest.GetAdAudiences() != nil }

func (r *Registry) ReplaceAdAudience(ctx context.Context, target *v1.AdAudienceTarget, members AdAudienceList) (*v1.ReplaceAdAudienceResponse, error) {
	list := &trackedList{members: sendable(members)}
	op := replaceAdAudience
	op.method = func(executor AdAudienceExecutor, ctx context.Context, target *v1.AdAudienceTarget) (*v1.ReplaceAdAudienceResponse, error) {
		response, err := executor.ReplaceAdAudience(ctx, target, list.all)
		if err == nil && response.GetIssue() == nil && !list.read {
			return nil, errExecutorOperation
		}
		return response, err
	}
	response, err := op.run(ctx, r, target)
	// The caller's own error goes back to it, whatever the adapter made of it.
	if list.err != nil {
		return nil, list.err
	}
	return response, err
}

func (r *Registry) ReadAdAudience(ctx context.Context, req *v1.ReadAdAudienceRequest) (*v1.ReadAdAudienceResponse, error) {
	return readAdAudience.run(ctx, r, req)
}

func (r *remote) ReadAdAudience(ctx context.Context, req *v1.ReadAdAudienceRequest) (*v1.ReadAdAudienceResponse, error) {
	return readAdAudience.call(ctx, r, req)
}

func (s *server) ReadAdAudience(ctx context.Context, req *v1.ReadAdAudienceRequest) (*v1.ReadAdAudienceResponse, error) {
	return readAdAudience.serve(ctx, s.executor, req)
}

func (r *Registry) DeleteAdAudience(ctx context.Context, req *v1.DeleteAdAudienceRequest) (*v1.DeleteAdAudienceResponse, error) {
	return deleteAdAudience.run(ctx, r, req)
}

func (r *remote) DeleteAdAudience(ctx context.Context, req *v1.DeleteAdAudienceRequest) (*v1.DeleteAdAudienceResponse, error) {
	return deleteAdAudience.call(ctx, r, req)
}

func (s *server) DeleteAdAudience(ctx context.Context, req *v1.DeleteAdAudienceRequest) (*v1.DeleteAdAudienceResponse, error) {
	return deleteAdAudience.serve(ctx, s.executor, req)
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
	list := &trackedList{members: sendable(members)}
	op := replaceAdAudience
	op.rpc = func(client v1.ExecutorV6ServiceClient, ctx context.Context, target *v1.AdAudienceTarget, options ...grpc.CallOption) (*v1.ReplaceAdAudienceResponse, error) {
		// The context ends with the call, which cancels the stream: that tells the server that a list broke off.
		stream, err := client.ReplaceAdAudience(ctx, options...)
		if err != nil {
			return nil, err
		}
		if err := sendAdAudience(stream, target, list.all); err != nil {
			return nil, err
		}
		return stream.CloseAndRecv()
	}
	response, err := op.call(ctx, r, target)
	if list.err != nil {
		return nil, list.err
	}
	return response, err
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
		return err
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
	for member, err := range members {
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

func (s *server) ReplaceAdAudience(stream grpc.ClientStreamingServer[v1.ReplaceAdAudienceRequest, v1.ReplaceAdAudienceResponse]) error {
	first, err := stream.Recv()
	if err != nil {
		return serverError(err)
	}
	op := replaceAdAudience
	op.method = func(executor AdAudienceExecutor, ctx context.Context, target *v1.AdAudienceTarget) (*v1.ReplaceAdAudienceResponse, error) {
		return executor.ReplaceAdAudience(ctx, target, receivedAdAudience(stream))
	}
	response, err := op.serve(stream.Context(), s.executor, first.GetTarget())
	if err != nil {
		return err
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

func validateAdAudiences(manifest *v1.ProviderManifest) error {
	if declaresAdAudiences(manifest) && manifest.GetOauth() == nil && manifest.GetAccountSchemaJson() == "" {
		return errors.New("ad audiences require an account that can be checked")
	}
	return nil
}

// namesAdAudience tells whether a request names its account and its audience.
func namesAdAudience(req interface {
	GetAccountId() string
	GetName() string
},
) bool {
	return req.GetAccountId() != "" && req.GetName() != "" && utf8.RuneCountInString(req.GetName()) <= maxAdAudienceName
}

// validAdAudienceReplacement refuses an answer that leaves unsaid what became of the audience.
func validAdAudienceReplacement(response *v1.ReplaceAdAudienceResponse) bool {
	if response.GetMembersSent() < 0 || len(response.GetProgress()) > maxAdAudienceProgress {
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
	return len(response.GetProgress()) <= maxAdAudienceProgress &&
		(response.GetIssue() != nil ||
			response.GetState() != v1.AdAudienceState_AD_AUDIENCE_STATE_UNSPECIFIED)
}
