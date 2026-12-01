package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// These tests talk to /mcp with the official SDK's own CLIENT, the same
// protocol code an MCP host uses, so they measure whether a real client can
// connect, list the tools and call them — not merely whether our handler
// returns something JSON-shaped.
//
// The child CLI is this test binary again (the same trick cli_limits_test.go
// uses). Two extra modes are read in init(), which runs before TestMain:
//
//   - echo-args: print the argv the server passed, as a JSON array, so a test
//     can compare it with what the /api path would have built.
//   - big-json: print one valid JSON string longer than mcpMaxResultBytes.
//   - nsf-ranked: behave like the real NSF search: take the --rows best-ranked
//     awards FIRST and only then drop those below --min-amount. The real CLI
//     does this (measured 2026-12-01 on the live server: "--min-amount applies
//     only to the top 2 ranked NSF results of 22 matches"), and it is why
//     "5 awards above 500000" came back as one award.
const mcpHelperEnv = "GRANTVERA_MCP_TEST_HELPER"

// nsfRankedAmounts are the award amounts of the nsf-ranked helper, best match
// first. Only every second one is at least 500000, so a short row limit that is
// applied before the amount filter keeps very few of them.
var nsfRankedAmounts = []int{10000, 900000, 20000, 800000, 30000, 700000, 40000, 600000, 50000, 650000, 60000, 550000}

func init() {
	switch os.Getenv(mcpHelperEnv) {
	case "echo-args":
		_ = json.NewEncoder(os.Stdout).Encode(os.Args[1:])
		os.Exit(0)
	case "big-json":
		os.Stdout.Write([]byte(`"` + strings.Repeat("x", mcpMaxResultBytes+10) + `"`))
		os.Exit(0)
	case "nsf-ranked":
		nsfRankedHelper(os.Args[1:])
		os.Exit(0)
	}
}

// nsfRankedHelper prints what the real CLI prints for
// `nsf <query> --rows N [--min-amount M] --json`: the awards, then the
// bookkeeping fields (keyword, relevance counters, shown).
func nsfRankedHelper(args []string) {
	rows, minAmount := 0, 0
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--rows":
			rows, _ = strconv.Atoi(args[i+1])
		case "--min-amount":
			minAmount, _ = strconv.Atoi(args[i+1])
		}
	}
	if rows > len(nsfRankedAmounts) {
		rows = len(nsfRankedAmounts)
	}
	awards := []map[string]string{}
	for i, amount := range nsfRankedAmounts[:rows] {
		if amount >= minAmount {
			awards = append(awards, map[string]string{"id": fmt.Sprintf("A%d", i), "fundsObligatedAmt": strconv.Itoa(amount)})
		}
	}
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
		"awards":     awards,
		"incomplete": false,
		"keyword":    args[1],
		"relevance":  map[string]int{"examined": 150, "matched": len(nsfRankedAmounts)},
		"shown":      len(awards),
	})
}

func useMCPHelper(t *testing.T, mode string) {
	t.Helper()
	t.Setenv("CLI_BIN", os.Args[0])
	t.Setenv(mcpHelperEnv, mode)
}

