package ses_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"math/big"
	"net/http"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/ses"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

// published is an event as the event publishing of SES posts it, with the user and the password.
func published(user, password string, event object) *v1.VerifyCallbackRequest {
	basic := &http.Request{Header: http.Header{}}
	basic.SetBasicAuth(user, password)
	return &v1.VerifyCallbackRequest{
		Account:  accountOf(map[string]string{"user": user, "password": password}),
		Method:   http.MethodPost,
		Settings: map[string]string{"adapter": "eventPublishing"},
		Headers:  []*v1.CallbackHeader{{Name: "Authorization", Values: [][]byte{[]byte(basic.Header.Get("Authorization"))}}},
		Body:     []byte(jsontest.Of(object{"id": "evt", "detail": event})),
	}
}

func eventOf(kind, field string, detail object) object {
	return object{"mail": object{"source": "hi@example.com", "messageId": "msg"}, "eventType": kind, field: detail}
}

func complaint() object {
	return eventOf("Complaint", "complaint", object{"complainedRecipients": list{object{"emailAddress": "Member@example.com"}}})
}

// noticed is the answer to a callback about the message msg to member@example.com.
func noticed(status v1.DeliveryStatus, details *v1.EmailDeliveryDetails) *v1.VerifyCallbackResponse {
	details.SendingDomain = "example.com"
	return &v1.VerifyCallbackResponse{
		Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result: &v1.VerifyCallbackResponse_Notices{Notices: &v1.DeliveryNotices{Notices: []*v1.DeliveryNotice{{
			EventId: "evt", MessageId: "msg", Destination: "member@example.com", Status: status, Email: details,
		}}}},
	}
}

// eachCallback gives the answer to a callback by the adapter embedded and over gRPC.
func eachCallback(t *testing.T, provider integrations.Provider, run func(t *testing.T, verify func(*v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			executor := executorOf(t, mode, provider)
			run(t, func(request *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
				t.Helper()
				response, err := executor.VerifyCallback(t.Context(), request)
				require.NoError(t, err)
				return response
			})
		})
	}
}

var unauthentic = &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}

func TestSESReports(t *testing.T) {
	password := rand.Text()
	for name, tc := range map[string]struct {
		event object
		want  *v1.VerifyCallbackResponse
	}{
		"a bounce": {
			eventOf("Bounce", "bounce", object{"bounceType": "Permanent", "bouncedRecipients": list{
				object{"emailAddress": "Member@example.com", "status": "5.1.1"},
			}}),
			noticed(v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED, &v1.EmailDeliveryDetails{HardBounce: true, EnhancedStatusCode: "5.1.1"}),
		},
		"a complaint": {complaint(), noticed(v1.DeliveryStatus_DELIVERY_STATUS_COMPLAINT, &v1.EmailDeliveryDetails{})},
	} {
		t.Run(name, func(t *testing.T) {
			eachCallback(t, ses.New(nil), func(t *testing.T, verify func(*v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse) {
				request := published("user", password, tc.event)
				assert.Empty(t, cmp.Diff(tc.want, verify(request), protocmp.Transform()))
				request.Headers = nil
				assert.Empty(t, cmp.Diff(unauthentic, verify(request), protocmp.Transform()))
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, tc := range map[string]struct {
		user, password string
		saved          map[string]string
	}{
		"no credentials":    {"", "", nil},
		"an empty user":     {"", "secret", map[string]string{"user": "", "password": "secret"}},
		"an empty password": {"user", "", map[string]string{"user": "user", "password": ""}},
		// Nothing stands for the password in use before, which a callback may carry too.
		"no previous password": {"user", "", map[string]string{"user": "user", "password": "secret"}},
	} {
		t.Run(name, func(t *testing.T) {
			eachCallback(t, ses.New(nil), func(t *testing.T, verify func(*v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse) {
				request := published(tc.user, tc.password, complaint())
				request.Account = accountOf(tc.saved)
				assert.Empty(t, cmp.Diff(unauthentic, verify(request), protocmp.Transform()))
			})
		})
	}
}

// signer signs the messages of SNS and holds the certificate that proves it.
type signer struct {
	key         *rsa.PrivateKey
	certificate *x509.Certificate
}

func newSigner(t *testing.T) *signer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	certificate, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &signer{key, certificate}
}

func (s *signer) Certificate(context.Context, string) (*x509.Certificate, error) {
	return s.certificate, nil
}

// notification is a complaint in a message of the topic.
func (s *signer) notification(t *testing.T, topic string) *v1.VerifyCallbackRequest {
	t.Helper()
	message, at := jsontest.Of(complaint()), "2026-12-01T10:00:00.000Z"
	digest := sha256.Sum256([]byte("Message\n" + message + "\nMessageId\nevt\nTimestamp\n" + at + "\nTopicArn\n" + topic + "\nType\nNotification\n"))
	signature, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, digest[:])
	require.NoError(t, err)
	return &v1.VerifyCallbackRequest{
		Account: accountOf(nil), Method: http.MethodPost, Settings: map[string]string{"adapter": "sns"},
		Body: []byte(jsontest.Of(object{
			"Type": "Notification", "MessageId": "evt", "TopicArn": topic, "Message": message, "Timestamp": at,
			"SignatureVersion": "2", "Signature": base64.StdEncoding.EncodeToString(signature),
			"SigningCertURL": "https://sns.eu-west-1.amazonaws.com/certificate.pem",
		})),
	}
}

// A certificate of Amazon proves a message of any topic, so the one that is set says whose it is.
func TestAnSNSMessageIsTakenFromTheTopicThatIsSet(t *testing.T) {
	const topic = "arn:aws:sns:eu-west-1:123456789012:events"
	amazon := newSigner(t)
	for name, tc := range map[string]struct {
		from string
		set  map[string]string
		want *v1.VerifyCallbackResponse
	}{
		"the topic": {
			topic, map[string]string{"adapter": "sns", "topic": topic},
			noticed(v1.DeliveryStatus_DELIVERY_STATUS_COMPLAINT, &v1.EmailDeliveryDetails{}),
		},
		"another topic": {"arn:aws:sns:eu-west-1:210987654321:events", map[string]string{"adapter": "sns", "topic": topic}, unauthentic},
		// The message names no topic either, so that the two do not differ.
		"no topic":       {"", map[string]string{"adapter": "sns"}, unauthentic},
		"an empty topic": {"", map[string]string{"adapter": "sns", "topic": ""}, unauthentic},
	} {
		t.Run(name, func(t *testing.T) {
			eachCallback(t, ses.NewWithCertificates(amazon), func(t *testing.T, verify func(*v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse) {
				request := amazon.notification(t, tc.from)
				request.Settings = tc.set
				assert.Empty(t, cmp.Diff(tc.want, verify(request), protocmp.Transform()))
			})
		})
	}
}
