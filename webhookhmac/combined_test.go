package webhookhmac_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
	"github.com/samber/lo"
)

func TestCombinedHeader(t *testing.T) {
	const secret, body = "secret", `{"id":1}`
	now := time.Unix(1_800_000_000, 0)
	sign := func(material string) string {
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write([]byte(material))
		return hex.EncodeToString(mac.Sum(nil))
	}
	dotted := webhookhmac.Combined{
		SignatureHeader: "Signature", PairSeparator: ",", TimestampKey: "t", SignatureKey: "v1", Delimiter: ".", Tolerance: time.Minute,
	}
	colon := webhookhmac.Combined{
		SignatureHeader: "Signature", PairSeparator: ";", TimestampKey: "ts", SignatureKey: "h1", Delimiter: ":", Tolerance: time.Minute,
	}
	leading := webhookhmac.Combined{
		SignatureHeader: "Signature", PairSeparator: ",", Delimiter: ".", Leading: true, Milliseconds: true, Tolerance: time.Minute,
	}
	good := sign("1800000000." + body)
	inMillis := sign("1800000000000." + body)
	for name, test := range map[string]struct {
		scheme  webhookhmac.Combined
		headers []string
		secret  string
		now     time.Time
		want    bool
	}{
		"dotted":            {dotted, []string{"t=1800000000,v1=" + good}, secret, now, true},
		"colon":             {colon, []string{"ts=1800000000;h1=" + sign("1800000000:"+body)}, secret, now, true},
		"rolled secret":     {dotted, []string{"t=1800000000,v1=" + sign("old") + ",v0=x,v1=" + good}, secret, now, true},
		"other scheme only": {dotted, []string{"t=1800000000,v0=" + good}, secret, now, false},
		"stale":             {dotted, []string{"t=1800000000,v1=" + good}, secret, now.Add(2 * time.Minute), false},
		"future":            {dotted, []string{"t=1800000000,v1=" + good}, secret, now.Add(-2 * time.Minute), false},
		"no time":           {dotted, []string{"v1=" + good}, secret, now, false},
		"two times":         {dotted, []string{"t=1800000000,t=1800000000,v1=" + good}, secret, now, false},
		"two headers":       {dotted, []string{"t=1800000000,v1=" + good, "t=1800000000,v1=" + good}, secret, now, false},
		"no secret":         {dotted, []string{"t=1800000000,v1=" + good}, "", now, false},
		"no header":         {dotted, nil, secret, now, false},
		"leading time":      {leading, []string{"1800000000000," + inMillis}, secret, now, true},
		"leading, rolled":   {leading, []string{"1800000000000," + sign("old") + "," + inMillis}, secret, now, true},
		"leading, stale":    {leading, []string{"1800000000000," + inMillis}, secret, now.Add(2 * time.Minute), false},
		"leading, unsigned": {leading, []string{"1800000000000"}, secret, now, false},
		"leading, seconds":  {leading, []string{"1800000000," + good}, secret, now, false},
	} {
		t.Run(name, func(t *testing.T) {
			req := &v1.VerifyCallbackRequest{Body: []byte(body)}
			req.Headers = lo.Map(test.headers, func(value string, _ int) *v1.CallbackHeader {
				return &v1.CallbackHeader{Name: "signature", Values: [][]byte{[]byte(value)}}
			})
			if got := test.scheme.Verify(req, test.secret, test.now); got != test.want {
				t.Errorf("Verify = %v, want %v", got, test.want)
			}
		})
	}
}
