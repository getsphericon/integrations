// Package sns verifies the messages Amazon SNS posts to an HTTP endpoint: the signature (both
// signature versions), the host the signing certificate is fetched from, and the one topic the
// caller names. A valid signature proves AWS sent the message, not whose topic it came from, so the
// topic is what binds a hook to its owner: anyone holding the hook URL could otherwise post through
// a topic of their own.
package sns

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sync"
	"time"

	"github.com/maypok86/otter/v2"
)

// ErrCertificateUnavailable says the signing certificate could not be read.
var ErrCertificateUnavailable = errors.New("SNS signing certificate unavailable")

// HTTPClient fetches signing certificates.
type HTTPClient interface {
	Do(*http.Request) (*http.Response, error)
}

// Verifier verifies SNS messages, fetching and keeping their signing certificates.
type Verifier struct {
	client HTTPClient
	certs  Certificates
	cache  func() *otter.Cache[string, *x509.Certificate]
}

// NewVerifier fetches certificates with client.
func NewVerifier(client HTTPClient) *Verifier {
	return &Verifier{client: client, cache: sync.OnceValue(newCertificateCache)}
}

// WithCertificates returns a copy that reads certificates from certs, for controlled fixtures.
func (v *Verifier) WithCertificates(certs Certificates) *Verifier {
	copy := *v
	copy.certs = certs
	return &copy
}

type certificateFunc func(context.Context, string) (*x509.Certificate, error)

func (f certificateFunc) Certificate(ctx context.Context, rawURL string) (*x509.Certificate, error) {
	return f(ctx, rawURL)
}

// host is the only host a signing certificate or a SubscribeURL may live on.
var host = regexp.MustCompile(`^sns\.[a-zA-Z0-9-]{3,}\.amazonaws\.com(\.cn)?$`)

// Certificates returns the signing certificate of a message at an already host-checked URL.
type Certificates interface {
	Certificate(ctx context.Context, certURL string) (*x509.Certificate, error)
}

func parseCertificate(data []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("the certificate is not PEM")
	}
	return x509.ParseCertificate(block.Bytes)
}

// certCache keeps the certificates fetched so far, so a flood of notifications costs one fetch per
// certificate, not one each: concurrent misses of a URL share a single download. It is bounded: the
// URL is checked against the SNS host pattern, but a caller still picks which of its many hosts to
// name. A cache with an expiry runs a clean-up goroutine from its creation, so it is made on the
// first fetch: a process that never fetches (a test binary checked by goleak) starts none.
var newCertificateCache = func() *otter.Cache[string, *x509.Certificate] {
	c, err := otter.New(&otter.Options[string, *x509.Certificate]{
		MaximumSize:      16,
		ExpiryCalculator: otter.ExpiryWriting[string, *x509.Certificate](6 * time.Hour),
	})
	if err != nil {
		panic(err)
	}
	return c
}

// fetch downloads a certificate once for every waiter of its URL, so the download
// must not end with the request that happened to start it: the client timeout bounds it instead.
func (v *Verifier) fetch(ctx context.Context, certURL string) (*x509.Certificate, error) {
	return v.cache().Get(ctx, certURL, otter.LoaderFunc[string, *x509.Certificate](
		func(ctx context.Context, certURL string) (*x509.Certificate, error) {
			return v.download(context.WithoutCancel(ctx), certURL)
		}))
}

func (v *Verifier) download(ctx context.Context, certURL string) (*x509.Certificate, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, certURL, http.NoBody)
	if err != nil {
		return nil, err
	}
	resp, err := v.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("signing certificate: status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	return parseCertificate(data)
}

// checkURL accepts an https URL on an SNS host.
func checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "https" || u.User != nil || u.Fragment != "" || !host.MatchString(u.Host) {
		return fmt.Errorf("%q is not an https URL on an SNS host", raw)
	}
	return nil
}

