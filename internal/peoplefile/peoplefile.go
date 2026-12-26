// Package peoplefile writes the people of an ad audience as the file an advertising platform takes: a row
// of hashes for each, and nothing else.
package peoplefile

import (
	"bytes"
	"errors"
	"io"
	"iter"
	"mime/multipart"
	"regexp"
	"strings"

	"github.com/getsphericon/integrations"
	"golang.org/x/net/idna"
)

const chunkSize = 1 << 20

var (
	mailbox = regexp.MustCompile("^[a-z0-9.!#$%&'*+/=?^_`{|}~-]+$")
	phone   = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

	errForm = errors.New("the form of a list cannot be written")
	// ErrTooLong is a list the platform takes in no one file.
	ErrTooLong = errors.New("the list is longer than the platform takes")
)

// Limits are the longest file a platform takes.
type Limits struct{ People, Bytes int64 }

// File holds the hashes in chunks, since growing one buffer would copy a long list again and again.
type File struct {
	chunks []*bytes.Buffer
	people int64
	length int64
}

// Read reads members to the end, or to the limit. The columns are the email address and the phone number, in this order;
// header names them. A person with no identifier a platform can recognize is left out.
func Read(members integrations.AdAudienceList, header string, hash func(value []byte) string, limits Limits) (*File, error) {
	hashed := func(value string) string {
		if value == "" {
			return ""
		}
		return hash([]byte(value))
	}
	f := &File{}
	f.write(header + "\n")
	for member, err := range members {
		if err != nil {
			return nil, err
		}
		email, phone := emailOf(member.GetEmail()), phoneOf(member.GetPhone())
		if email == "" && phone == "" {
			continue
		}
		f.write(hashed(email) + "," + hashed(phone) + "\n")
		f.people++
		if f.people > limits.People || f.length > limits.Bytes {
			return nil, ErrTooLong
		}
	}
	return f, nil
}

// People is how many people the file has.
func (f *File) People() int64 { return f.people }

// Rows yields the hashes of each person in turn, empty where they have no such identifier, for a platform
// that takes them as something else than a file.
func (f *File) Rows() iter.Seq2[string, string] {
	return func(yield func(email, phone string) bool) {
		header := true
		for _, chunk := range f.chunks {
			// A row is written whole into one chunk.
			for row := range bytes.Lines(chunk.Bytes()) {
				if header {
					header = false
					continue
				}
				email, phone, _ := bytes.Cut(bytes.TrimSuffix(row, []byte("\n")), []byte(","))
				if !yield(string(email), string(phone)) {
					return
				}
			}
		}
	}
}

func (f *File) write(row string) {
	last := len(f.chunks) - 1
	if last < 0 || f.chunks[last].Len()+len(row) > chunkSize {
		f.chunks = append(f.chunks, bytes.NewBuffer(make([]byte, 0, chunkSize)))
		last++
	}
	f.chunks[last].WriteString(row)
	f.length += int64(len(row))
}

// Form is the body of one upload, whose length is known before it is sent.
type Form struct {
	Content     io.Reader
	Length      int64
	ContentType string
}

// Field is a value sent beside the file.
type Field struct{ Name, Value string }

// Form is the file as "file" of a multipart form with fields. It makes no copy of the rows.
func (f *File) Form(fields ...Field) (*Form, error) {
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	for _, field := range fields {
		if writer.WriteField(field.Name, field.Value) != nil {
			return nil, errForm
		}
	}
	if _, err := writer.CreateFormFile("file", "people.csv"); err != nil {
		return nil, errForm
	}
	opening := form.Len()
	if writer.Close() != nil {
		return nil, errForm
	}
	parts := []io.Reader{bytes.NewReader(form.Bytes()[:opening])}
	for _, chunk := range f.chunks {
		parts = append(parts, bytes.NewReader(chunk.Bytes()))
	}
	parts = append(parts, bytes.NewReader(form.Bytes()[opening:]))
	return &Form{Content: io.MultiReader(parts...), Length: f.length + int64(form.Len()), ContentType: writer.FormDataContentType()}, nil
}

// emailOf writes an address the way platforms do before they hash one: in lowercase Latin letters. An
// address that has no such form is left out.
func emailOf(address string) string {
	local, domain, _ := strings.Cut(strings.ToLower(strings.TrimSpace(address)), "@")
	domain, err := idna.Lookup.ToASCII(domain)
	if err != nil || domain == "" || !mailbox.MatchString(local) {
		return ""
	}
	return local + "@" + domain
}

// phoneOf writes a number the way platforms do before they hash one: the digits with the country code.
func phoneOf(number string) string {
	if !phone.MatchString(number) {
		return ""
	}
	return number[1:]
}
