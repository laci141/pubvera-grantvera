package main

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
)

// limitNSFAwards cuts the "awards" list of an NSF result to the first want
// entries. It must never make an answer worse: anything it does not recognise
// comes back byte for byte.
func TestLimitNSFAwards(t *testing.T) {
	const five = `{"awards":[{"id":"1"},{"id":"2"},{"id":"3"},{"id":"4"},{"id":"5"}],"incomplete":false,"keyword":"qubit","relevance":{"examined":150,"matched":142},"shown":5}`

	t.Run("cuts the list and fixes shown, keeps every other field", func(t *testing.T) {
		got := limitNSFAwards([]byte(five), 2)
		var gotDoc, wantDoc map[string]any
		if err := json.Unmarshal(got, &gotDoc); err != nil {
			t.Fatalf("result is not JSON: %v (%q)", err, got)
		}
		want := `{"awards":[{"id":"1"},{"id":"2"}],"incomplete":false,"keyword":"qubit","relevance":{"examined":150,"matched":142},"shown":2}`
		if err := json.Unmarshal([]byte(want), &wantDoc); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(gotDoc, wantDoc) {
			t.Errorf("got %s, want %s", got, want)
		}
	})

	t.Run("does not add shown when the CLI sent none", func(t *testing.T) {
		got := limitNSFAwards([]byte(`{"awards":[{"id":"1"},{"id":"2"},{"id":"3"}]}`), 1)
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(got, &doc); err != nil {
			t.Fatalf("result is not JSON: %v (%q)", err, got)
		}
		if _, ok := doc["shown"]; ok {
			t.Errorf("a shown field appeared: %s", got)
		}
	})

	t.Run("keeps big numbers exactly", func(t *testing.T) {
		got := limitNSFAwards([]byte(`{"awards":[{"n":12345678901234567890},{"n":2}],"shown":2}`), 1)
		if !bytes.Contains(got, []byte("12345678901234567890")) {
			t.Errorf("number changed: %s", got)
		}
	})

	unchanged := []struct{ name, in string }{
		{"fewer awards than wanted", `{"awards":[{"id":"1"}],"shown":1}`},
		{"exactly as many as wanted", `{"awards":[{"id":"1"},{"id":"2"}],"shown":2}`},
		{"not an object", `["nsf","quantum","--rows","100"]`},
		{"no awards field", `{"keyword":"qubit","shown":0}`},
		{"awards is not a list", `{"awards":"none","shown":0}`},
		{"JSON null", `null`},
		{"not JSON at all", `warn: something`},
	}
	for _, c := range unchanged {
		t.Run("unchanged: "+c.name, func(t *testing.T) {
			want := 2
			if c.name == "fewer awards than wanted" {
				want = 5
			}
			if got := limitNSFAwards([]byte(c.in), want); string(got) != c.in {
				t.Errorf("got %q, want the input back unchanged %q", got, c.in)
			}
		})
	}

	t.Run("want below 1 changes nothing", func(t *testing.T) {
		if got := limitNSFAwards([]byte(five), 0); string(got) != five {
			t.Errorf("got %q, want the input back unchanged", got)
		}
	})
}
