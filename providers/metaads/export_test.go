package metaads

import "time"

// Hurry shortens the waits: before a batch is sent again, and for the answer to a request.
func Hurry(pause, timeout time.Duration) (restore func()) {
	before, waited := repeatPause, requestTimeout
	repeatPause, requestTimeout = pause, timeout
	return func() { repeatPause, requestTimeout = before, waited }
}
