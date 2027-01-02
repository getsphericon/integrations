// Package jsontest builds, changes and compares the JSON documents of the tests as values, so that no test joins
// or edits one as text.
package jsontest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Of is value as a JSON document. A part that is JSON already is a json.RawMessage. It panics on a value that JSON
// cannot hold, so that a table of cases and the handler of a server can call it.
func Of(value any) string {
	document, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(document)
}

// Set is document with the value at path replaced, its numbers as they were written. A step of the path is the name of
// a field or the index of an item. A path that leads to nothing fails the test: the document would stay as it was.
// The document is written anew, with its fields sorted and <, > and & escaped, so a signature is made after it. Like
// Same, it stops the test, so it is called from the test's own goroutine and not from the handler of a server.
func Set(tb testing.TB, document string, value any, path ...any) string {
	tb.Helper()
	if len(path) == 0 {
		tb.Fatalf("no path to what changes in %.500s", document)
	}
	root, err := jsonschema.UnmarshalJSON(strings.NewReader(document))
	if err != nil {
		tb.Fatalf("not JSON: %v: %.500s", err, document)
	}
	if err := set(root, value, path); err != nil {
		tb.Fatalf("%v at %v in %.500s", err, path, document)
	}
	return Of(root)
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
	if !reflect.DeepEqual(held, wanted) {
		tb.Errorf("got  %.500s\nwant %.500s", Of(held), Of(wanted))
	}
}

func set(node, value any, path []any) error {
	var held any
	var put func()
	switch step := path[0].(type) {
	case string:
		object, _ := node.(map[string]any)
		field, there := object[step]
		if !there {
			return fmt.Errorf("no %q", step)
		}
		held, put = field, func() { object[step] = value }
	case int:
		list, _ := node.([]any)
		if step < 0 || step >= len(list) {
			return fmt.Errorf("no item %d", step)
		}
		held, put = list[step], func() { list[step] = value }
	default:
		return fmt.Errorf("a step is a name or an index, not %T", step)
	}
	if len(path) == 1 {
		put()
		return nil
	}
	return set(held, value, path[1:])
}
