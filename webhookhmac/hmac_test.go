package webhookhmac_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"testing"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
	"github.com/stretchr/testify/assert"
)

func TestSHA256BodyEncodings(t *testing.T) {
	// RFC 4231 test case 2.
	const hexDigest = "5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843"
	for _, tc := range []struct {
		name, prefix, signature string
		encoding                webhookhmac.Encoding
	}{
		{"hex", "", hexDigest, webhookhmac.Hex},
		{"prefixed hex", "sha256=", "sha256=" + hexDigest, webhookhmac.Hex},
		{"base64", "", "W9zBRr9gdU5qBCQmCJV1x1oAPwidJzmDnexYuWTsOEM=", webhookhmac.Base64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := webhookhmac.Scheme{SignatureHeader: "X-Signature", Prefix: tc.prefix, Encoding: tc.encoding}
			req := &v1.VerifyCallbackRequest{
				Body:    []byte("what do ya want for nothing?"),
				Headers: []*v1.CallbackHeader{{Name: "x-signature", Values: [][]byte{[]byte(tc.signature)}}},
			}
			if !scheme.Verify(req, "Jefe", time.Time{}) {
				t.Fatal("known signature was refused")
			}
			req.Body = append(req.Body, ' ')
			if scheme.Verify(req, "Jefe", time.Time{}) {
				t.Fatal("altered body was accepted")
			}
		})
	}
}

func TestNoSecretVerifiesNothing(t *testing.T) {
	// The signature of the body made with an empty key.
	body := []byte("hello")
	mac := hmac.New(sha256.New, nil)
	mac.Write(body)
	scheme := webhookhmac.Scheme{SignatureHeader: "X-Signature", Encoding: webhookhmac.Base64}
	assert.False(t, scheme.Verify(&v1.VerifyCallbackRequest{
		Body:    body,
		Headers: []*v1.CallbackHeader{{Name: "X-Signature", Values: [][]byte{[]byte(base64.StdEncoding.EncodeToString(mac.Sum(nil)))}}},
	}, "", time.Time{}))
}

func TestTimestampedSignature(t *testing.T) {
	scheme := webhookhmac.Scheme{
		Input: webhookhmac.TimestampAndBody, SignatureHeader: "X-Signature",
		TimestampHeader: "X-Timestamp", Tolerance: time.Minute,
	}
	req := &v1.VerifyCallbackRequest{
		Body: []byte("hello"),
		Headers: []*v1.CallbackHeader{
			{Name: "X-Timestamp", Values: [][]byte{[]byte("1700000000")}},
			{Name: "X-Signature", Values: [][]byte{[]byte("47b1df0ab12338b2685470b0d2b37033add7c3b2bc8172f313e77413f1bb78c8")}},
		},
	}
	at := time.Unix(1_700_000_000, 0)
	if !scheme.Verify(req, "secret", at) {
		t.Fatal("fresh timestamped callback was refused")
	}
	for _, now := range []time.Time{at.Add(-61 * time.Second), at.Add(61 * time.Second)} {
		if scheme.Verify(req, "secret", now) {
			t.Fatal("timestamp outside tolerance was accepted")
		}
	}
	req.Headers[0].Values[0] = []byte("1700000001")
	if scheme.Verify(req, "secret", at) {
		t.Fatal("callback with altered timestamp was accepted")
	}
}

// The example of Svix's manual verification guide, with a second signature beside it.
func TestIDTimestampedSignatureList(t *testing.T) {
	scheme := webhookhmac.Scheme{
		Input: webhookhmac.IDTimestampAndBody, Encoding: webhookhmac.Base64, Prefix: "v1,", List: true,
		SignatureHeader: "svix-signature", IDHeader: "svix-id", TimestampHeader: "svix-timestamp", Tolerance: time.Minute,
	}
	key, err := base64.StdEncoding.DecodeString("MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw")
	if err != nil {
		t.Fatal(err)
	}
	header := func(name, value string) *v1.CallbackHeader {
		return &v1.CallbackHeader{Name: name, Values: [][]byte{[]byte(value)}}
	}
	req := &v1.VerifyCallbackRequest{
		Body: []byte(`{"test": 2432232314}`),
		Headers: []*v1.CallbackHeader{
			header("svix-id", "msg_p5jXN8AQM9LWM0D4loKWxJek"), header("svix-timestamp", "1614265330"),
			header("svix-signature", "v1,c2lnbmVkIHdpdGggYW4gb2xkIGtleQ== v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE="),
		},
	}
	at := time.Unix(1_614_265_330, 0)
	if !scheme.Verify(req, string(key), at) {
		t.Fatal("known signature was refused")
	}
	req.Headers[0] = header("svix-id", "msg_other")
	if scheme.Verify(req, string(key), at) {
		t.Fatal("another message id was accepted")
	}
}

func TestSHA1BodySignature(t *testing.T) {
	// RFC 2202 test case 2.
	scheme := webhookhmac.Scheme{Hash: webhookhmac.SHA1, SignatureHeader: "X-Hub-Signature", Prefix: "sha1="}
	req := &v1.VerifyCallbackRequest{
		Body:    []byte("what do ya want for nothing?"),
		Headers: []*v1.CallbackHeader{{Name: "X-Hub-Signature", Values: [][]byte{[]byte("sha1=effcdf6ae5eb2fa2d27416d5f184df9c259a7c79")}}},
	}
	if !scheme.Verify(req, "Jefe", time.Time{}) {
		t.Fatal("known signature was refused")
	}
	req.Body = append(req.Body, ' ')
	if scheme.Verify(req, "Jefe", time.Time{}) {
		t.Fatal("altered body was accepted")
	}
}

func TestRFC3339TimestampedSignature(t *testing.T) {
	scheme := webhookhmac.Scheme{
		Input: webhookhmac.RFC3339AndBody, Encoding: webhookhmac.Base64, SignatureHeader: "X-Signature",
		TimestampHeader: "X-Timestamp", Tolerance: time.Minute,
	}
	req := &v1.VerifyCallbackRequest{
		Body: []byte("hello"),
		Headers: []*v1.CallbackHeader{
			{Name: "X-Timestamp", Values: [][]byte{[]byte("2023-11-14T22:13:20Z")}},
			{Name: "X-Signature", Values: [][]byte{nil}},
		},
	}
	mac := hmac.New(sha256.New, []byte("secret"))
	_, _ = mac.Write([]byte("2023-11-14T22:13:20Zhello"))
	req.Headers[1].Values[0] = []byte(base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	at := time.Unix(1_700_000_000, 0)
	if !scheme.Verify(req, "secret", at) {
		t.Fatal("fresh timestamped callback was refused")
	}
	for _, now := range []time.Time{at.Add(-61 * time.Second), at.Add(61 * time.Second)} {
		if scheme.Verify(req, "secret", now) {
			t.Fatal("timestamp outside tolerance was accepted")
		}
	}
	req.Headers[0].Values[0] = []byte("2023-11-14T22:13:21Z")
	if scheme.Verify(req, "secret", at) {
		t.Fatal("callback with altered timestamp was accepted")
	}
}