// connectMCP starts /mcp on a test server and connects the SDK client to it.
func connectMCP(t *testing.T) *mcp.ClientSession {
	t.Helper()
	ts := httptest.NewServer(newMCPHandler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	client := mcp.NewClient(&mcp.Implementation{Name: "grantvera-test", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (text string, isError bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", name, err)
	}
	if len(res.Content) != 1 {
		t.Fatalf("%s: got %d content blocks, want 1", name, len(res.Content))
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("%s: content is %T, want *mcp.TextContent", name, res.Content[0])
	}
	return tc.Text, res.IsError
}

func TestMCPListsThreeReadOnlyTools(t *testing.T) {
	cs := connectMCP(t)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	want := map[string]bool{"search_open_grants": true, "search_nih_awards": true, "search_nsf_awards": true}
	if len(res.Tools) != len(want) {
		t.Fatalf("got %d tools, want %d", len(res.Tools), len(want))
	}
	for _, tool := range res.Tools {
		if !want[tool.Name] {
			t.Errorf("unexpected tool %q", tool.Name)
		}
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("%s: readOnlyHint is not true", tool.Name)
		}
		b, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("%s: marshal schema: %v", tool.Name, err)
		}
		var schema struct {
			Required []string `json:"required"`
		}
		if err := json.Unmarshal(b, &schema); err != nil {
			t.Fatalf("%s: read schema: %v", tool.Name, err)
		}
		if !reflect.DeepEqual(schema.Required, []string{"query"}) {
			t.Errorf("%s: required = %v, want [query]", tool.Name, schema.Required)
		}
	}
}

// The MCP tools must hand the CLI exactly the argv the /api handlers build for
// the same request. The expected argv comes from searchArgs/nihArgs/nsfArgs,
// so a tool that skipped them, or dropped a field, fails here.
func TestMCPCallsBuildTheSameArgsAsTheAPI(t *testing.T) {
	useMCPHelper(t, "echo-args")
	cs := connectMCP(t)

	wantSearch, _ := searchArgs(&searchRequest{Query: "cancer", ClosingBefore: "2026-12-31", Agency: "HHS", Rows: 5})
	wantNIH, _ := nihArgs(&nihRequest{Query: "alzheimer", MinAmount: 1000000, Year: 2025})
	wantNSF, _ := nsfArgs(&nsfRequest{Query: "quantum", MinAmount: 500000, Rows: 100})

	cases := []struct {
		tool string
		args map[string]any
		want []string
	}{
		{"search_open_grants", map[string]any{"query": " cancer ", "closing_before": "2026-12-31", "agency": "HHS", "rows": 5}, wantSearch},
		{"search_nih_awards", map[string]any{"query": "alzheimer", "min_amount": 1000000, "year": 2025}, wantNIH},
		{"search_nsf_awards", map[string]any{"query": "quantum", "min_amount": 500000, "rows": 100}, wantNSF},
	}
	for _, c := range cases {
		text, isErr := callTool(t, cs, c.tool, c.args)
		if isErr {
			t.Fatalf("%s: isError, text %q", c.tool, text)
		}
		var got []string
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("%s: result is not the echoed argv: %v (%q)", c.tool, err, text)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: argv = %q, want %q", c.tool, got, c.want)
		}
	}
}

// Invalid input is a TOOL error (isError, readable text), not a protocol
// error, and it is rejected before any process starts: CLI_BIN points at a
// path that does not exist, so a run would answer "CLI error", not the
// validation message.
func TestMCPInvalidInputIsAToolError(t *testing.T) {
	t.Setenv("CLI_BIN", filepath.Join(t.TempDir(), "no-such-cli"))
	cs := connectMCP(t)

	cases := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"search_open_grants", map[string]any{"query": "   "}, "missing query"},
		{"search_nih_awards", map[string]any{"query": "--help"}, "query must not start with '-'"},
		{"search_nsf_awards", map[string]any{"query": "quantum", "rows": 101}, "rows must be at most 100"},
	}
	for _, c := range cases {
		text, isErr := callTool(t, cs, c.tool, c.args)
		if !isErr {
			t.Errorf("%s %v: isError is false", c.tool, c.args)
		}
		if !strings.Contains(text, c.want) {
			t.Errorf("%s %v: text %q does not contain %q", c.tool, c.args, text, c.want)
		}
	}
}

func TestMCPOversizedResultIsAToolError(t *testing.T) {
	useMCPHelper(t, "big-json")
	cs := connectMCP(t)
	text, isErr := callTool(t, cs, "search_open_grants", map[string]any{"query": "cancer"})
	if !isErr {
		t.Fatalf("isError is false for a %d-byte result", mcpMaxResultBytes+12)
	}
	if !strings.Contains(text, "ask for fewer rows") {
		t.Errorf("text %q does not tell the model to ask for fewer rows", text)
	}
}

