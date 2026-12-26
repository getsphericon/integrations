package telegramads

import "time"

// Hurry shortens the waits: before a request is sent again, for a second of a flood wait and for the answer
// to a request.
func Hurry(pause, second, timeout time.Duration) (restore func()) {
	before, ticked, waited := repeatPause, floodSecond, requestTimeout
	repeatPause, floodSecond, requestTimeout = pause, second, timeout
	return func() { repeatPause, floodSecond, requestTimeout = before, ticked, waited }
}

// LimitLists shortens the longest list until restore is called.
func LimitLists(people int64) (restore func()) {
	before := maxListPeople
	maxListPeople = people
	return func() { maxListPeople = before }
}
