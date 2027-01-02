// Package jsontest builds, changes and compares the JSON documents of the tests as values, so that no test joins
// or edits one as text. Edit and Same stop the test, so they are called from the test's own goroutine and not from the
// handler of a server.
package jsontest

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/google/go-cmp/cmp"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Of is value as a JSON document. A part that is JSON already is a json.RawMessage. It panics on a value that JSON
// cannot hold, so that a table of cases and the handler of a server can call it.
// A nil slice is null: a list that may be empty starts as []any{}.
func Of(value any) string {
	document, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(document)
}

// Change is one operation of a JSON Patch (RFC 6902). Its path is a JSON Pointer: "/lines/0/price".
type Change struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value"`
}

// Replace gives the field or the item at path, which is there, another value.
func Replace(path string, value any) Change { return Change{Op: "replace", Path: path, Value: value} }

// Add puts a field into an object, over the one that is there, or an item before the one at path: "/lines/-" is the end
// of the list.
func Add(path string, value any) Change { return Change{Op: "add", Path: path, Value: value} }

// Remove takes out the field or the item at path, which is there.
func Remove(path string) Change { return Change{Op: "remove", Path: path} }

// Edit is document after changes, its numbers as they were written. A change that finds nothing at its path fails the
// test: the document would stay as it was. The document is written anew, so a signature is made after it.
func Edit(tb testing.TB, document string, changes ...Change) string {
	tb.Helper()
	if len(changes) == 0 {
		tb.Fatalf("no change to make")
	}
	// The library takes an empty document for one that no change concerns.
	if !json.Valid([]byte(document)) {
		tb.Fatalf("not JSON: %.500s", document)
	}
	patch, err := jsonpatch.DecodePatch([]byte(Of(changes)))
	if err != nil {
		tb.Fatalf("the changes are no JSON Patch: %v", err)
	}
	edited, err := patch.Apply([]byte(document))
	if err != nil {
		tb.Fatalf("%v: %.500s", err, document)
	}
	return string(edited)
}

// Same fails the test unless got and want hold the same value: spaces and the order of fields do not count, and
// numbers are compared by their digits.
func Same(tb testing.TB, got []byte, want string) {
	tb.Helper()
	held, err := jsonschema.UnmarshalJSON(bytes.NewReader(got))
	if err != nil {
		tb.Fatalf("not JSON: %v: %.500s", err, got)
	}
	wanted, err := jsonschema.UnmarshalJSON(strings.NewReader(want))
	if err != nil {
		tb.Fatalf("the wanted document is not JSON: %v: %.500s", err, want)
	}
	if !reflect.DeepEqual(wanted, held) {
		tb.Errorf("the document differs (-want +got):\n%s", cmp.Diff(lines(wanted), lines(held)))
	}
}

// lines is value with a field or an item on each line. cmp.Diff is given the lines, since on the value itself its time
// doubles with each list inside another.
func lines(value any) []string {
	document, err := json.MarshalIndent(value, "", " ")
	if err != nil {
		panic(err)
	}
	return strings.Split(string(document), "\n")
}