// The plain-HTTP rules the SDK client never exercises.
func TestMCPHTTPRules(t *testing.T) {
	ts := httptest.NewServer(newMCPHandler())
	defer ts.Close()

	t.Run("GET is 405 because the server is stateless", func(t *testing.T) {
		resp, err := http.Get(ts.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("status %d, want 405", resp.StatusCode)
		}
	})

	t.Run("cross-site browser POST is refused", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("status %d, want 403", resp.StatusCode)
		}
	})

	t.Run("body over maxBodyBytes is 413", func(t *testing.T) {
		body := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"pad":"` + strings.Repeat("x", maxBodyBytes) + `"}}`
		req, _ := http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Errorf("status %d, want 413", resp.StatusCode)
		}
	})
}

// MCP calls take their own, smaller share of the CLI slots, so a burst of
// them cannot take every slot from the web page. With every MCP slot held,
// the next call must fail as busy without touching the shared CLI slots.
func TestMCPHasItsOwnSmallerShareOfSlots(t *testing.T) {
	if mcpCLISlots >= defaultCLISlots {
		t.Fatalf("mcpCLISlots=%d leaves the page no slot of its own (defaultCLISlots=%d)", mcpCLISlots, defaultCLISlots)
	}
	if got := mcpSem.capacity(); got != mcpCLISlots {
		t.Fatalf("mcpSem capacity %d, want %d", got, mcpCLISlots)
	}
	old := cliSlotWait
	cliSlotWait = 50 * time.Millisecond
	t.Cleanup(func() { cliSlotWait = old })

	for i := 0; i < mcpCLISlots; i++ {
		if err := mcpSem.acquire(context.Background()); err != nil {
			t.Fatalf("hold MCP slot %d: %v", i, err)
		}
		t.Cleanup(mcpSem.release)
	}
	useMCPHelper(t, "echo-args")
	cs := connectMCP(t)
	text, isErr := callTool(t, cs, "search_nsf_awards", map[string]any{"query": "quantum"})
	if !isErr || !strings.Contains(text, "busy") {
		t.Fatalf("with every MCP slot held: isError=%v text=%q, want a busy error", isErr, text)
	}
	if n := cliSem.inUse(); n != 0 {
		t.Errorf("a refused MCP call holds %d shared CLI slots, want 0", n)
	}
}

// closing_before and agency are checked before the CLI runs, on both paths.
func TestSearchArgsRejectsBadDateAndAgency(t *testing.T) {
	bad := []searchRequest{
		{Query: "x", ClosingBefore: "31-12-2026"},
		{Query: "x", ClosingBefore: "2026-02-30"},
		{Query: "x", ClosingBefore: "--json"},
		{Query: "x", Agency: "NIH"},
		{Query: "x", Agency: "--rows"},
		{Query: "x", Agency: "hhs"},
	}
	for _, req := range bad {
		r := req
		if args, err := searchArgs(&r); err == nil {
			t.Errorf("%+v: accepted, argv %q", req, args)
		}
	}
	for _, code := range agencyCodes {
		if _, err := searchArgs(&searchRequest{Query: "x", Agency: code, ClosingBefore: "2026-12-31"}); err != nil {
			t.Errorf("agency %s with a valid date: %v", code, err)
		}
	}

	t.Setenv("CLI_BIN", filepath.Join(t.TempDir(), "no-such-cli"))
	cs := connectMCP(t)
	text, isErr := callTool(t, cs, "search_open_grants", map[string]any{"query": "cancer", "agency": "NIH"})
	if !isErr || !strings.Contains(text, "agency must be one of") {
		t.Errorf("MCP agency NIH: isError=%v text=%q", isErr, text)
	}
}

// agencyCodes must list exactly the option values of the page's agency select.
func TestAgencyCodesMatchThePage(t *testing.T) {
	b, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(b)
	start := strings.Index(page, `<select id="open-agency">`)
	end := strings.Index(page[start+1:], "</select>")
	if start < 0 || end < 0 {
		t.Fatal("index.html has no <select id=\"open-agency\"> ... </select>")
	}
	var got []string
	for _, part := range strings.Split(page[start:start+1+end], `<option value="`)[1:] {
		if v := part[:strings.Index(part, `"`)]; v != "" {
			got = append(got, v)
		}
	}
	if !reflect.DeepEqual(got, agencyCodes) {
		t.Errorf("page agencies %q, agencyCodes %q", got, agencyCodes)
	}
}

// nsfDoc is the part of an NSF result the tests below look at.
type nsfDoc struct {
	Awards []struct {
		ID string `json:"id"`
	} `json:"awards"`
	Keyword   string `json:"keyword"`
	Shown     int    `json:"shown"`
	Relevance struct {
		Examined int `json:"examined"`
		Matched  int `json:"matched"`
	} `json:"relevance"`
}

func (d nsfDoc) ids() []string {
	ids := []string{}
	for _, a := range d.Awards {
		ids = append(ids, a.ID)
	}
	return ids
}

