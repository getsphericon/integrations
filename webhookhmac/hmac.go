// Package webhookhmac verifies webhook signatures over original HTTP request material.
package webhookhmac

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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
)

// Scheme describes an HMAC-SHA256 signature and the headers a provider sends.
type Scheme struct {
	SignatureHeader string
	Encoding        Encoding
	Prefix          string
	Input           Input
	TimestampHeader string
	Tolerance       time.Duration
}

// RequestHeaders names the headers the caller must pass through unchanged.
func (s Scheme) RequestHeaders() []string {
	if s.Input == TimestampAndBody {
		return []string{s.SignatureHeader, s.TimestampHeader}
	}
	return []string{s.SignatureHeader}
}

// Verify reports whether the request carries the expected signature. Timestamped
// schemes require a positive tolerance and reject both stale and future signatures
// outside that window. Duplicate headers are rejected regardless of case.
func (s Scheme) Verify(req *v1.VerifyCallbackRequest, secret string, now time.Time) bool {
	if secret == "" {
		return false
	}
	encoded, ok := strings.CutPrefix(string(singleHeader(req, s.SignatureHeader)), s.Prefix)
	if !ok {
		return false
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
	if err != nil || len(digest) != sha256.Size {
		return false
	}

	mac := hmac.New(sha256.New, []byte(secret))
	switch s.Input {
	case Body:
	case TimestampAndBody:
		timestamp := singleHeader(req, s.TimestampHeader)
		seconds, err := strconv.ParseInt(string(timestamp), 10, 64)
		at := time.Unix(seconds, 0)
		if err != nil || s.Tolerance <= 0 || at.Before(now.Add(-s.Tolerance)) || at.After(now.Add(s.Tolerance)) {
			return false
		}
		_, _ = mac.Write(timestamp)
		_, _ = mac.Write([]byte("."))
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
	return hmac.Equal(digest, mac.Sum(nil))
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
