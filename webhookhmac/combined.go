package webhookhmac

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// Combined describes a hex HMAC-SHA256 signature whose header carries the Unix time it was made at
// beside it, as in "t=<seconds>,v1=<hex>". The header holds a signature for each secret while one is
// rolled, one of which must match, and pairs under other keys are ignored.
type Combined struct {
	SignatureHeader string
	// PairSeparator stands between the pairs of the header.
	PairSeparator string
	TimestampKey  string
	SignatureKey  string
	// Delimiter stands between the time and the raw body in the signed material.
	Delimiter string
	// Leading reads a header without keys: the time comes first and every part after it is a signature.
	Leading bool
	// Milliseconds counts the time in Unix milliseconds instead of seconds.
	Milliseconds bool
	Tolerance    time.Duration
}

// RequestHeaders names the headers the caller must pass through unchanged.
func (c Combined) RequestHeaders() []string { return []string{c.SignatureHeader} }

// Verify reports whether the request carries the expected signature, made within Tolerance of now. A
// repeated header or time is rejected.
func (c Combined) Verify(req *v1.VerifyCallbackRequest, secret string, now time.Time) bool {
	if secret == "" {
		return false
	}
	timestamp, signatures := c.parts(string(singleHeader(req, c.SignatureHeader)))
	count, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return false
	}
	at := time.Unix(count, 0)
	if c.Milliseconds {
		at = time.UnixMilli(count)
	}
	if !(Scheme{Tolerance: c.Tolerance}).fresh(at, now) {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(timestamp + c.Delimiter))
	_, _ = mac.Write(req.GetBody())
	sum := mac.Sum(nil)
	for _, signature := range signatures {
		if digest, err := hex.DecodeString(signature); err == nil && hmac.Equal(digest, sum) {
			return true
		}
	}
	return false
}

// parts are the time and the signatures of the header. A repeated time leaves none.
func (c Combined) parts(header string) (timestamp string, signatures []string) {
	if c.Leading {
		timestamp, rest, found := strings.Cut(header, c.PairSeparator)
		if !found {
			return "", nil
		}
		return timestamp, strings.Split(rest, c.PairSeparator)
	}
	for pair := range strings.SplitSeq(header, c.PairSeparator) {
		switch key, value, _ := strings.Cut(pair, "="); key {
		case c.TimestampKey:
			if timestamp != "" {
				return "", nil
			}
			timestamp = value
		case c.SignatureKey:
			signatures = append(signatures, value)
		}
	}
	return timestamp, signatures
}
