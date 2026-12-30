package hubspot

import "testing"

// SetMovesPerPage lowers how many moves a page of deals takes, for the length of a test.
func SetMovesPerPage(t *testing.T, moves int) {
	before := movesPerPage
	movesPerPage = moves
	t.Cleanup(func() { movesPerPage = before })
}
