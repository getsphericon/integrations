package jsontest_test

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/getsphericon/integrations/internal/jsontest"
)

// Go quotes a control character in a way of its own, which JSON has no word for.
func TestATextIsQuotedAsJSON(t *testing.T) {
	if got, want := jsontest.Of(map[string]any{"id": "a\x07\"b"}), `{"id":"a\u0007\"b"}`; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestEditChangesWhatItNamesAndKeepsTheRest(t *testing.T) {
	const document = `{"id":9007199254740993,"lines":[{"price":"1.50"},{"price":2.50}],"note":null}`
	for name, test := range map[string]struct {
		changes []jsontest.Change
		want    string
	}{
		"a field":                  {[]jsontest.Change{jsontest.Replace("/id", "8")}, `{"id":"8","lines":[{"price":"1.50"},{"price":2.50}],"note":null}`},
		"a field that is null":     {[]jsontest.Change{jsontest.Replace("/note", "x")}, `{"id":9007199254740993,"lines":[{"price":"1.50"},{"price":2.50}],"note":"x"}`},
		"a field made null":        {[]jsontest.Change{jsontest.Replace("/lines/1/price", nil)}, `{"id":9007199254740993,"lines":[{"price":"1.50"},{"price":null}],"note":null}`},
		"an item of a list":        {[]jsontest.Change{jsontest.Replace("/lines/0", 7)}, `{"id":9007199254740993,"lines":[7,{"price":2.50}],"note":null}`},
		"a field more":             {[]jsontest.Change{jsontest.Add("/lines/0/tax", map[string]any{"rate": nil})}, `{"id":9007199254740993,"lines":[{"price":"1.50","tax":{"rate":null}},{"price":2.50}],"note":null}`},
		"an item at the end":       {[]jsontest.Change{jsontest.Add("/lines/-", 7)}, `{"id":9007199254740993,"lines":[{"price":"1.50"},{"price":2.50},7],"note":null}`},
		"a field and an item less": {[]jsontest.Change{jsontest.Remove("/note"), jsontest.Remove("/lines/0")}, `{"id":9007199254740993,"lines":[{"price":2.50}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			jsontest.Same(t, []byte(jsontest.Edit(t, document, test.changes...)), test.want)
		})
	}
}

// A change that changes nothing would leave the test with the body it did not mean.
func TestEditFailsTheTestWhenThereIsNothingToChange(t *testing.T) {
	const document = `{"order":{"lines":[1]}}`
	for name, test := range map[string]struct {
		document string
		changes  []jsontest.Change
	}{
		"no such field":          {document, []jsontest.Change{jsontest.Replace("/order/status", 1)}},
		"no such item":           {document, []jsontest.Change{jsontest.Replace("/order/lines/1", 1)}},
		"a field of a list":      {document, []jsontest.Change{jsontest.Replace("/order/lines/id", 1)}},
		"no field to remove":     {document, []jsontest.Change{jsontest.Remove("/order/status")}},
		"no item to remove":      {document, []jsontest.Change{jsontest.Remove("/order/lines/1")}},
		"no object to add to":    {document, []jsontest.Change{jsontest.Add("/customer/email", "a@example.com")}},
		"one change of two":      {document, []jsontest.Change{jsontest.Replace("/order", 1), jsontest.Remove("/status")}},
		"a path without a slash": {document, []jsontest.Change{jsontest.Replace("order", 1)}},
		"no change":              {document, nil},
		"not JSON":               {`{"order":`, []jsontest.Change{jsontest.Replace("/order", 1)}},
		"an empty document":      {"", []jsontest.Change{jsontest.Replace("/order", 1)}},
		"two documents":          {`{"order":1} {}`, []jsontest.Change{jsontest.Replace("/order", 2)}},
	} {
		t.Run(name, func(t *testing.T) {
			if said := failure(t, func(tb testing.TB) { jsontest.Edit(tb, test.document, test.changes...) }); said == "" {
				t.Error("it passed")
			}
		})
	}
}

func TestSameComparesValues(t *testing.T) {
	for name, test := range map[string]struct {
		got, want string
		same      bool
	}{
		"other spaces and order":    {`{"a":1,"b":[true,null]}`, "{ \"b\": [true, null],\n\"a\": 1 }", true},
		"a text and a number":       {`{"a":"3"}`, `{"a":3}`, false},
		"numbers past a double":     {`{"a":9007199254740993}`, `{"a":9007199254740992}`, false},
		"a field more":              {`{"a":1,"b":null}`, `{"a":1}`, false},
		"a list in another order":   {`[1,2]`, `[2,1]`, false},
		"an object in place of one": {`{"a":{"b":1}}`, `{"a":"map[b:1]"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			said := failure(t, func(tb testing.TB) { jsontest.Same(tb, []byte(test.got), test.want) })
			if (said == "") != test.same {
				t.Errorf("said %q", said)
			}
		})
	}
	if said := failure(t, func(tb testing.TB) { jsontest.Same(tb, nil, `{}`) }); !strings.Contains(said, "not JSON") {
		t.Errorf("of no answer it said %q", said)
	}
}

// The documents of a provider are long, and what differs may stand at their end.
func TestSameNamesWhatDiffers(t *testing.T) {
	long := strings.Repeat("a", 10_000)
	document := func(status any) string { return jsontest.Of(map[string]any{"body": long, "status": status}) }
	said := failure(t, func(tb testing.TB) { jsontest.Same(tb, []byte(document("3")), document(3)) })
	if !strings.Contains(said, "status") || len(said) > 1000 {
		t.Errorf("said %q", said)
	}
}

// A comparison that reads each level twice never ends on such a document.
func TestSameReadsADeepDocument(t *testing.T) {
	deep := func(value any) string {
		for range 1000 {
			value = map[string]any{"a": []any{value}}
		}
		return jsontest.Of(value)
	}
	jsontest.Same(t, []byte(deep(1)), deep(1))
	said := failure(t, func(tb testing.TB) { jsontest.Same(tb, []byte(deep(1)), deep(2)) })
	if !strings.Contains(said, "2") || len(said) > 20_000 {
		t.Errorf("said %d bytes: %.500s", len(said), said)
	}
}

// recorder stands for a test that a check fails.
type recorder struct {
	testing.TB
	said string
}

func (r *recorder) Helper()                           {}
func (r *recorder) Errorf(format string, args ...any) { r.said = fmt.Sprintf(format, args...) }
func (r *recorder) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	runtime.Goexit()
}

// failure is what a check says when it fails its test, and empty when it passes.
func failure(t *testing.T, check func(testing.TB)) string {
	t.Helper()
	r := &recorder{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		check(r)
	}()
	<-done
	return r.said
}
