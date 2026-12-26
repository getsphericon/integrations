package yandexaudience

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"regexp"
	"strings"

	"github.com/getsphericon/integrations"
	"golang.org/x/net/idna"
)

const (
	// The columns of a universal segment. The suffix says that the values are hashes.
	header    = "email_SHA256,phone_SHA256\n"
	chunkSize = 1 << 20
)

var (
	mailbox = regexp.MustCompile("^[a-z0-9.!#$%&'*+/=?^_`{|}~-]+$")
	phone   = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
)

// list is the file of the people Yandex can recognize. It holds their hashes and nothing else, in
// chunks, since growing one buffer would copy a long list again and again.
type list struct {
	chunks []*bytes.Buffer
	people int64
}

func listOf(members integrations.AdAudienceList) (*list, error) {
	l := &list{}
	l.write(header)
	for member, err := range members {
		if err != nil {
			return nil, err
		}
		email, phone := hashOf(emailOf(member.GetEmail())), hashOf(phoneOf(member.GetPhone()))
		if email == "" && phone == "" {
			continue
		}
		l.write(email + "," + phone + "\n")
		l.people++
	}
	return l, nil
}

func (l *list) write(row string) {
	last := len(l.chunks) - 1
	if last < 0 || l.chunks[last].Len()+len(row) > chunkSize {
		l.chunks = append(l.chunks, bytes.NewBuffer(make([]byte, 0, chunkSize)))
		last++
	}
	l.chunks[last].WriteString(row)
}

func (l *list) upload() (*upload, error) {
	rows, length := make([]io.Reader, len(l.chunks)), int64(0)
	for i, chunk := range l.chunks {
		rows[i], length = bytes.NewReader(chunk.Bytes()), length+int64(chunk.Len())
	}
	return fileOf(rows, length)
}

// emailOf writes an address the way Yandex does before it hashes one: in lowercase Latin letters. An
// address that has no such form is left out.
func emailOf(address string) string {
	local, domain, _ := strings.Cut(strings.ToLower(strings.TrimSpace(address)), "@")
	domain, err := idna.Lookup.ToASCII(domain)
	if err != nil || domain == "" || !mailbox.MatchString(local) {
		return ""
	}
	return local + "@" + domain
}

// phoneOf writes a number the way Yandex does before it hashes one: the digits with the country code.
func phoneOf(number string) string {
	if !phone.MatchString(number) {
		return ""
	}
	return number[1:]
}

func hashOf(value string) string {
	if value == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}
