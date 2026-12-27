package integrations

import (
	"context"
	"net/url"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// MobilePushExecutor sends one notification to a person's apps through a push service. An execution
// error leaves acceptance unknown. Callers must not replay such a request.
type MobilePushExecutor interface {
	SendMobilePush(context.Context, *v1.SendMobilePushRequest) (*v1.SendMobilePushResponse, error)
}

var sendMobilePush = operation[MobilePushExecutor, *v1.SendMobilePushRequest, *v1.SendMobilePushResponse]{
	name: "SendMobilePush", timeout: sendTimeout,
	of:     func(p Provider) MobilePushExecutor { return p.MobilePush },
	method: MobilePushExecutor.SendMobilePush, rpc: v1.ExecutorV6ServiceClient.SendMobilePush,
	declared: withCapability(v1.Capability_CAPABILITY_MOBILE_PUSH_SEND),
	refuse: withRefusal(func(outcome v1.SendOutcome, diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendMobilePushResponse {
		return &v1.SendMobilePushResponse{Outcome: outcome, Diagnostic: diagnostic, FailureKind: kind}
	}),
	check: invalidUnless(func(req *v1.SendMobilePushRequest) bool {
		return req.GetTo() != "" && req.GetTitle() != "" && req.GetText() != "" &&
			validPushLink(req.GetLink()) && validPushImage(req.GetImageUrl())
	}),
}

func (r *Registry) SendMobilePush(ctx context.Context, req *v1.SendMobilePushRequest) (*v1.SendMobilePushResponse, error) {
	return sendMobilePush.run(ctx, r, req)
}

func (r *remote) SendMobilePush(ctx context.Context, req *v1.SendMobilePushRequest) (*v1.SendMobilePushResponse, error) {
	return sendMobilePush.call(ctx, r, req)
}

func (s *server) SendMobilePush(ctx context.Context, req *v1.SendMobilePushRequest) (*v1.SendMobilePushResponse, error) {
	return sendMobilePush.serve(ctx, s.executor, req)
}

// validPushLink takes an https address or a deep link of the app's own scheme.
func validPushLink(raw string) bool {
	if raw == "" {
		return true
	}
	link, err := url.Parse(raw)
	if err != nil {
		return false
	}
	switch link.Scheme {
	case "https":
		return link.Host != ""
	case "", "http", "javascript", "data", "file":
		return false
	default:
		return true
	}
}

func validPushImage(raw string) bool {
	if raw == "" {
		return true
	}
	image, err := url.Parse(raw)
	return err == nil && image.Scheme == "https" && image.Host != ""
}
