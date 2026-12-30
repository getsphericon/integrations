package clickhouse

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// The server takes a limit of 0.000 seconds for none.
func TestStartsNoStatementWithoutALimit(t *testing.T) {
	for left, starts := range map[time.Duration]bool{-time.Second: false, 0: false, 999 * time.Microsecond: false, time.Millisecond: true, time.Minute: true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), statementMargin+left)
			defer cancel()
			if _, err := limited(ctx, nil); (err == nil) != starts || !starts && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("with %s left a statement is answered with %v", left, err)
			}
		})
	}
}
