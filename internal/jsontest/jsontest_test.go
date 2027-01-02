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

func TestSetChangesOneValueAndKeepsTheRest(t *testing.T) {
	const document = `{"id":9007199254740993,"lines":[{"price":"1.50"},{"price":2.50}],"note":null}`
	for name, test := range map[string]struct {
		value any
		path  []any
		want  string
	}{
		"a field":              {"8", []any{"id"}, `{"id":"8","lines":[{"price":"1.50"},{"price":2.50}],"note":null}`},
		"a field that is null": {"x", []any{"note"}, `{"id":9007199254740993,"lines":[{"price":"1.50"},{"price":2.50}],"note":"x"}`},
		"a field in a list":    {nil, []any{"lines", 1, "price"}, `{"id":9007199254740993,"lines":[{"price":"1.50"},{"price":null}],"note":null}`},
		"an item of a list":    {7, []any{"lines", 0}, `{"id":9007199254740993,"lines":[7,{"price":2.50}],"note":null}`},
	} {
		t.Run(name, func(t *testing.T) {
			if got := jsontest.Set(t, document, test.value, test.path...); got != test.want {
				t.Errorf("got %s, want %s", got, test.want)
			}
		})
	}
}

// A change that changes nothing would leave the test with the body it did not mean.
func TestSetFailsTheTestWhenThereIsNothingToChange(t *testing.T) {
	const document = `{"order":{"lines":[1]}}`
	for name, test := range map[string]struct {
		document string
		path     []any
		says     string
	}{
		"no such field":        {document, []any{"order", "status"}, `no "status"`},
		"no such item":         {document, []any{"order", "lines", 1}, "no item 1"},
		"a field of a list":    {document, []any{"order", "lines", "id"}, `no "id"`},
		"an item of an object": {document, []any{"order", 0}, "no item 0"},
		"no path":              {document, nil, "no path"},
		"not JSON":             {`{"order":`, []any{"order"}, "not JSON"},
		"two documents":        {`{"order":1} {}`, []any{"order"}, "not JSON"},
	} {
		t.Run(name, func(t *testing.T) {
			if said := failure(t, func(tb testing.TB) { jsontest.Set(tb, test.document, 1, test.path...) }); !strings.Contains(said, test.says) {
				t.Errorf("said %q, want %q", said, test.says)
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
