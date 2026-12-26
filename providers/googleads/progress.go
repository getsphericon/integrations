package googleads

import (
	"encoding/json"
	"regexp"
	"time"
)

const (
	progressVersion = 1

	// stepIngest waits for the list to be taken in, stepRemove for the members before it to be removed.
	// stepEmpty waits for every member to be removed from a list that shrank below the minimum and cannot be
	// deleted.
	stepIngest = 1
	stepRemove = 2
	stepEmpty  = 3

	// clockTolerance is how far a time of Google's may be ahead of this machine's clock.
	clockTolerance = 24 * time.Hour
)

var (
	listID = regexp.MustCompile("^[0-9]{1,20}$")
	// requestID keeps the IDs of the longest list within the 64 KiB of a progress: none of these characters
	// is escaped in JSON.
	requestID = regexp.MustCompile("^[A-Za-z0-9._~:/+=-]{1,512}$")
)

// progress is a replacement under way. It holds IDs that Google gave out and a time.
type progress struct {
	Version int    `json:"version"`
	List    string `json:"list"`
	// Since is when the ingest began: the members last added before it are those of the list before.
	Since time.Time `json:"since"`
	Step  int       `json:"step"`
	// Requests are those of the step that have not been seen to succeed.
	Requests []string `json:"requests"`
}

func (p progress) encode() string {
	// Strings, numbers and a time of this century always encode.
	encoded, _ := json.Marshal(p)
	return string(encoded)
}

// progressOf reads the progress of the audience list, and refuses what this adapter did not write.
func progressOf(value, list string) (progress, bool) {
	var p progress
	if json.Unmarshal([]byte(value), &p) != nil || p.Version != progressVersion || p.List != list ||
		p.Since.IsZero() || p.Since.After(time.Now().Add(clockTolerance)) || p.Step < stepIngest || p.Step > stepEmpty ||
		p.Requests == nil || (p.Step != stepIngest && len(p.Requests) != 1) {
		return progress{}, false
	}
	for _, id := range p.Requests {
		if !requestID.MatchString(id) {
			return progress{}, false
		}
	}
	return p, true
}
