// Package callbackkit builds direct Data source adapters from a manifest, a
// signature scheme and a JSON mapping defined in the adapter's Go package.
package callbackkit

import (
	"context"
	"net/http"
	"net/url"
	"time"
	"unicode/utf8"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
	"google.golang.org/protobuf/proto"
)

// Adapter verifies callbacks and translates them into ordered operations. Treat
// the definition and all its fields as immutable once registered.
type Adapter struct {
	// Manifest is the adapter's setup metadata. Provider adds the direct reception and the signature headers.
	Manifest      *v1.ProviderManifest
	Signature     webhookhmac.Scheme
	SecretSetting string
	Mapping       Mapping
	// ChallengeQuery, when set, enables signed GET challenges with a bounded
	// text/plain response. Use a signature scheme that authenticates the query.
	ChallengeQuery string
	// Now supplies the clock for timestamped signatures. It defaults to
	// time.Now and can be fixed when replaying signed golden fixtures.
	Now func() time.Time
}

// Provider is the adapter to register. Its manifest is a copy for callers to modify.
func (a Adapter) Provider() integrations.Provider {
	return integrations.Provider{Manifest: a.manifest(), Callbacks: a}
}

func (a Adapter) manifest() *v1.ProviderManifest {
	if a.Manifest == nil {
		return nil
	}
	manifest := proto.CloneOf(a.Manifest)
	if manifest.DataSource == nil {
		manifest.DataSource = &v1.DataSourceDefinition{}
	}
	if manifest.DataSource.ReceiveEvents == nil {
		manifest.DataSource.ReceiveEvents = &v1.EventReception{}
	}
	manifest.DataSource.ReceiveEvents.Mode = v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT
	manifest.RequestHeaders = a.Signature.RequestHeaders()
	return manifest
}

func (a Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := a.Now
	if now == nil {
		now = time.Now
	}
	if !a.Signature.Verify(req, req.GetSettings()[a.SecretSetting], now()) {
		return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}, nil
	}
	response := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
	switch req.GetMethod() {
	case http.MethodGet:
		if a.ChallengeQuery == "" || a.Signature.Input != webhookhmac.MethodQueryAndBody {
			return response, nil
		}
		address, err := url.Parse(req.GetUrl())
		if err != nil {
			return response, nil
		}
		challenge := address.Query().Get(a.ChallengeQuery)
		if challenge == "" || len(challenge) > 256 || !utf8.ValidString(challenge) {
			return response, nil
		}
		response.Result = &v1.VerifyCallbackResponse_Challenge{Challenge: &v1.CallbackChallenge{
			ContentType: "text/plain", Body: []byte(challenge),
		}}
	case http.MethodPost:
		events := a.Mapping.mapBody(req.GetBody())
		if events == nil {
			return response, nil
		}
		response.Result = &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: events}
		response.Acknowledgement = &v1.CallbackChallenge{StatusCode: http.StatusNoContent}
	default:
		return response, nil
	}
	response.Outcome = v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
	return response, nil
}
