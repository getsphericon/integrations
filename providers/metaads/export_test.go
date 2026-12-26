package metaads

import "time"

// Hurry shortens the waits: before a batch is sent again, and for the answer to a request.
func Hurry(pause, timeout time.Duration) (restore func()) {
	before, waited := repeatPause, requestTimeout
	repeatPause, requestTimeout = pause, timeout
	return func() { repeatPause, requestTimeout = before, waited }
}

// LimitLists shortens the longest list until restore is called.
func LimitLists(people int64) (restore func()) {
	before := maxListPeople
	maxListPeople = people
	return func() { maxListPeople = before }
}
