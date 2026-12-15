package main

import (
	"net/http"
	"strings"
	"testing"
)

// The three /api handlers cap the query at 500 characters (runes, after
// trimming) and answer 400 before any CLI process starts; a 502 would mean
// validation passed.
func TestAPIQueryLength(t *testing.T) {
	missingCLI(t)
	for _, ep := range apiEndpoints() {
		for _, c := range []struct {
			name string
			q    string
			ok   bool
		}{
			{"500 characters", strings.Repeat("a", 500), true},
			// 500 two-byte characters are 1000 bytes: the limit counts characters.
			{"500 accented characters", strings.Repeat("á", 500), true},
			{"trimmed spaces do not count", "  " + strings.Repeat("a", 500) + "  ", true},
			{"501 characters", strings.Repeat("a", 501), false},
			{"501 accented characters", strings.Repeat("á", 501), false},
		} {
			code, body := postBody(t, ep, `{"query":"`+c.q+`"}`)
			if c.ok && code == http.StatusBadRequest {
				t.Errorf("%s %s: got 400 %q, want validation to pass", ep.name, c.name, body)
			}
			if !c.ok {
				if code != http.StatusBadRequest {
					t.Errorf("%s %s: status %d, want 400", ep.name, c.name, code)
				}
				if !strings.Contains(body, "query is too long (max 500 characters)") {
					t.Errorf("%s %s: body %q", ep.name, c.name, body)
				}
			}
		}
	}
}
