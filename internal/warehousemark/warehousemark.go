// Package warehousemark is what an adapter keeps in the comment of each table and view of a Warehouse feed, for a
// database that has comments: whose it is, and how far a load anew has come.
package warehousemark

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
)

type Mark struct {
	Feed string
	// Reload is the load anew that made the table, empty for one that was made in place.
	Reload string
	// Full is set once the last part of that load is in.
	Full bool
	// View is the Digest of a view's query, empty for a table.
	View string
}

var written = regexp.MustCompile(`\[warehouse-feed feed=([A-Za-z0-9_-]{1,64})(?: reload=([A-Za-z0-9_-]{1,64})( full)?)?(?: view=([0-9a-f]+))?\]$`)

// Comment has the mark after a text for the person who reads it.
func (m Mark) Comment(text string) string {
	comment := text + " Keep this comment, the feed knows its own by it. [warehouse-feed feed=" + m.Feed
	if m.Reload != "" {
		comment += " reload=" + m.Reload
		if m.Full {
			comment += " full"
		}
	}
	if m.View != "" {
		comment += " view=" + m.View
	}
	return comment + "]"
}

// Of reads a comment. One without a mark has no feed.
func Of(comment string) Mark {
	found := written.FindStringSubmatch(comment)
	if found == nil {
		return Mark{}
	}
	return Mark{Feed: found[1], Reload: found[2], Full: found[3] != "", View: found[4]}
}

// Digest tells one query of a view from another.
func Digest(query string) string {
	sum := sha256.Sum256([]byte(query))
	return hex.EncodeToString(sum[:8])
}
