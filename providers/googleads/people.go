package googleads

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"unicode"

	"github.com/getsphericon/integrations"
)

const (
	// batchSize is the most members of one ingest request.
	batchSize = 10_000
	// maxPeople bounds the memory of a list, and keeps the request IDs of a replacement within the progress.
	maxPeople = 100 * batchSize
)

var (
	errTooLong = errors.New("the list is longer than the adapter takes")

	phone = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
)

type digest = [sha256.Size]byte

// person holds the hashes of one member of a list, zero for an identifier the member has not.
type person struct{ email, phone digest }

// crowd is a list as its hashes, in chunks so that a long one is not copied as it grows.
type crowd struct {
	chunks [][]person
	count  int64
}

// readCrowd reads members to the end. A person with no identifier Google can recognize is left out.
func readCrowd(members integrations.AdAudienceList) (*crowd, error) {
	people := &crowd{}
	for member, err := range members {
		if err != nil {
			return nil, err
		}
		var held person
		if email := emailOf(member.GetEmail()); email != "" {
			held.email = sha256.Sum256([]byte(email))
		}
		if number := member.GetPhone(); phone.MatchString(number) {
			held.phone = sha256.Sum256([]byte(number))
		}
		if held == (person{}) {
			continue
		}
		if people.count == maxPeople {
			return nil, errTooLong
		}
		if people.count%batchSize == 0 {
			people.chunks = append(people.chunks, nil)
		}
		last := len(people.chunks) - 1
		people.chunks[last] = append(people.chunks[last], held)
		people.count++
	}
	return people, nil
}

// send hands out the people in as few batches as take them, whose sizes differ by one at most: a request
// that holds little beside a record Google cannot read fails whole, and would at every replacement. It lets
// go of a chunk once it has handed it out.
func (c *crowd) send(batch func([]person) error) error {
	requests := (c.count + batchSize - 1) / batchSize
	next := make([]person, 0, batchSize)
	chunk, offset := 0, 0
	for i := range requests {
		size := int(c.count / requests)
		if i < c.count%requests {
			size++
		}
		for next = next[:0]; len(next) < size; {
			take := min(size-len(next), len(c.chunks[chunk])-offset)
			next = append(next, c.chunks[chunk][offset:offset+take]...)
			if offset += take; offset == len(c.chunks[chunk]) {
				c.chunks[chunk] = nil
				chunk, offset = chunk+1, 0
			}
		}
		if err := batch(next); err != nil {
			return err
		}
	}
	return nil
}

// emailOf writes an address as Google asks before it is hashed: in lowercase with no whitespace, and for
// Gmail without the dots and the +suffix of the local part. It is empty for what is no address.
func emailOf(address string) string {
	address = strings.ToLower(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, address))
	local, domain, _ := strings.Cut(address, "@")
	if domain == "gmail.com" || domain == "googlemail.com" {
		local, _, _ = strings.Cut(local, "+")
		local = strings.ReplaceAll(local, ".", "")
	}
	if local == "" || domain == "" || strings.Contains(domain, "@") {
		return ""
	}
	return local + "@" + domain
}

type identifier struct {
	Email string `json:"emailAddress,omitempty"`
	Phone string `json:"phoneNumber,omitempty"`
}

type audienceMember struct {
	Composite struct {
		User struct {
			Identifiers []identifier `json:"userIdentifiers"`
		} `json:"userData"`
	} `json:"compositeData"`
}

func membersOf(batch []person) []audienceMember {
	members := make([]audienceMember, len(batch))
	for i, held := range batch {
		identifiers := make([]identifier, 0, 2)
		if held.email != (digest{}) {
			identifiers = append(identifiers, identifier{Email: hex.EncodeToString(held.email[:])})
		}
		if held.phone != (digest{}) {
			identifiers = append(identifiers, identifier{Phone: hex.EncodeToString(held.phone[:])})
		}
		members[i].Composite.User.Identifiers = identifiers
	}
	return members
}
