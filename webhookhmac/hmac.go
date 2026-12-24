// Package webhookhmac verifies webhook signatures over original HTTP request material.
package webhookhmac

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"hash"
	"net/url"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// Encoding describes the representation of the HMAC digest after any fixed prefix.
type Encoding uint8

const (
	Hex Encoding = iota
	Base64
)

// Input selects the signed material.
type Input uint8

const (
	Body Input = iota
	// TimestampAndBody signs the Unix seconds header, a dot and the raw body.
	TimestampAndBody
	// MethodQueryAndBody signs the method, a newline, the raw query, a newline and the raw body.
	MethodQueryAndBody
	// IDTimestampAndBody signs the message id header, a dot, the Unix seconds header, a dot and the
	// raw body, as Svix does.
	IDTimestampAndBody
	// RFC3339AndBody signs the RFC 3339 time header followed directly by the raw body.
	RFC3339AndBody
)

// Hash selects the hash of the HMAC.
type Hash uint8

const (
	SHA256 Hash = iota
	// SHA1 is for a provider that offers nothing stronger.
	SHA1
)

// Scheme describes an HMAC signature, HMAC-SHA256 unless Hash says otherwise, and the headers a
// provider sends.
type Scheme struct {
	SignatureHeader string
	Encoding        Encoding
	Prefix          string
	Input           Input
	Hash            Hash
	TimestampHeader string
	Tolerance       time.Duration
	IDHeader        string
	// List reads the signature header as signatures separated by spaces, one of which must match.
	List bool
}

// RequestHeaders names the headers the caller must pass through unchanged.
func (s Scheme) RequestHeaders() []string {
	switch s.Input {
	case TimestampAndBody, RFC3339AndBody:
		return []string{s.SignatureHeader, s.TimestampHeader}
	case IDTimestampAndBody:
		return []string{s.SignatureHeader, s.IDHeader, s.TimestampHeader}
	default:
		return []string{s.SignatureHeader}
	}
}

// Verify reports whether the request carries the expected signature. Timestamped
// schemes require a positive tolerance and reject both stale and future signatures
// outside that window. Duplicate headers are rejected regardless of case.
func (s Scheme) Verify(req *v1.VerifyCallbackRequest, secret string, now time.Time) bool {
	if secret == "" {
		return false
	}
	var newHash func() hash.Hash
	switch s.Hash {
	case SHA256:
		newHash = sha256.New
	case SHA1:
		newHash = sha1.New
	default:
		return false
	}
	mac := hmac.New(newHash, []byte(secret))
	switch s.Input {
	case Body:
	case TimestampAndBody, IDTimestampAndBody:
		if s.Input == IDTimestampAndBody {
			id := singleHeader(req, s.IDHeader)
			if len(id) == 0 {
				return false
			}
			_, _ = mac.Write(id)
			_, _ = mac.Write([]byte("."))
		}
		timestamp := singleHeader(req, s.TimestampHeader)
		seconds, err := strconv.ParseInt(string(timestamp), 10, 64)
		if err != nil || !s.fresh(time.Unix(seconds, 0), now) {
			return false
		}
		_, _ = mac.Write(timestamp)
		_, _ = mac.Write([]byte("."))
	case RFC3339AndBody:
		timestamp := singleHeader(req, s.TimestampHeader)
		at, err := time.Parse(time.RFC3339, string(timestamp))
		if err != nil || !s.fresh(at, now) {
			return false
		}
		_, _ = mac.Write(timestamp)
	case MethodQueryAndBody:
		address, err := url.Parse(req.GetUrl())
		// A newline in either component would make the delimiter ambiguous.
		if err != nil || strings.Contains(req.GetMethod(), "\n") || strings.Contains(address.RawQuery, "\n") {
			return false
		}
		_, _ = mac.Write([]byte(req.GetMethod() + "\n" + address.RawQuery + "\n"))
	default:
		return false
	}
	_, _ = mac.Write(req.GetBody())
	return s.matches(string(singleHeader(req, s.SignatureHeader)), mac.Sum(nil))
}

// matches reports whether the signature header carries the digest.
func (s Scheme) matches(header string, sum []byte) bool {
	signatures := []string{header}
	if s.List {
		signatures = strings.Fields(header)
	}
	for _, signature := range signatures {
		encoded, ok := strings.CutPrefix(signature, s.Prefix)
		if !ok {
			continue
		}
		var digest []byte
		var err error
		switch s.Encoding {
		case Hex:
			digest, err = hex.DecodeString(encoded)
		case Base64:
			digest, err = base64.StdEncoding.Strict().DecodeString(encoded)
		default:
			return false
		}
		if err == nil && hmac.Equal(digest, sum) {
			return true
		}
	}
	return false
}

func (s Scheme) fresh(at, now time.Time) bool {
	return s.Tolerance > 0 && !at.Before(now.Add(-s.Tolerance)) && !at.After(now.Add(s.Tolerance))
}

func singleHeader(req *v1.VerifyCallbackRequest, name string) []byte {
	if name == "" {
		return nil
	}
	var value []byte
	for _, header := range req.GetHeaders() {
		if !strings.EqualFold(header.GetName(), name) {
			continue
		}
		values := header.GetValues()
		if value != nil || len(values) != 1 || len(values[0]) == 0 {
			return nil
		}
		value = values[0]
	}
	return value
}