// Message is the JSON body SNS posts to an HTTP endpoint.
type Message struct {
	Message          string `json:"Message"`
	MessageID        string `json:"MessageId"`
	Signature        string `json:"Signature"`
	SignatureVersion string `json:"SignatureVersion"`
	SigningCertURL   string `json:"SigningCertURL"`
	SubscribeURL     string `json:"SubscribeURL"`
	Subject          string `json:"Subject"`
	Timestamp        string `json:"Timestamp"`
	Token            string `json:"Token"`
	TopicArn         string `json:"TopicArn"`
	Type             string `json:"Type"`
}

// stringToSign is what AWS signs: the fields its message type carries, each as its name and its
// value on lines of their own, in alphabetical order (a Notification's Subject only when it has
// one). https://docs.aws.amazon.com/sns/latest/dg/sns-verify-signature-of-message.html
func (m *Message) stringToSign() ([]byte, error) {
	var fields []struct{ name, value string }
	add := func(name, value string) { fields = append(fields, struct{ name, value string }{name, value}) }
	switch m.Type {
	case "Notification":
		add("Message", m.Message)
		add("MessageId", m.MessageID)
		if m.Subject != "" {
			add("Subject", m.Subject)
		}
		add("Timestamp", m.Timestamp)
		add("TopicArn", m.TopicArn)
		add("Type", m.Type)
	case "SubscriptionConfirmation", "UnsubscribeConfirmation":
		add("Message", m.Message)
		add("MessageId", m.MessageID)
		add("SubscribeURL", m.SubscribeURL)
		add("Timestamp", m.Timestamp)
		add("Token", m.Token)
		add("TopicArn", m.TopicArn)
		add("Type", m.Type)
	default:
		return nil, fmt.Errorf("message type %q is unknown", m.Type)
	}
	var b bytes.Buffer
	for _, f := range fields {
		b.WriteString(f.name + "\n" + f.value + "\n")
	}
	return b.Bytes(), nil
}

// algorithm is the signature algorithm of the message's signature version: 1 is SHA-1, 2 is
// SHA-256, both over RSA.
func (m *Message) algorithm() x509.SignatureAlgorithm {
	if m.SignatureVersion == "2" {
		return x509.SHA256WithRSA
	}
	return x509.SHA1WithRSA
}

// Verify checks that AWS signed the message and that it comes from topic, and that the URLs it
// names are SNS's own. ErrCertificateUnavailable says nothing about the message: ask again.
func (v *Verifier) Verify(ctx context.Context, m *Message, topic string) error {
	if m.SignatureVersion != "1" && m.SignatureVersion != "2" {
		return fmt.Errorf("signature version %q is unknown", m.SignatureVersion)
	}
	signature, err := base64.StdEncoding.DecodeString(m.Signature)
	if err != nil {
		return fmt.Errorf("signature is not base64: %w", err)
	}
	if topic == "" {
		return errors.New("no SNS topic is named")
	}
	if m.TopicArn != topic {
		return errors.New("the message is from another SNS topic")
	}
	if err := checkURL(m.SigningCertURL); err != nil {
		return fmt.Errorf("signing certificate: %w", err)
	}
	certs := v.certs
	if certs == nil {
		certs = certificateFunc(v.fetch)
	}
	cert, err := certs.Certificate(ctx, m.SigningCertURL)
	if err != nil {
		return fmt.Errorf("%w: signing certificate: %w", ErrCertificateUnavailable, err)
	}
	signed, err := m.stringToSign()
	if err != nil {
		return err
	}
	if err := cert.CheckSignature(m.algorithm(), signed, signature); err != nil {
		return fmt.Errorf("signature does not match: %w", err)
	}
	if m.Type == "SubscriptionConfirmation" {
		if err := checkURL(m.SubscribeURL); err != nil {
			return fmt.Errorf("SubscribeURL: %w", err)
		}
	}
	return nil
}
