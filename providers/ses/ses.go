// Package ses implements Amazon SES and SES-compatible email delivery.
package ses

import (
	"context"
	"crypto/tls"
	_ "embed"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/aws/aws-sdk-go-v2/service/sesv2/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/metrics/smithyotelmetrics"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/publichttp"
	"github.com/getsphericon/integrations/internal/sns"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"
)

//go:embed ses.png
var sesLogo string

//go:embed schema/account.json
var accountSchema string

const ID = "ses"

var regionPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)+$`)

type Adapter struct {
	client aws.HTTPClient
	sns    *sns.Verifier
}

// New guards customer-supplied endpoints against private networks by default.
// The optional client supplies the transport for controlled fixtures or operator policy.
func New(client *http.Client) integrations.Provider {
	return NewWithHTTPClient(withoutRedirects(client))
}

func withoutRedirects(client *http.Client) *http.Client {
	if client == nil {
		client = publichttp.NewClient()
	}
	copy := *client
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &copy
}

// NewWithHTTPClient constructs an adapter over a controlled fixture's SDK transport.
func NewWithHTTPClient(client aws.HTTPClient) integrations.Provider {
	return newProvider(client, sns.NewVerifier(client))
}

// NewWithCertificates takes the signing certificates of callbacks from certs, for controlled fixtures.
func NewWithCertificates(certs Certificates) integrations.Provider {
	client := withoutRedirects(nil)
	return newProvider(client, sns.NewVerifier(client).WithCertificates(certs))
}

func newProvider(client aws.HTTPClient, verifier *sns.Verifier) integrations.Provider {
	adapter := &Adapter{client: client, sns: verifier}
	return integrations.Provider{Manifest: adapter.Manifest(), Email: adapter, Callbacks: adapter, Connection: adapter}
}

// The settings of the Inbound adapters. Their names are the `adapter` setting VerifyCallback reads;
// a field marked `writeOnly` is a secret, and VerifyCallback reads it from the credentials under
// its name, with the value being retired under "previous" and the name capitalized.
const (
	// SNSAdapterSchema and EventPublishingAdapterSchema are the fields of the two adapters, which a
	// plain SMTP relay lists too.
	SNSAdapterSchema             = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["topic"],"properties":{"topic":{"type":"string","title":"SNS topic ARN","description":"The Amazon SNS topic your SES events are published to, in the form arn:aws:sns:<region>:<account>:<name>.","pattern":"^arn:aws[a-z-]*:sns:[a-z0-9-]+:\\d+:[A-Za-z0-9_-]+$"}}}`
	EventPublishingAdapterSchema = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["user","password"],"properties":{"user":{"type":"string","title":"User name","description":"The user name the events are posted with by HTTP basic auth.","minLength":1},"password":{"type":"string","title":"Password","description":"The password the events are posted with by HTTP basic auth.","writeOnly":true}}}`
)

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(sesLogo),
		ProviderId: ID, SettingsVersion: 1, SettingsVersionsRead: []uint32{1}, DisplayName: "Amazon SES",
		PeriodicSendQuota:    true,
		ReadsMailFrom:        true,
		MailFromPermission:   "ses:GetEmailIdentity",
		SendQuotaPermission:  "ses:GetAccount",
		DocumentationUrl:     "https://getsphericon.com/docs/integrations/ses",
		Description:          "Send email through Amazon SES or a compatible API and receive verified delivery feedback.",
		Maturity:             v1.Maturity_MATURITY_STABLE,
		Categories:           []*v1.Category{integrations.CategoryMessaging(), integrations.CategoryEmail()},
		RequestHeaders:       []string{"Authorization"},
		Capabilities:         []v1.Capability{v1.Capability_CAPABILITY_EMAIL_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_EMAIL_SEND},
		AccountSchemaJson:    accountSchema,
		UseSchemasJson: map[string]string{
			"CAPABILITY_EMAIL_SEND": `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["from"],"x-identity":["from"],"x-sender-name":"fromName","x-checked":["configurationSet"],"properties":{"from":{"type":"string","title":"From address"},"fromName":{"type":"string","title":"From name"},"configurationSet":{"type":"string","title":"Configuration set"}}}`,
		},
		InboundAdapters: []*v1.InboundAdapter{
			SNSInboundAdapter(),
			EventPublishingInboundAdapter(),
		},
	}
}

// sesOriginHeaders are the headers SES echoes in its event, where a Test send's origin is read from.
var sesOriginHeaders = []*v1.EchoHeader{{Name: "X-SES-MESSAGE-TAGS", Value: "sphericon-origin={origin}"}}

// SNSInboundAdapter is SES's events in an SNS notification, as an SMTP relay to SES lists it too.
func SNSInboundAdapter() *v1.InboundAdapter {
	return &v1.InboundAdapter{Name: "sns", SigningScheme: "sns-signature", SecretSchemaJson: SNSAdapterSchema, OriginHeaders: sesOriginHeaders}
}

// EventPublishingInboundAdapter is SES's event publishing posted over HTTP.
func EventPublishingInboundAdapter() *v1.InboundAdapter {
	return &v1.InboundAdapter{Name: "eventPublishing", SigningScheme: "basic-auth", SecretSchemaJson: EventPublishingAdapterSchema, OriginHeaders: sesOriginHeaders}
}

func ValidEndpoint(raw string) bool {
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Fragment == "" && u.RawQuery == ""
}

func (a *Adapter) clientFor(values map[string]string) *sesv2.Client {
	region, key, secret, endpoint := values["region"], values["accessKeyId"], values["secretAccessKey"], values["endpoint"]
	if (endpoint == "" && !regionPattern.MatchString(region)) || region == "" || key == "" || secret == "" || !ValidEndpoint(endpoint) {
		return nil
	}
	options := sesv2.Options{
		Region:      region,
		Credentials: credentials.NewStaticCredentialsProvider(key, secret, ""),
		HTTPClient:  a.client,
		Retryer: retry.NewStandard(func(o *retry.StandardOptions) {
			// Retry explicit server failures only. A missing answer may follow acceptance.
			o.Retryables = slices.Insert(o.Retryables, 0, retry.IsErrorRetryable(retry.IsErrorRetryableFunc(func(err error) aws.Ternary {
				if response, ok := errors.AsType[*smithyhttp.ResponseError](err); ok &&
					response.HTTPStatusCode() >= 500 && throttles.IsErrorThrottle(err) != aws.TrueTernary {
					return aws.UnknownTernary
				}
				return aws.FalseTernary
			})))
		}),
		MeterProvider: smithyotelmetrics.Adapt(otel.GetMeterProvider()),
	}
	if endpoint != "" {
		options.BaseEndpoint = &endpoint
	}
	// Registry telemetry records the safe outcome. The SDK tracing middleware
	// would export raw AWS error messages.
	return sesv2.New(options)
}

func (a *Adapter) SendEmail(ctx context.Context, req *v1.SendEmailRequest) (*v1.SendEmailResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.GetProviderId() != ID || req.GetSettingsVersion() != 1 {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	if len(req.GetMime()) > integrations.MaxEmailMIMEBytes {
		return refused(v1.Diagnostic_DIAGNOSTIC_MESSAGE_TOO_LARGE, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	if len(req.GetMime()) == 0 || req.GetEnvelopeFrom() == "" || len(req.GetEnvelopeTo()) == 0 {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	client := a.clientFor(req.GetCredentials())
	if client == nil {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}

	input := &sesv2.SendEmailInput{
		FromEmailAddress: new(req.GetEnvelopeFrom()),
		Destination:      &types.Destination{ToAddresses: req.GetEnvelopeTo()},
		Content:          &types.EmailContent{Raw: &types.RawMessage{Data: req.GetMime()}},
	}
	if set := req.GetSettings()["configurationSet"]; set != "" {
		input.ConfigurationSetName = &set
	}
	if req.GetSettings()["testSend"] == "true" {
		input.EmailTags = []types.MessageTag{{Name: new("sphericon-origin"), Value: new("test")}}
	}
	ctx, span := otel.Tracer("github.com/getsphericon/integrations/providers/ses").Start(ctx, "SES.SendEmail", trace.WithSpanKind(trace.SpanKindClient))
	defer span.End()
	traced, unsent := exchange.Trace(ctx)
	out, err := client.SendEmail(traced, input, func(options *sesv2.Options) {
		options.HTTPClient = tracedSend{client: options.HTTPClient}
		// Only the caller decides whether a definite refusal may be retried.
		options.Retryer = aws.NopRetryer{}
	})
	if err != nil {
		code := errorCode(err)
		span.SetStatus(codes.Error, code)
		span.SetAttributes(semconv.ErrorTypeKey.String(code))
		return classify(err, unsent()), nil
	}
	if out == nil || aws.ToString(out.MessageId) == "" {
		return unconfirmed(), nil
	}
	return &v1.SendEmailResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, MessageId: aws.ToString(out.MessageId)}, nil
}

func refused(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendEmailResponse {
	return &v1.SendEmailResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
}

func unconfirmed() *v1.SendEmailResponse {
	return &v1.SendEmailResponse{
		Outcome: v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
	}
}

var throttles = retry.IsErrorThrottles(retry.DefaultThrottles)

func classify(err error, unsent bool) *v1.SendEmailResponse {
	// Account-level refusals have generated types; every other code stays a string match below.
	if _, ok := errors.AsType[*types.AccountSuspendedException](err); ok {
		return refused(v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION)
	}
	if _, ok := errors.AsType[*types.SendingPausedException](err); ok {
		return refused(v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION)
	}
	api, isAPI := errors.AsType[smithy.APIError](err)
	if isAPI {
		text := strings.ToLower(api.ErrorMessage())
		if strings.Contains(text, "quota") && (strings.Contains(text, "daily") || strings.Contains(text, "24")) {
			return refused(v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, v1.FailureKind_FAILURE_KIND_QUOTA)
		}
		switch api.ErrorCode() {
		case "AccessDenied", "AccessDeniedException", "MailFromDomainNotVerifiedException", "NotFoundException":
			return refused(v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION)
		case "MessageRejected":
			return refused(v1.Diagnostic_DIAGNOSTIC_MESSAGE_REJECTED, v1.FailureKind_FAILURE_KIND_CONTENT)
		case "BadRequestException":
			return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, v1.FailureKind_FAILURE_KIND_VALIDATION)
		case "InternalFailure", "ServiceUnavailable", "ServiceUnavailableException":
			return refused(v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE, v1.FailureKind_FAILURE_KIND_UNSPECIFIED)
		}
		if invalidCredentials(api.ErrorCode()) {
			return refused(v1.Diagnostic_DIAGNOSTIC_SENDER_CONFIGURATION, v1.FailureKind_FAILURE_KIND_AUTHENTICATION)
		}
	}
	if throttles.IsErrorThrottle(err) == aws.TrueTernary {
		return refused(v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED)
	}
	// A client refusal is definite. A gateway error, timeout or malformed success
	// response may arrive after the Provider accepted the message.
	if response, ok := errors.AsType[*smithyhttp.ResponseError](err); ok {
		if exchange.Refuses(response.HTTPStatusCode()) {
			return refused(v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.FailureKind_FAILURE_KIND_UNSPECIFIED)
		}
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_CERTIFICATE, v1.FailureKind_FAILURE_KIND_PERMISSION)
	}
	if unsent {
		return refused(v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE, v1.FailureKind_FAILURE_KIND_UNSPECIFIED)
	}
	return unconfirmed()
}

func invalidCredentials(code string) bool {
	switch code {
	case "UnrecognizedClientException", "InvalidClientTokenId", "InvalidAccessKeyId",
		"InvalidSignatureException", "SignatureDoesNotMatch", "ExpiredTokenException":
		return true
	}
	return false
}

// errorCode is the code of a failed send as telemetry names it. The list is closed: an endpoint may
// put anything into a code, and the message of an error never leaves the adapter.
func errorCode(err error) string {
	api, ok := errors.AsType[smithy.APIError](err)
	if !ok {
		return "other"
	}
	code := api.ErrorCode()
	if _, ok := retry.DefaultThrottleErrorCodes[code]; ok || invalidCredentials(code) {
		return code
	}
	switch code {
	case "AccountSuspendedException", "SendingPausedException", "AccessDenied", "AccessDeniedException",
		"MailFromDomainNotVerifiedException", "NotFoundException", "MessageRejected", "BadRequestException",
		"InternalFailure", "ServiceUnavailable", "ServiceUnavailableException":
		return code
	}
	return "other"
}

// Only propagate the send span. SDK instrumentation can export raw provider
// errors, and baggage may contain data the endpoint should never receive.
type tracedSend struct{ client aws.HTTPClient }

func (t tracedSend) Do(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	propagation.TraceContext{}.Inject(req.Context(), propagation.HeaderCarrier(req.Header))
	return t.client.Do(req)
}
