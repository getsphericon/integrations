package clickhouse

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
)

// Identifier and Literal quote what the tests put into a statement as the adapter does.
var (
	Identifier = identifier
	Literal    = literal
)

// The server takes a limit of 0.000 seconds for none.
func TestStartsNoStatementWithoutALimit(t *testing.T) {
	for left, want := range map[time.Duration]error{
		-time.Second: context.DeadlineExceeded, 0: context.DeadlineExceeded, 999 * time.Microsecond: context.DeadlineExceeded,
		time.Millisecond: nil, time.Minute: nil,
	} {
		t.Run(left.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), statementMargin+left)
				defer cancel()
				_, err := limited(ctx, nil)
				assert.ErrorIs(t, err, want)
			})
		})
	}
}
