package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

// No test may reach Grants.gov: until a test serves its own list, the address
// refuses the connection and the built-in codes are used.
func init() {
	agencyListURL = "http://127.0.0.1:1/"
	if os.Getenv(mcpHelperEnv) == "open-fixture" {
		n := 0
		for i, a := range os.Args {
			if a == "--rows" {
				fmt.Sscan(os.Args[i+1], &n)
			}
		}
		// Like the CLI: 40 opportunities, and only every fourth passes the
		// deadline, which is applied to the first --rows of them.
		opps := []map[string]any{}
		for i := 0; i < min(n, 40); i++ {
			if i%4 == 3 {
				opps = append(opps, map[string]any{"id": i})
			}
		}
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"totalHits": 40, "shown": len(opps), "opportunities": opps})
		os.Exit(0)
	}
}

func resetAgencyList() {
	agencyList.Lock()
	agencyList.codes, agencyList.next = nil, time.Time{}
	agencyList.Unlock()
}

// serveAgencyList answers like Grants.gov and returns the request counter.
func serveAgencyList(t *testing.T, status int, body string) *int {
	t.Helper()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if b, _ := io.ReadAll(r.Body); !strings.Contains(string(b), `"keyword":""`) {
			t.Errorf("agency list request carries a search: %s", b)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	old := agencyListURL
	agencyListURL = srv.URL
	resetAgencyList()
	t.Cleanup(func() { srv.Close(); agencyListURL = old; resetAgencyList() })
	return &calls
}

func TestAgencyFilterCoversTheWholeDepartment(t *testing.T) {
	calls := serveAgencyList(t, 200, `{"data":{"agencies":[
		{"value":"HHS","subAgencyOptions":[{"value":"HHS-NIH11"},{"value":"HHS-NEW"},{"value":"--rows"},{"value":"a|b"}]},
		{"value":"DOC","subAgencyOptions":[{"value":"DOC"},{"value":"DOC-NIST"}]},
		{"value":"DOE","subAgencyOptions":[{"value":"DOE-NETL"}]},
		{"value":"PAMS","subAgencyOptions":[{"value":"PAMS-SC"}]},
		{"value":"NSF"}]}}`)
	for code, want := range map[string]string{
		"HHS": "HHS|HHS-NIH11|HHS-NEW", "DOC": "DOC|DOC-NIST", "DOE": "DOE|DOE-NETL|PAMS|PAMS-SC", "NSF": "NSF",
		"EPA": "EPA", // no open opportunity now, so not in the list
	} {
		if got := agencyFilter(code); got != want {
			t.Errorf("agencyFilter(%s) = %q, want %q", code, got, want)
		}
	}
	if *calls != 1 {
		t.Errorf("%d list requests, want 1 for all searches of a day", *calls)
	}
}

func TestAgencyFilterFallsBack(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
	}{"error": {500, ""}, "not JSON": {200, "<html>"}, "empty": {200, `{"data":{"agencies":[]}}`}} {
		calls := serveAgencyList(t, c.status, c.body)
		if got := agencyFilter("HHS"); !strings.HasPrefix(got, "HHS|") || !strings.Contains(got, "HHS-NIH11") {
			t.Errorf("%s: agencyFilter(HHS) = %q, want the built-in codes", name, got)
		}
		if got := agencyFilter("NSF"); got != "NSF" {
			t.Errorf("%s: agencyFilter(NSF) = %q", name, got)
		}
		if *calls != 1 {
			t.Errorf("%s: %d requests, want no retry right after a failure", name, *calls)
		}
	}
}

func TestSearchArgsWidensDeadlineAndAgency(t *testing.T) {
	serveAgencyList(t, 200, `{"data":{"agencies":[{"value":"USDA","subAgencyOptions":[{"value":"USDA-FS"}]}]}}`)
	got, err := searchArgs(&searchRequest{Query: "x", Agency: "USDA", ClosingBefore: "2027-06-30", Rows: 5})
	want := []string{"search", "x", "--rows", "1000", "--closing-before", "2027-06-30", "--agency", "USDA|USDA-FS", "--json"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("argv %q (%v), want %q", got, err, want)
	}
	got, _ = searchArgs(&searchRequest{Query: "x", Rows: 5})
	if want := []string{"search", "x", "--rows", "5", "--json"}; !reflect.DeepEqual(got, want) {
		t.Errorf("without filters: argv %q, want %q", got, want)
	}
}

// Of 40 opportunities 10 pass the deadline; the first five are deeper than the
// five newest rows. Both entry points must return them.
func TestDeadlineSearchLooksPastTheNewestRows(t *testing.T) {
	useMCPHelper(t, "open-fixture")
	check := func(label, text string) {
		t.Helper()
		var doc struct {
			TotalHits, Shown int
			ClosingMatches   int `json:"closing_matches"`
			Opportunities    []struct{ ID int }
		}
		if err := json.Unmarshal([]byte(text), &doc); err != nil {
			t.Fatalf("%s: %v in %q", label, err, text)
		}
		ids := []int{}
		for _, o := range doc.Opportunities {
			ids = append(ids, o.ID)
		}
		if !reflect.DeepEqual(ids, []int{3, 7, 11, 15, 19}) || doc.Shown != 5 || doc.ClosingMatches != 10 || doc.TotalHits != 40 {
			t.Errorf("%s: ids %v, %+v", label, ids, doc)
		}
	}
	text, isErr := callTool(t, connectMCP(t), "search_open_grants", map[string]any{"query": "x", "closing_before": "2027-06-30", "rows": 5})
	if isErr {
		t.Fatal(text)
	}
	check("mcp", text)

	req := httptest.NewRequest(http.MethodPost, "/api/search", strings.NewReader(`{"query":"x","closing_before":"2027-06-30","rows":5}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handleSearch(rec, req)
	if rec.Code != 200 {
		t.Fatalf("api: %d %s", rec.Code, rec.Body)
	}
	check("api", rec.Body.String())
}

func TestTrimOpenGrants(t *testing.T) {
	req := &searchRequest{ClosingBefore: "2027-06-30", Rows: 5}
	out, _ := trimOpenGrants([]byte(`{"opportunities":null,"shown":0,"totalHits":9}`), req)
	if want := `{"closing_matches":0,"opportunities":[],"shown":0,"totalHits":9}`; string(out) != want {
		t.Errorf("no match: %s, want %s", out, want)
	}
	for _, in := range []string{`[]`, `{"a":1}`, `{"opportunities":3}`} {
		if out, err := trimOpenGrants([]byte(in), req); err != nil || string(out) != in {
			t.Errorf("%s came back as %s (%v)", in, out, err)
		}
	}
}
