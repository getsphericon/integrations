// Package awssms implements AWS End User Messaging SMS sending, delivery events and replies.
package awssms

import (
	"context"
	_ "embed"
	"errors"
	"net/http"
	"regexp"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/pinpointsmsvoicev2"
	"github.com/aws/aws-sdk-go-v2/service/pinpointsmsvoicev2/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/sns"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

//go:embed awssms.png
var logo []byte

//go:embed schema/account.json
var accountSchema string

//go:embed schema/sms-send.json
var smsSchema string

const ID = "aws-sms"

var (
	regionName       = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)+$`)
	phone            = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	origination      = regexp.MustCompile(`^[A-Za-z0-9_:/+-]{1,256}$`)
	configurationSet = regexp.MustCompile(`^[A-Za-z0-9_:/-]{1,256}$`)
)

type Adapter struct {
	client bounded
	sns    *sns.Verifier
}

// New creates an adapter for the AWS APIs.
func New(client *http.Client) integrations.Provider {
	client = withoutRedirects(client)
	return newProvider(client, sns.NewVerifier(client))
}

func withoutRedirects(client *http.Client) *http.Client {
	if client == nil {
		client = http.DefaultClient
	}
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c
}

// NewWithCertificates takes the signing certificates of callbacks from certs, for controlled fixtures.
func NewWithCertificates(certs Certificates) integrations.Provider {
	client := withoutRedirects(nil)
	return newProvider(client, sns.NewVerifier(client).WithCertificates(certs))
}

func newProvider(client *http.Client, verifier *sns.Verifier) integrations.Provider {
	adapter := &Adapter{client: bounded{client}, sns: verifier}
	return integrations.Provider{Manifest: adapter.Manifest(), SMS: adapter, Callbacks: adapter, Connection: adapter}
}

// bounded caps what the SDK reads of a response.
type bounded struct{ client *http.Client }

func (b bounded) Do(req *http.Request) (*http.Response, error) {
	resp, err := b.client.Do(req)
	if err == nil {
		resp.Body = http.MaxBytesReader(nil, resp.Body, 512<<10)
	}
	return resp, err
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    logo,
		ProviderId: ID, DisplayName: "AWS End User Messaging SMS", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Description:          "Send SMS and receive delivery reports and replies from your AWS account.",
		DocumentationUrl:     "https://getsphericon.com/docs/integrations/aws-sms",
		Maturity:             v1.Maturity_MATURITY_BETA,
		Categories:           []*v1.Category{integrations.CategoryMessaging(), integrations.CategorySMS()},
		Capabilities:         []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		AccountSchemaJson:    accountSchema,
		UseSchemasJson:       map[string]string{v1.Capability_CAPABILITY_SMS_SEND.String(): smsSchema},
		SetupSections: []*v1.SetupSection{
			{Title: "Prepare a sender", Body: "In the AWS End User Messaging SMS console, in your region, request a phone number or sender ID. A new account is in the SMS sandbox and sends only to verified destination numbers: verify yours, or request production access."},
			{Title: "Create an access key", Body: "In IAM, create a user whose policy allows sms-voice:SendTextMessage and sms-voice:DescribeAccountAttributes, then create an access key for it."},
			{Title: "Create a topic", Body: "In Amazon SNS, create a standard topic in the same region and copy its ARN. Its access policy must let the service sms-voice.amazonaws.com call sns:Publish. A topic encrypted with your own KMS key needs that service in the key policy too."},
			{Title: "Publish delivery events", Body: "In the AWS End User Messaging SMS console, create a configuration set and add an Amazon SNS event destination with all SMS events and your topic. Enter the configuration set's name on the sender. It is required: AWS publishes delivery events only through it."},
			{Title: "Receive replies", Body: "On the phone number's Two-way SMS tab, enable two-way messages with Amazon SNS and choose the same topic. For a phone pool, do it on the pool. Sender IDs and some countries have no replies. AWS answers STOP and HELP itself, opts out a person who replies STOP and refuses later messages to them, but does not pass those replies on. To receive them, choose Enable self-managed opt-out on the Opt-out list tab: AWS then neither answers them nor stops messages to the person."},
			{Title: "Subscribe the callback URL", Body: "In Amazon SNS, create a subscription of the topic with the protocol HTTPS and the callback URL of the sender as its endpoint. Leave raw message delivery off. The subscription is confirmed automatically."},
		},
	}
}

// options are what both AWS clients are built from, or false when the credentials cannot sign a
// call. Nothing is read from the environment.
func options(values map[string]string) (string, aws.CredentialsProvider, bool) {
	region, key, secret := values["region"], values["accessKeyId"], values["secretAccessKey"]
	if !regionName.MatchString(region) || key == "" || secret == "" {
		return "", nil, false
	}
	return region, credentials.NewStaticCredentialsProvider(key, secret, ""), true
}

func (a *Adapter) smsClient(region string, provider aws.CredentialsProvider) *pinpointsmsvoicev2.Client {
	// The SDK gets no tracer or meter provider: its spans would export raw AWS error messages, and
	// its metrics the code as the endpoint returned it.
	return pinpointsmsvoicev2.New(pinpointsmsvoicev2.Options{
		Region: region, Credentials: provider, HTTPClient: a.client,
		// A send has no idempotency token, so a lost answer must not send again.
		Retryer: aws.NopRetryer{},
	})
}

func (a *Adapter) SendSMS(ctx context.Context, req *v1.SendSMSRequest) (*v1.SendSMSResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	settings := req.GetSettings()
	messageType := types.MessageType(settings["messageType"])
	if messageType == "" {
		messageType = types.MessageTypePromotional
	}
	region, provider, ok := options(req.GetAccount().GetCredentials().GetValues())
	if !ok || req.GetAccount().GetSettingsVersion() != 1 || !origination.MatchString(settings["originationIdentity"]) ||
		!configurationSet.MatchString(settings["configurationSet"]) ||
		(messageType != types.MessageTypePromotional && messageType != types.MessageTypeTransactional) ||
		!phone.MatchString(req.GetTo()) || req.GetBody() == "" {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}

	ctx, span := otel.Tracer("github.com/getsphericon/integrations/providers/awssms").Start(ctx, "AWSSMS.SendTextMessage", trace.WithSpanKind(trace.SpanKindClient))
	defer span.End()
	traced, unsent := exchange.Trace(ctx)
	out, err := a.smsClient(region, provider).SendTextMessage(traced, &pinpointsmsvoicev2.SendTextMessageInput{
		DestinationPhoneNumber: new(req.GetTo()),
		OriginationIdentity:    new(settings["originationIdentity"]),
		MessageBody:            new(req.GetBody()),
		MessageType:            messageType,
		ConfigurationSetName:   new(settings["configurationSet"]),
	}, func(o *pinpointsmsvoicev2.Options) { o.HTTPClient = tracedSend{o.HTTPClient} })
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		if unsent() {
			return refused(v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE, v1.FailureKind_FAILURE_KIND_UNSPECIFIED), nil
		}
		// Throttling and most other refusals come as status 400, so the exception type decides.
		// A server error, a redirect or no answer may follow acceptance.
		if response, ok := errors.AsType[*smithyhttp.ResponseError](err); ok {
			if exchange.Refuses(response.HTTPStatusCode()) {
				kind := refusalKind(err)
				return refused(diagnostic(kind), kind), nil
			}
		}
		return unconfirmed(), nil
	}
	if aws.ToString(out.MessageId) == "" {
		return unconfirmed(), nil
	}
	return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, MessageId: aws.ToString(out.MessageId)}, nil
}

func refused(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendSMSResponse {
	return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
}

func unconfirmed() *v1.SendSMSResponse {
	return &v1.SendSMSResponse{
		Outcome:    v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED,
		Diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
	}
}

// refusalKind classifies a refused send by the exception and its Reason.
// https://docs.aws.amazon.com/pinpoint/latest/apireference_smsvoicev2/API_SendTextMessage.html
func refusalKind(err error) v1.FailureKind {
	if conflict, ok := errors.AsType[*types.ConflictException](err); ok {
		switch conflict.Reason {
		case types.ConflictExceptionReasonDestinationPhoneNumberOptedOut:
			return v1.FailureKind_FAILURE_KIND_OPTED_OUT
		// Not verified is the sandbox's refusal. Verified numbers are still sent to, so it must not
		// hold the sender.
		case types.ConflictExceptionReasonDestinationPhoneNumberNotVerified,
			types.ConflictExceptionReasonDestinationCountryBlockedByProtectConfiguration,
			types.ConflictExceptionReasonDestinationPhoneNumberBlockedByProtectNumberOverride:
			return v1.FailureKind_FAILURE_KIND_DESTINATION
		case types.ConflictExceptionReasonResourceNotActive:
			return v1.FailureKind_FAILURE_KIND_PERMISSION
		}
		return v1.FailureKind_FAILURE_KIND_UNSPECIFIED
	}
	if validation, ok := errors.AsType[*types.ValidationException](err); ok {
		switch validation.Reason {
		// A sender ID is registered and supported country by country.
		case types.ValidationExceptionReasonDestinationCountryBlocked,
			types.ValidationExceptionReasonCountryNotEnabled,
			types.ValidationExceptionReasonInternationalSendingNotSupported,
			types.ValidationExceptionReasonInvalidIdentityForDestinationCountry,
			types.ValidationExceptionReasonSenderIdNotSupported,
			types.ValidationExceptionReasonSenderIdNotRegistered,
			types.ValidationExceptionReasonSenderIdRequiresRegistration:
			return v1.FailureKind_FAILURE_KIND_DESTINATION
		}
		return v1.FailureKind_FAILURE_KIND_VALIDATION
	}
	if quota, ok := errors.AsType[*types.ServiceQuotaExceededException](err); ok {
		if quota.Reason == types.ServiceQuotaExceededExceptionReasonDailyDestinationCallLimit {
			return v1.FailureKind_FAILURE_KIND_DESTINATION
		}
		return v1.FailureKind_FAILURE_KIND_QUOTA
	}
	if _, ok := errors.AsType[*types.ResourceNotFoundException](err); ok {
		return v1.FailureKind_FAILURE_KIND_PERMISSION
	}
	switch {
	case invalidCredentials(err):
		return v1.FailureKind_FAILURE_KIND_AUTHENTICATION
	case accessDenied(err):
		return v1.FailureKind_FAILURE_KIND_PERMISSION
	case throttled(err):
		return v1.FailureKind_FAILURE_KIND_THROTTLED
	}
	return v1.FailureKind_FAILURE_KIND_UNSPECIFIED
}

func errorCode(err error) string {
	if api, ok := errors.AsType[smithy.APIError](err); ok {
		return api.ErrorCode()
	}
	return ""
}

func invalidCredentials(err error) bool {
	switch errorCode(err) {
	case "UnrecognizedClientException", "InvalidClientTokenId", "InvalidAccessKeyId",
		"InvalidSignatureException", "SignatureDoesNotMatch", "ExpiredTokenException":
		return true
	}
	return false
}

func accessDenied(err error) bool {
	code := errorCode(err)
	return code == "AccessDeniedException" || code == "AccessDenied"
}

var throttles = retry.IsErrorThrottles(retry.DefaultThrottles)

func throttled(err error) bool { return throttles.IsErrorThrottle(err) == aws.TrueTernary }

func diagnostic(kind v1.FailureKind) v1.Diagnostic {
	switch kind {
	case v1.FailureKind_FAILURE_KIND_AUTHENTICATION:
		return v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED
	case v1.FailureKind_FAILURE_KIND_PERMISSION:
		return v1.Diagnostic_DIAGNOSTIC_FORBIDDEN
	case v1.FailureKind_FAILURE_KIND_QUOTA:
		return v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED
	case v1.FailureKind_FAILURE_KIND_THROTTLED:
		return v1.Diagnostic_DIAGNOSTIC_THROTTLED
	default:
		return v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED
	}
}

// Only propagate the send span: baggage may contain data the endpoint should never receive.
type tracedSend struct{ client pinpointsmsvoicev2.HTTPClient }

func (t tracedSend) Do(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	propagation.TraceContext{}.Inject(req.Context(), propagation.HeaderCarrier(req.Header))
	return t.client.Do(req)
}