// min_amount must filter BEFORE rows limits. The real CLI limits first, so a
// request for "3 awards of at least 500000" used to return the one that
// happened to sit among the 3 best matches. The tool now asks the CLI for the
// most rows it allows and cuts the filtered list to the rows asked for.
func TestMCPNSFMinAmountIsAppliedBeforeTheRowLimit(t *testing.T) {
	useMCPHelper(t, "nsf-ranked")
	cs := connectMCP(t)

	cases := []struct {
		name string
		args map[string]any
		want []string
	}{
		{"rows 3 with min_amount: the first 3 that qualify",
			map[string]any{"query": "quantum", "min_amount": 500000, "rows": 3}, []string{"A1", "A3", "A5"}},
		{"default rows with min_amount: every one that qualifies, fewer than asked",
			map[string]any{"query": "quantum", "min_amount": 500000}, []string{"A1", "A3", "A5", "A7", "A9", "A11"}},
		{"rows 100 with min_amount: every one that qualifies",
			map[string]any{"query": "quantum", "min_amount": 500000, "rows": 100}, []string{"A1", "A3", "A5", "A7", "A9", "A11"}},
		{"no min_amount: the CLI's own top rows, untouched",
			map[string]any{"query": "quantum", "rows": 3}, []string{"A0", "A1", "A2"}},
	}
	for _, c := range cases {
		text, isErr := callTool(t, cs, "search_nsf_awards", c.args)
		if isErr {
			t.Fatalf("%s: isError, text %q", c.name, text)
		}
		var doc nsfDoc
		if err := json.Unmarshal([]byte(text), &doc); err != nil {
			t.Fatalf("%s: result is not NSF JSON: %v (%q)", c.name, err, text)
		}
		if got := doc.ids(); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: award ids = %v, want %v", c.name, got, c.want)
		}
		if doc.Shown != len(c.want) {
			t.Errorf("%s: shown = %d, want %d", c.name, doc.Shown, len(c.want))
		}
		// The other fields of the CLI's answer must survive the cut: they are
		// what tells Claude how many awards were examined and matched.
		if doc.Keyword != "quantum" || doc.Relevance.Examined != 150 || doc.Relevance.Matched != len(nsfRankedAmounts) {
			t.Errorf("%s: keyword/relevance changed: %+v", c.name, doc)
		}
	}
}

// What the CLI is asked for: only an NSF search with min_amount is widened.
// Without min_amount, and for any other tool, the argv stays exactly what the
// /api handlers build (TestMCPCallsBuildTheSameArgsAsTheAPI covers NIH).
func TestMCPNSFMinAmountAsksTheCLIForTheMostRows(t *testing.T) {
	useMCPHelper(t, "echo-args")
	cs := connectMCP(t)

	withMin, _ := nsfArgs(&nsfRequest{Query: "quantum", MinAmount: 500000, Rows: maxRows})
	withoutMin, _ := nsfArgs(&nsfRequest{Query: "quantum", Rows: 5})
	cases := []struct {
		name string
		args map[string]any
		want []string
	}{
		{"min_amount widens rows to the maximum", map[string]any{"query": "quantum", "min_amount": 500000, "rows": 5}, withMin},
		{"no min_amount keeps the rows asked for", map[string]any{"query": "quantum", "rows": 5}, withoutMin},
	}
	for _, c := range cases {
		text, isErr := callTool(t, cs, "search_nsf_awards", c.args)
		if isErr {
			t.Fatalf("%s: isError, text %q", c.name, text)
		}
		var got []string
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("%s: result is not the echoed argv: %v (%q)", c.name, err, text)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: argv = %q, want %q", c.name, got, c.want)
		}
	}
}

// The measured limits of the NSF search must be in what Claude reads, or it
// reads an empty list as "no such award exists".
func TestMCPNSFToolDescriptionStatesWhatWasMeasured(t *testing.T) {
	cs := connectMCP(t)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	for _, tool := range res.Tools {
		if tool.Name != "search_nsf_awards" {
			continue
		}
		for _, want := range []string{"150", "inclusive"} {
			if !strings.Contains(tool.Description, want) {
				t.Errorf("search_nsf_awards description %q does not contain %q", tool.Description, want)
			}
		}
		return
	}
	t.Fatal("search_nsf_awards is not listed")
}
