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
	"slices"
	"strconv"
	"strings"
	"sync"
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
	case "nsf-fixture":
		nsfFixtureHelper(os.Args[1:])
		os.Exit(0)
	}
}

// nsfFixtureEnv holds, as a JSON array of strings, the fundsObligatedAmt of
// every award the nsf-fixture helper knows, best match first. The helper
// behaves like the real CLI at the pinned commit (internal/cli/nsf.go):
// relevance.matched counts every award, the list is cut to --rows FIRST, and
// only then are awards below --min-amount dropped, with an amount that is not
// a number ("", "n/a") read as 0, like sources.ParseMoney. Award i has the id
// "N<i>", unpadded, so sorting by id would NOT keep the rank order (N10 < N2).
const nsfFixtureEnv = "GRANTVERA_MCP_TEST_NSF_AMOUNTS"

// More knobs of the nsf-fixture helper, each read from the environment of the
// child process, so a test can change them between two calls:
//
//   - nsfCountEnv: a file path; every run appends one byte, so its size is the
//     number of CLI runs (see countNSFRuns).
//   - nsfGrowEnv "1": run k puts k new awards ("G0" ..) in front of the list,
//     the way NSF's pool changes between two calls. Needs nsfCountEnv.
//   - nsfFailEnv "1": exit 3 without output, like a failing CLI.
//   - nsfIncompleteEnv "1": top-level "incomplete": true (NSF paging failed).
//   - nsfDelayEnv: milliseconds to wait before printing.
//   - nsfTitleLenEnv: every award gets a "title" of this many characters.
const (
	nsfCountEnv      = "GRANTVERA_MCP_TEST_NSF_COUNT"
	nsfGrowEnv       = "GRANTVERA_MCP_TEST_NSF_GROW"
	nsfFailEnv       = "GRANTVERA_MCP_TEST_NSF_FAIL"
	nsfIncompleteEnv = "GRANTVERA_MCP_TEST_NSF_INCOMPLETE"
	nsfDelayEnv      = "GRANTVERA_MCP_TEST_NSF_DELAY_MS"
	nsfTitleLenEnv   = "GRANTVERA_MCP_TEST_NSF_TITLE_LEN"
)

func nsfFixtureHelper(args []string) {
	var amounts []string
	_ = json.Unmarshal([]byte(os.Getenv(nsfFixtureEnv)), &amounts)
	runs := 0
	if p := os.Getenv(nsfCountEnv); p != "" {
		b, _ := os.ReadFile(p)
		runs = len(b)
		if f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			_, _ = f.Write([]byte("x"))
			f.Close()
		}
	}
	if os.Getenv(nsfFailEnv) == "1" {
		os.Exit(3)
	}
	if ms, _ := strconv.Atoi(os.Getenv(nsfDelayEnv)); ms > 0 {
		time.Sleep(time.Duration(ms) * time.Millisecond)
	}
	ids := fixtureIDs(0, len(amounts))
	if os.Getenv(nsfGrowEnv) == "1" && len(amounts) > 0 {
		grown := []string{}
		for i := 0; i < runs; i++ {
			grown = append(grown, fmt.Sprintf("G%d", i))
		}
		ids = append(grown, ids...)
		amounts = append(sameAmounts(runs, amounts[0]), amounts...)
	}
	rows, minAmount := 0, 0
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--rows":
			rows, _ = strconv.Atoi(args[i+1])
		case "--min-amount":
			minAmount, _ = strconv.Atoi(args[i+1])
		}
	}
	if rows > len(amounts) {
		rows = len(amounts)
	}
	titleLen, _ := strconv.Atoi(os.Getenv(nsfTitleLenEnv))
	awards := []map[string]string{}
	for i, amount := range amounts[:rows] {
		if minAmount > 0 && fixtureMoney(amount) < int64(minAmount) {
			continue
		}
		award := map[string]string{"id": ids[i], "fundsObligatedAmt": amount}
		if titleLen > 0 {
			award["title"] = strings.Repeat("t", titleLen)
		}
		awards = append(awards, award)
	}
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
		"awards":     awards,
		"incomplete": os.Getenv(nsfIncompleteEnv) == "1",
		"keyword":    args[1],
		"relevance":  map[string]int{"examined": 150, "matched": len(amounts)},
		"shown":      len(awards),
	})
}

// countNSFRuns makes the nsf-fixture helper count its runs and returns a
// function that reads the count.
func countNSFRuns(t *testing.T) func() int {
	t.Helper()
	path := filepath.Join(t.TempDir(), "runs")
	t.Setenv(nsfCountEnv, path)
	return func() int {
		b, _ := os.ReadFile(path)
		return len(b)
	}
}

// resetNSFSnapshots empties the NSF snapshot cache, so one test never reads a
// snapshot another test's fake CLI produced for the same argv.
func resetNSFSnapshots() {
	mcpNSFCache.Lock()
	defer mcpNSFCache.Unlock()
	clear(mcpNSFCache.entries)
	clear(mcpNSFCache.inFlight)
}

// fixtureMoney reads an amount the way the CLI's sources.ParseMoney does.
func fixtureMoney(s string) int64 {
	s = strings.NewReplacer("$", "", ",", "", " ", "").Replace(strings.TrimSpace(s))
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return int64(f)
}

// useNSFFixture makes the child CLI the nsf-fixture helper with these amounts.
func useNSFFixture(t *testing.T, amounts []string) {
	t.Helper()
	b, err := json.Marshal(amounts)
	if err != nil {
		t.Fatal(err)
	}
	useMCPHelper(t, "nsf-fixture")
	t.Setenv(nsfFixtureEnv, string(b))
}

// sameAmounts returns n copies of amount.
func sameAmounts(n int, amount string) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = amount
	}
	return out
}

// fixtureIDs returns the ids N<from> .. N<to-1>.
func fixtureIDs(from, to int) []string {
	ids := []string{}
	for i := from; i < to; i++ {
		ids = append(ids, fmt.Sprintf("N%d", i))
	}
	return ids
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
	resetNSFSnapshots()
	t.Cleanup(resetNSFSnapshots)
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
// the same request. The expected argv comes from searchArgs/nihArgs/nsfArgv,
// so a tool that skipped them, or dropped a field, fails here. The NSF tool
// asks for its whole pool, nsfPoolRows, which the /api ceiling does not allow.
func TestMCPCallsBuildTheSameArgsAsTheAPI(t *testing.T) {
	useMCPHelper(t, "echo-args")
	cs := connectMCP(t)

	wantSearch, _ := searchArgs(&searchRequest{Query: "cancer", ClosingBefore: "2026-12-31", Agency: "HHS", Rows: 5})
	wantNIH, _ := nihArgs(&nihRequest{Query: "alzheimer", MinAmount: 1000000, Year: 2025})
	wantNSF := nsfArgv(&nsfRequest{Query: "quantum", MinAmount: 500000, Rows: nsfPoolRows})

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
	old := mcpSlotWait
	mcpSlotWait = 50 * time.Millisecond
	t.Cleanup(func() { mcpSlotWait = old })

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

// Claude often calls several tools at once. A call that finds every MCP slot
// held waits mcpSlotWait, not the shorter cliSlotWait, so it succeeds when a
// slot frees up in between.
func TestMCPCallWaitsLongerThanAPageRequest(t *testing.T) {
	if mcpSlotWait <= cliSlotWait {
		t.Fatalf("mcpSlotWait %v is not longer than cliSlotWait %v", mcpSlotWait, cliSlotWait)
	}
	old := cliSlotWait
	cliSlotWait = 20 * time.Millisecond
	t.Cleanup(func() { cliSlotWait = old })
	useMCPHelper(t, "echo-args")
	cs := connectMCP(t)
	for i := 0; i < mcpCLISlots; i++ {
		if err := mcpSem.acquire(context.Background()); err != nil {
			t.Fatalf("hold MCP slot %d: %v", i, err)
		}
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		for i := 0; i < mcpCLISlots; i++ {
			mcpSem.release()
		}
	}()
	if text, isErr := callTool(t, cs, "search_nih_awards", map[string]any{"query": "cancer"}); isErr {
		t.Errorf("a slot freed up after 300 ms, but the call failed: %q", text)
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

// What the CLI is asked for: every NSF search asks for the most rows, with or
// without min_amount, so every part reads one snapshot of the same CLI run.
// The other tools keep exactly the argv the /api handlers build
// (TestMCPCallsBuildTheSameArgsAsTheAPI covers them).
func TestMCPNSFMinAmountAsksTheCLIForTheMostRows(t *testing.T) {
	useMCPHelper(t, "echo-args")
	cs := connectMCP(t)

	withMin := nsfArgv(&nsfRequest{Query: "quantum", MinAmount: 500000, Rows: nsfPoolRows})
	withoutMin := nsfArgv(&nsfRequest{Query: "quantum", Rows: nsfPoolRows})
	cases := []struct {
		name string
		args map[string]any
		want []string
	}{
		{"min_amount widens rows to the maximum", map[string]any{"query": "quantum", "min_amount": 500000, "rows": 5}, withMin},
		{"no min_amount also widens rows to the maximum", map[string]any{"query": "quantum", "rows": 5}, withoutMin},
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

// nsfPageDoc is an NSF result with the paging fields the MCP tool adds.
type nsfPageDoc struct {
	nsfDoc
	Summary               string `json:"summary"`
	Part                  int    `json:"part"`
	PartsTotal            int    `json:"parts_total"`
	Total                 int    `json:"total"`
	ShownThrough          int    `json:"shown_through"`
	Status                string `json:"status"`
	NextPart              *int   `json:"next_part"`
	AmountUnknownExcluded *int   `json:"amount_unknown_excluded"`
	Incomplete            *bool  `json:"incomplete"`
}

// callNSF calls search_nsf_awards and decodes a successful result.
func callNSF(t *testing.T, cs *mcp.ClientSession, args map[string]any) (nsfPageDoc, string) {
	t.Helper()
	text, isErr := callTool(t, cs, "search_nsf_awards", args)
	if isErr {
		t.Fatalf("%v: isError, text %q", args, text)
	}
	var doc nsfPageDoc
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("%v: result is not NSF JSON: %v (%q)", args, err, text)
	}
	return doc, text
}

func intPtr(n int) *int { return &n }

func nextPartString(p *int) string {
	if p == nil {
		return "null"
	}
	return strconv.Itoa(*p)
}

// A. max_amount is inclusive, and it is checked before any process starts.
func TestMCPNSFMaxAmountIsInclusive(t *testing.T) {
	useNSFFixture(t, []string{"30000", "99999", "100000", "100001", "650000"})
	cs := connectMCP(t)

	cases := []struct {
		name string
		args map[string]any
		want []string
	}{
		{"max 100000 keeps exactly 100000", map[string]any{"query": "quantum", "max_amount": 100000}, []string{"N0", "N1", "N2"}},
		{"min and max together", map[string]any{"query": "quantum", "min_amount": 99999, "max_amount": 100000}, []string{"N1", "N2"}},
		{"min equal to max", map[string]any{"query": "quantum", "min_amount": 100000, "max_amount": 100000}, []string{"N2"}},
		{"no amount filter: every award, as today", map[string]any{"query": "quantum"}, []string{"N0", "N1", "N2", "N3", "N4"}},
	}
	for _, c := range cases {
		doc, text := callNSF(t, cs, c.args)
		if got := doc.ids(); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: award ids = %v, want %v (%s)", c.name, got, c.want, text)
		}
		if doc.Shown != len(c.want) || doc.Total != len(c.want) {
			t.Errorf("%s: shown = %d, total = %d, want %d", c.name, doc.Shown, doc.Total, len(c.want))
		}
	}
}

func TestMCPNSFMaxAmountValidation(t *testing.T) {
	t.Setenv("CLI_BIN", filepath.Join(t.TempDir(), "no-such-cli"))
	cs := connectMCP(t)
	cases := []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"query": "quantum", "max_amount": -1}, "max_amount must not be negative"},
		{map[string]any{"query": "quantum", "min_amount": 500000, "max_amount": 100000}, "max_amount (100000) is below min_amount (500000)"},
		{map[string]any{"query": "quantum", "part": 4}, "part must be between 1 and 3"},
		{map[string]any{"query": "quantum", "part": -1}, "part must be between 1 and 3"},
	}
	for _, c := range cases {
		text, isErr := callTool(t, cs, "search_nsf_awards", c.args)
		if !isErr || !strings.Contains(text, c.want) {
			t.Errorf("%v: isError=%v text=%q, want an error containing %q", c.args, isErr, text, c.want)
		}
	}
}

// B. An award whose fundsObligatedAmt is 0, empty or not a number has an
// UNKNOWN amount (NSF records 2638814, 2630533 and 2540987 show "0" while
// fundsObligated shows 50000 / 50000 / 243639). With any amount filter it is
// excluded and counted, never passed as cheap; without one nothing changes.
func TestMCPNSFUnknownAmountsAreNeverCheap(t *testing.T) {
	useNSFFixture(t, []string{"0", "", "n/a", "50000", "$75,000", "250000"})
	cs := connectMCP(t)

	cases := []struct {
		name        string
		args        map[string]any
		want        []string
		unknown     int
		summaryTail string
	}{
		{"max_amount excludes and counts unknown amounts", map[string]any{"query": "quantum", "max_amount": 100000},
			[]string{"N3", "N4"}, 3, " · done within the 150 awards examined · ⚪ 3 with unknown amount excluded"},
		{"no amount filter: every award, nothing counted", map[string]any{"query": "quantum"},
			[]string{"N0", "N1", "N2", "N3", "N4", "N5"}, 0, " · done within the 150 awards examined"},
		{"min_amount: no unknown amount gets through", map[string]any{"query": "quantum", "min_amount": 1},
			[]string{"N3", "N4", "N5"}, 0, " · done within the 150 awards examined"},
	}
	for _, c := range cases {
		doc, text := callNSF(t, cs, c.args)
		if got := doc.ids(); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: award ids = %v, want %v", c.name, got, c.want)
		}
		if doc.AmountUnknownExcluded == nil || *doc.AmountUnknownExcluded != c.unknown {
			t.Errorf("%s: amount_unknown_excluded = %v, want %d (%s)", c.name, doc.AmountUnknownExcluded, c.unknown, text)
		}
		if !strings.HasSuffix(doc.Summary, c.summaryTail) {
			t.Errorf("%s: summary %q does not end with %q", c.name, doc.Summary, c.summaryTail)
		}
	}
}

// C. Parts: the same query and filters give the same order on every call,
// part N holds awards (N-1)*rows .. N*rows-1, and the parts together are the
// CLI's ranked list, without a gap or an overlap.
func TestMCPNSFPartsFollowTheRankOrder(t *testing.T) {
	alternating := []string{}
	evenIDs := []string{}
	for i := 0; i < 40; i++ {
		alternating = append(alternating, []string{"5000", "900000"}[i%2])
		if i%2 == 0 {
			evenIDs = append(evenIDs, fmt.Sprintf("N%d", i))
		}
	}
	cases := []struct {
		name    string
		amounts []string
		args    map[string]any
		want    []string // every award, in rank order, across all parts
		pages   [][2]int // the [from, to) of each part within want
	}{
		{"no amount filter, rows 15", sameAmounts(40, "1000"), map[string]any{"query": "quantum", "rows": 15},
			fixtureIDs(0, 40), [][2]int{{0, 15}, {15, 30}, {30, 40}}},
		{"max_amount, rows 8", alternating, map[string]any{"query": "quantum", "rows": 8, "max_amount": 100000},
			evenIDs, [][2]int{{0, 8}, {8, 16}, {16, 20}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			useNSFFixture(t, c.amounts)
			cs := connectMCP(t)
			var all []string
			for i, pg := range c.pages {
				part := i + 1
				args := map[string]any{"part": part}
				for k, v := range c.args {
					args[k] = v
				}
				doc, text := callNSF(t, cs, args)
				if got := doc.ids(); !reflect.DeepEqual(got, c.want[pg[0]:pg[1]]) {
					t.Errorf("part %d: award ids = %v, want %v", part, got, c.want[pg[0]:pg[1]])
				}
				all = append(all, doc.ids()...)
				wantStatus, wantNext := "more", intPtr(part+1)
				if part == len(c.pages) {
					wantStatus, wantNext = "done", nil
				}
				if doc.Part != part || doc.PartsTotal != len(c.pages) || doc.Total != len(c.want) || doc.ShownThrough != pg[1] ||
					doc.Status != wantStatus || nextPartString(doc.NextPart) != nextPartString(wantNext) || doc.Shown != pg[1]-pg[0] {
					t.Errorf("part %d: part=%d parts_total=%d total=%d shown_through=%d status=%q next_part=%s shown=%d, want %d %d %d %d %q %s %d (%s)",
						part, doc.Part, doc.PartsTotal, doc.Total, doc.ShownThrough, doc.Status, nextPartString(doc.NextPart), doc.Shown,
						part, len(c.pages), len(c.want), pg[1], wantStatus, nextPartString(wantNext), pg[1]-pg[0], text)
				}
				if doc.Incomplete == nil || *doc.Incomplete {
					t.Errorf("part %d: incomplete = %v, want the CLI's false kept", part, doc.Incomplete)
				}
				if _, again := callNSF(t, cs, args); again != text {
					t.Errorf("part %d: two identical calls differ:\n%s\n%s", part, text, again)
				}
			}
			if !reflect.DeepEqual(all, c.want) {
				t.Errorf("parts together = %v, want %v", all, c.want)
			}
		})
	}
}

func TestMCPNSFPartBeyondTheLastIsAnError(t *testing.T) {
	useNSFFixture(t, sameAmounts(20, "1000"))
	cs := connectMCP(t)
	text, isErr := callTool(t, cs, "search_nsf_awards", map[string]any{"query": "quantum", "rows": 15, "part": 3})
	if !isErr || !strings.Contains(text, "parts_total is 2") {
		t.Errorf("part 3 of 2: isError=%v text=%q, want an error naming parts_total is 2", isErr, text)
	}
}

// A later part needs the awards before it, so it asks the CLI for the most
// rows, like part 1 (see TestMCPNSFMinAmountAsksTheCLIForTheMostRows).
func TestMCPNSFLaterPartAsksTheCLIForTheMostRows(t *testing.T) {
	useMCPHelper(t, "echo-args")
	cs := connectMCP(t)
	want := nsfArgv(&nsfRequest{Query: "quantum", Rows: nsfPoolRows})
	text, isErr := callTool(t, cs, "search_nsf_awards", map[string]any{"query": "quantum", "rows": 5, "part": 2})
	if isErr {
		t.Fatalf("isError, text %q", text)
	}
	var got []string
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatalf("result is not the echoed argv: %v (%q)", err, text)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("argv = %q, want %q", got, want)
	}
}

// "limit": more than 3 parts would be needed, or the CLI matched more awards
// than the tool can ever receive from it (nsfPoolRows), so results may be missing.
func TestMCPNSFLimitStatus(t *testing.T) {
	cases := []struct {
		name    string
		amounts []string
		args    map[string]any
		summary string
		parts   int
		total   int
	}{
		{"more than 3 parts needed", sameAmounts(100, "1000"), map[string]any{"query": "quantum", "rows": 15, "part": 3},
			"🔴 Part 3/3 · 45 of 100 · limit reached · results may be missing, narrow the search", 3, 100},
		{"matched beyond what the CLI hands over", sameAmounts(175, "1000"), map[string]any{"query": "quantum", "rows": 100, "part": 2},
			"🔴 Part 2/2 · 150 of 150 · limit reached · results may be missing, narrow the search", 2, 150},
		{"matched beyond what the CLI hands over, with max_amount", sameAmounts(175, "1000"), map[string]any{"query": "quantum", "rows": 100, "part": 2, "max_amount": 5000},
			"🔴 Part 2/2 · 150 of 150 · limit reached · results may be missing, narrow the search", 2, 150},
		{"a small search is done in one part", sameAmounts(5, "1000"), map[string]any{"query": "quantum"},
			"🟢 Part 1/1 · 5 of 5 · done within the 150 awards examined", 1, 5},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			useNSFFixture(t, c.amounts)
			cs := connectMCP(t)
			doc, text := callNSF(t, cs, c.args)
			if doc.Summary != c.summary {
				t.Errorf("summary = %q, want %q", doc.Summary, c.summary)
			}
			wantStatus := "limit"
			if strings.HasPrefix(c.summary, "🟢") {
				wantStatus = "done"
			}
			if doc.Status != wantStatus || doc.NextPart != nil || doc.PartsTotal != c.parts || doc.Total != c.total {
				t.Errorf("status=%q next_part=%s parts_total=%d total=%d, want %q null %d %d (%s)",
					doc.Status, nextPartString(doc.NextPart), doc.PartsTotal, doc.Total, wantStatus, c.parts, c.total, text)
			}
		})
	}
}

// nsfCLIOutput builds a CLI result with n awards whose titles are titleLen long.
func nsfCLIOutput(n, titleLen int) []byte {
	awards := []map[string]string{}
	for i := 0; i < n; i++ {
		awards = append(awards, map[string]string{"id": fmt.Sprintf("N%d", i), "fundsObligatedAmt": "1000", "title": strings.Repeat("t", titleLen)})
	}
	b, _ := json.Marshal(map[string]any{
		"awards": awards, "incomplete": false, "keyword": "quantum",
		"relevance": map[string]int{"examined": 150, "matched": n}, "shown": n,
	})
	return b
}

// D. The summary line, exactly, and first in the JSON. A total of 260 cannot
// come out of the real CLI (the tool takes at most nsfPoolRows from it), so this
// case runs pageNSFResult directly with a larger reach.
func TestNSFSummaryLines(t *testing.T) {
	out := nsfCLIOutput(260, 10)
	want := []string{
		"🟡 Part 1/3 · 100 of 260 · ▶ next part=2",
		"🟡 Part 2/3 · 200 of 260 · ▶ next part=3",
		"🟢 Part 3/3 · 260 of 260 · done within the 150 awards examined",
	}
	for i, w := range want {
		got, err := pageNSFResult(out, nsfPageOptions{Size: 100, Part: i + 1, Reach: 300})
		if err != nil {
			t.Fatalf("part %d: %v", i+1, err)
		}
		if !strings.HasPrefix(string(got), `{"summary":"`) {
			t.Errorf("part %d: summary is not the first field: %.60s", i+1, got)
		}
		var doc nsfPageDoc
		if err := json.Unmarshal(got, &doc); err != nil {
			t.Fatalf("part %d: %v (%.80s)", i+1, err, got)
		}
		if doc.Summary != w {
			t.Errorf("part %d: summary = %q, want %q", i+1, doc.Summary, w)
		}
	}

	lines := []struct {
		info nsfPageInfo
		want string
	}{
		{nsfPageInfo{Part: 3, PartsTotal: 3, ShownThrough: 300, Total: 340, Status: "limit"},
			"🔴 Part 3/3 · 300 of 340 · limit reached · results may be missing, narrow the search"},
		{nsfPageInfo{Part: 1, PartsTotal: 2, ShownThrough: 15, Total: 20, Status: "more", NextPart: intPtr(2), UnknownExcluded: 3},
			"🟡 Part 1/2 · 15 of 20 · ▶ next part=2 · ⚪ 3 with unknown amount excluded"},
	}
	for _, l := range lines {
		if got := l.info.summary(); got != l.want {
			t.Errorf("summary = %q, want %q", got, l.want)
		}
	}
}

// Parts are cut small enough that every part stays under the result cap, and
// they still follow one another without a gap.
func TestNSFPartsStayUnderTheResultCap(t *testing.T) {
	out := nsfCLIOutput(100, 3000)
	var all []string
	for part := 1; part <= 3; part++ {
		got, err := pageNSFResult(out, nsfPageOptions{Size: 100, Part: part, Reach: maxRows})
		if err != nil {
			break // this search has fewer than 3 parts
		}
		if len(got) > mcpMaxResultBytes {
			t.Errorf("part %d is %d bytes, above %d", part, len(got), mcpMaxResultBytes)
		}
		var doc nsfPageDoc
		if err := json.Unmarshal(got, &doc); err != nil {
			t.Fatalf("part %d: %v (%.80s)", part, err, got)
		}
		all = append(all, doc.ids()...)
	}
	if len(all) < 2 || !reflect.DeepEqual(all, fixtureIDs(0, len(all))) {
		t.Errorf("parts together = %v, want N0.. in order", all)
	}
}

// E. The tool description says what the paging fields mean, as facts.
func TestMCPNSFToolDescriptionExplainsTheParts(t *testing.T) {
	d := listedTool(t, "search_nsf_awards").Description
	for _, want := range []string{
		"Status more means that another part exists; part=next_part returns it. A search has at most 3 parts.",
		"Status limit means that matches may be missing.",
		"min_amount and max_amount are inclusive", "150", "does not prove",
	} {
		if !strings.Contains(d, want) {
			t.Errorf("search_nsf_awards description %q does not contain %q", d, want)
		}
	}
}

// Anthropic's connector directory rejects descriptions that tell Claude how to
// behave. Every text the server sends about itself must only state facts.
func TestMCPTextsDoNotInstructTheModel(t *testing.T) {
	cs := connectMCP(t)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	if len(res.Tools) != 3 {
		t.Fatalf("%d tools listed, want 3", len(res.Tools))
	}
	texts := map[string]string{"instructions": mcpInstructions}
	for _, tool := range res.Tools {
		texts[tool.Name] = tool.Description
	}
	for name, text := range texts {
		for _, bad := range []string{"the user", "yourself", "do not ", "don't", "you must", "always ", "never ", "call this tool", "print ", "verify ", "check that"} {
			if strings.Contains(strings.ToLower(text), bad) {
				t.Errorf("%s contains %q: %q", name, bad, text)
			}
		}
	}
}

// ---- One snapshot per search (the NSF snapshot cache) ----

// nsfArgsWithPart returns a copy of args with "part" set.
func nsfArgsWithPart(args map[string]any, part int) map[string]any {
	out := map[string]any{"part": part}
	for k, v := range args {
		out[k] = v
	}
	return out
}

// Parts of one search come from ONE CLI run. The fake CLI grows its list on
// every run, the way NSF's pool changed between the parts of the live search
// "quantum, max_amount 100000, rows 5" (totals 16, 15, 16; award 2627739 in
// two parts). With one snapshot, every part has the same total and no award
// appears twice or goes missing.
func TestMCPNSFPartsShareOneSnapshot(t *testing.T) {
	useNSFFixture(t, sameAmounts(12, "1000"))
	runs := countNSFRuns(t)
	t.Setenv(nsfGrowEnv, "1")
	cs := connectMCP(t)

	base := map[string]any{"query": "quantum", "max_amount": 100000, "rows": 5}
	seen := map[string]int{}
	var all []string
	for part := 1; part <= 3; part++ {
		doc, text := callNSF(t, cs, nsfArgsWithPart(base, part))
		if doc.Total != 12 {
			t.Errorf("part %d: total = %d, want 12 in every part (%s)", part, doc.Total, text)
		}
		for _, id := range doc.ids() {
			if p, dup := seen[id]; dup {
				t.Errorf("award %s is in part %d and part %d", id, p, part)
			}
			seen[id] = part
		}
		all = append(all, doc.ids()...)
	}
	if n := runs(); n != 1 {
		t.Errorf("parts 1-3 ran the CLI %d times, want 1", n)
	}
	if !reflect.DeepEqual(all, fixtureIDs(0, 12)) {
		t.Errorf("parts together = %v, want %v", all, fixtureIDs(0, 12))
	}
}

// The key is the CLI argv: query and min_amount change it; max_amount, rows
// and part are applied after the cache and reuse the snapshot.
func TestMCPNSFSnapshotKey(t *testing.T) {
	useNSFFixture(t, sameAmounts(12, "1000"))
	runs := countNSFRuns(t)
	cs := connectMCP(t)

	steps := []struct {
		name string
		args map[string]any
		runs int
	}{
		{"first call", map[string]any{"query": "quantum", "rows": 5}, 1},
		{"other max_amount reuses", map[string]any{"query": "quantum", "rows": 5, "max_amount": 50000}, 1},
		{"other rows reuses", map[string]any{"query": "quantum", "rows": 7}, 1},
		{"other part reuses", map[string]any{"query": "quantum", "rows": 5, "part": 2}, 1},
		{"other query runs again", map[string]any{"query": "photonics", "rows": 5}, 2},
		{"other min_amount runs again", map[string]any{"query": "quantum", "rows": 5, "min_amount": 500}, 3},
	}
	for _, s := range steps {
		callNSF(t, cs, s.args)
		if n := runs(); n != s.runs {
			t.Errorf("%s: CLI runs = %d, want %d", s.name, n, s.runs)
		}
	}
}

// fakeClock replaces mcpNow for one test.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func useFakeClock(t *testing.T) *fakeClock {
	t.Helper()
	c := &fakeClock{now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	old := mcpNow
	mcpNow = c.Now
	t.Cleanup(func() { mcpNow = old })
	return c
}

func TestMCPNSFSnapshotExpires(t *testing.T) {
	clock := useFakeClock(t)
	useNSFFixture(t, sameAmounts(12, "1000"))
	runs := countNSFRuns(t)
	cs := connectMCP(t)
	args := map[string]any{"query": "quantum", "rows": 5}

	callNSF(t, cs, args)
	clock.Add(mcpNSFSnapshotTTL - time.Second)
	callNSF(t, cs, args)
	if n := runs(); n != 1 {
		t.Errorf("1 second before the TTL: CLI runs = %d, want 1", n)
	}
	clock.Add(2 * time.Second) // TTL + 1 second after the first run
	callNSF(t, cs, args)
	if n := runs(); n != 2 {
		t.Errorf("TTL + 1 second: CLI runs = %d, want 2", n)
	}
}

// A failed run is never stored: the next identical call runs the CLI again,
// and that successful run is stored.
func TestMCPNSFErrorIsNotStored(t *testing.T) {
	useNSFFixture(t, sameAmounts(12, "1000"))
	runs := countNSFRuns(t)
	cs := connectMCP(t)
	args := map[string]any{"query": "quantum", "rows": 5}

	t.Setenv(nsfFailEnv, "1")
	if text, isErr := callTool(t, cs, "search_nsf_awards", args); !isErr {
		t.Fatalf("failing CLI: isError is false, text %q", text)
	}
	t.Setenv(nsfFailEnv, "")
	callNSF(t, cs, args)
	callNSF(t, cs, args)
	if n := runs(); n != 2 {
		t.Errorf("error, then two identical calls: CLI runs = %d, want 2", n)
	}
}

// A result with incomplete=true (NSF paging failed) is never stored: a retry
// must fetch again.
func TestMCPNSFIncompleteIsNotStored(t *testing.T) {
	useNSFFixture(t, sameAmounts(12, "1000"))
	runs := countNSFRuns(t)
	cs := connectMCP(t)
	args := map[string]any{"query": "quantum", "rows": 20}

	t.Setenv(nsfIncompleteEnv, "1")
	doc, text := callNSF(t, cs, args)
	if doc.Status != "limit" || !strings.HasSuffix(doc.Summary, " · NSF paging failed, retry later") {
		t.Errorf("incomplete: status=%q summary=%q, want limit and the paging suffix (%s)", doc.Status, doc.Summary, text)
	}
	callNSF(t, cs, args)
	t.Setenv(nsfIncompleteEnv, "")
	callNSF(t, cs, args)
	callNSF(t, cs, args)
	if n := runs(); n != 3 {
		t.Errorf("two incomplete calls, then two complete ones: CLI runs = %d, want 3", n)
	}
}

// Concurrent identical calls share one CLI run.
func TestMCPNSFConcurrentCallsShareOneRun(t *testing.T) {
	useNSFFixture(t, sameAmounts(12, "1000"))
	runs := countNSFRuns(t)
	t.Setenv(nsfDelayEnv, "400")

	const n = 8
	texts := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, _, err := mcpNSF(context.Background(), nil, mcpNSFInput{Query: "quantum", Rows: 5})
			if err != nil {
				errs[i] = err
				return
			}
			texts[i] = res.Content[0].(*mcp.TextContent).Text
		}(i)
	}
	wg.Wait()
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("call %d: %v", i, errs[i])
		}
		if texts[i] != texts[0] {
			t.Errorf("call %d differs from call 0:\n%s\n%s", i, texts[i], texts[0])
		}
	}
	if got := runs(); got != 1 {
		t.Errorf("%d concurrent identical calls ran the CLI %d times, want 1", n, got)
	}
}

// The 17th distinct search evicts the oldest snapshot, and only that one.
func TestMCPNSFEvictsTheOldestSnapshot(t *testing.T) {
	useNSFFixture(t, sameAmounts(3, "1000"))
	runs := countNSFRuns(t)
	cs := connectMCP(t)
	query := func(i int) map[string]any { return map[string]any{"query": fmt.Sprintf("q%d", i)} }

	for i := 0; i <= mcpNSFSnapshotMax; i++ {
		callNSF(t, cs, query(i))
	}
	if n := runs(); n != mcpNSFSnapshotMax+1 {
		t.Fatalf("%d distinct searches: CLI runs = %d", mcpNSFSnapshotMax+1, n)
	}
	callNSF(t, cs, query(mcpNSFSnapshotMax))
	callNSF(t, cs, query(1))
	if n := runs(); n != mcpNSFSnapshotMax+1 {
		t.Errorf("the newest and the second oldest search: CLI runs = %d, want %d (still stored)", n, mcpNSFSnapshotMax+1)
	}
	callNSF(t, cs, query(0))
	if n := runs(); n != mcpNSFSnapshotMax+2 {
		t.Errorf("the oldest search: CLI runs = %d, want %d (evicted)", n, mcpNSFSnapshotMax+2)
	}
}

// A cache hit runs no process, so it takes no slot: with every MCP slot held,
// a stored search still answers.
func TestMCPNSFCacheHitTakesNoSlot(t *testing.T) {
	useNSFFixture(t, sameAmounts(12, "1000"))
	cs := connectMCP(t)
	args := map[string]any{"query": "quantum", "rows": 5}
	callNSF(t, cs, args)

	old := mcpSlotWait
	mcpSlotWait = 50 * time.Millisecond
	t.Cleanup(func() { mcpSlotWait = old })
	for i := 0; i < mcpCLISlots; i++ {
		if err := mcpSem.acquire(context.Background()); err != nil {
			t.Fatalf("hold MCP slot %d: %v", i, err)
		}
		t.Cleanup(mcpSem.release)
	}
	if text, isErr := callTool(t, cs, "search_nsf_awards", nsfArgsWithPart(args, 2)); isErr {
		t.Errorf("stored search with every MCP slot held: isError, text %q", text)
	}
}

// ---- Honest wording ----

// nsfRawOutput builds a CLI result with these amounts, this relevance object
// (nil means no relevance field) and this incomplete flag.
func nsfRawOutput(amounts []string, relevance map[string]int, incomplete bool) []byte {
	awards := []map[string]string{}
	for i, a := range amounts {
		awards = append(awards, map[string]string{"id": fmt.Sprintf("N%d", i), "fundsObligatedAmt": a})
	}
	doc := map[string]any{"awards": awards, "incomplete": incomplete, "keyword": "quantum", "shown": len(awards)}
	if relevance != nil {
		doc["relevance"] = relevance
	}
	b, _ := json.Marshal(doc)
	return b
}

// pageDoc runs pageNSFResult and decodes the result.
func pageDoc(t *testing.T, out []byte, o nsfPageOptions) nsfPageDoc {
	t.Helper()
	got, err := pageNSFResult(out, o)
	if err != nil {
		t.Fatalf("pageNSFResult: %v", err)
	}
	var doc nsfPageDoc
	if err := json.Unmarshal(got, &doc); err != nil {
		t.Fatalf("%v (%.80s)", err, got)
	}
	return doc
}

// "done" is done within the awards examined, never a complete search.
func TestNSFDoneNamesTheAwardsExamined(t *testing.T) {
	five := sameAmounts(5, "1000")
	opt := nsfPageOptions{Size: 15, Part: 1, Reach: maxRows}
	cases := []struct {
		name      string
		relevance map[string]int
		want      string
	}{
		{"examined present", map[string]int{"examined": 150, "matched": 5},
			"🟢 Part 1/1 · 5 of 5 · done within the 150 awards examined"},
		{"examined absent", map[string]int{"matched": 5},
			"🟢 Part 1/1 · 5 of 5 · done within the awards examined"},
		{"examined 0", map[string]int{"examined": 0, "matched": 5},
			"🟢 Part 1/1 · 5 of 5 · done within the awards examined"},
		{"no relevance at all", nil,
			"🟢 Part 1/1 · 5 of 5 · done within the awards examined"},
	}
	for _, c := range cases {
		doc := pageDoc(t, nsfRawOutput(five, c.relevance, false), opt)
		if doc.Summary != c.want || doc.Status != "done" {
			t.Errorf("%s: status=%q summary=%q, want done %q", c.name, doc.Status, doc.Summary, c.want)
		}
	}
}

// incomplete=true: the last part is "limit" with the paging suffix, an earlier
// part stays "more", and the incomplete field itself is kept.
func TestNSFIncompleteOnlyChangesTheLastPart(t *testing.T) {
	rel := map[string]int{"examined": 150, "matched": 30}
	out := nsfRawOutput(sameAmounts(30, "1000"), rel, true)
	cases := []struct {
		part    int
		status  string
		summary string
	}{
		{1, "more", "🟡 Part 1/2 · 15 of 30 · ▶ next part=2"},
		{2, "limit", "🔴 Part 2/2 · 30 of 30 · limit reached · results may be missing, narrow the search · NSF paging failed, retry later"},
	}
	for _, c := range cases {
		doc := pageDoc(t, out, nsfPageOptions{Size: 15, Part: c.part, Reach: maxRows})
		if doc.Status != c.status || doc.Summary != c.summary {
			t.Errorf("part %d: status=%q summary=%q, want %q %q", c.part, doc.Status, doc.Summary, c.status, c.summary)
		}
		if doc.Incomplete == nil || !*doc.Incomplete {
			t.Errorf("part %d: incomplete = %v, want the CLI's true kept", c.part, doc.Incomplete)
		}
	}

	one := pageDoc(t, nsfRawOutput(sameAmounts(5, "1000"), map[string]int{"examined": 150, "matched": 5}, true),
		nsfPageOptions{Size: 15, Part: 1, Reach: maxRows})
	if want := "🔴 Part 1/1 · 5 of 5 · limit reached · results may be missing, narrow the search · NSF paging failed, retry later"; one.Status != "limit" || one.Summary != want {
		t.Errorf("single part: status=%q summary=%q, want limit %q", one.Status, one.Summary, want)
	}
}

// The paging suffix comes after "narrow the search" and before the
// unknown-amount suffix.
func TestNSFIncompleteSuffixOrder(t *testing.T) {
	out := nsfRawOutput([]string{"0", "50000", "", "60000"}, map[string]int{"examined": 150, "matched": 4}, true)
	doc := pageDoc(t, out, nsfPageOptions{MaxAmount: 100000, Size: 15, Part: 1, Reach: maxRows})
	want := "🔴 Part 1/1 · 2 of 2 · limit reached · results may be missing, narrow the search · NSF paging failed, retry later · ⚪ 2 with unknown amount excluded"
	if doc.Summary != want {
		t.Errorf("summary = %q, want %q", doc.Summary, want)
	}
}

func TestMCPNSFToolDescriptionSaysDoneIsNotExhaustive(t *testing.T) {
	const sentence = "Status done means done within the examined awards, not that NSF has no more matching awards."
	cs := connectMCP(t)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	for _, tool := range res.Tools {
		if tool.Name == "search_nsf_awards" {
			if !strings.Contains(tool.Description, sentence) {
				t.Errorf("search_nsf_awards description %q does not contain %q", tool.Description, sentence)
			}
			return
		}
	}
	t.Fatal("search_nsf_awards is not listed")
}

// ---- The whole NSF pool: the MCP NSF snapshot asks the CLI for rows 150 ----
//
// The CLI ranks one pool of at most 150 awards (nsfPoolPages 6 x nsfPageSize
// 25, cli-src/internal/sources/nsf.go) and cuts the ranked list to --rows only
// afterwards. Live "quantum" matched 117-125 of them; with rows 100 the tool
// never saw the rest. These tests use literal numbers on purpose, so a change
// of the constant cannot move the expectation with it.

// nsfWholePoolArgv is the argv the MCP NSF tool must hand the CLI.
func nsfWholePoolArgv(query string, minAmount int) []string {
	args := []string{"nsf", query, "--rows", "150"}
	if minAmount > 0 {
		args = append(args, "--min-amount", strconv.Itoa(minAmount))
	}
	return append(args, "--json")
}

// Every NSF call asks for the whole pool, rows 150, and the snapshot key is
// that exact argv.
func TestMCPNSFAsksTheCLIForTheWholePool(t *testing.T) {
	useMCPHelper(t, "echo-args")
	cs := connectMCP(t)
	cases := []struct {
		name string
		args map[string]any
		want []string
	}{
		{"part 1", map[string]any{"query": "quantum", "rows": 5}, nsfWholePoolArgv("quantum", 0)},
		{"part 2", map[string]any{"query": "quantum", "rows": 5, "part": 2}, nsfWholePoolArgv("quantum", 0)},
		{"min_amount, rows 100", map[string]any{"query": "quantum", "min_amount": 500000, "rows": 100}, nsfWholePoolArgv("quantum", 500000)},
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
	mcpNSFCache.Lock()
	keys := map[string]bool{}
	for k := range mcpNSFCache.entries {
		keys[k] = true
	}
	mcpNSFCache.Unlock()
	wantKeys := map[string]bool{
		strings.Join(nsfWholePoolArgv("quantum", 0), "\x00"):      true,
		strings.Join(nsfWholePoolArgv("quantum", 500000), "\x00"): true,
	}
	if !reflect.DeepEqual(keys, wantKeys) {
		t.Errorf("snapshot keys = %v, want %v", keys, wantKeys)
	}
}

// An award ranked 120, beyond the old 100, is in the part where its rank puts
// it, and the totals count it.
func TestMCPNSFAwardBeyondRank100IsReachable(t *testing.T) {
	useNSFFixture(t, sameAmounts(140, "1000"))
	cs := connectMCP(t)
	for part, want := range [][]string{fixtureIDs(0, 50), fixtureIDs(50, 100), fixtureIDs(100, 140)} {
		doc, text := callNSF(t, cs, map[string]any{"query": "quantum", "rows": 50, "part": part + 1})
		if got := doc.ids(); !reflect.DeepEqual(got, want) {
			t.Errorf("part %d: award ids = %v, want %v", part+1, got, want)
		}
		if doc.Total != 140 || doc.PartsTotal != 3 {
			t.Errorf("part %d: total = %d, parts_total = %d, want 140 and 3 (%.200s)", part+1, doc.Total, doc.PartsTotal, text)
		}
		if part == 2 && !slices.Contains(doc.ids(), "N120") {
			t.Errorf("part 3 does not hold N120: %v", doc.ids())
		}
	}
}

// max_amount that keeps only the awards ranked 101-150 finds them; with rows
// 100 the tool never saw them and the result was empty.
func TestMCPNSFMaxAmountSeesRanks101To150(t *testing.T) {
	amounts := append(sameAmounts(100, "900000"), sameAmounts(50, "5000")...)
	useNSFFixture(t, amounts)
	cs := connectMCP(t)
	doc, text := callNSF(t, cs, map[string]any{"query": "quantum", "max_amount": 100000, "rows": 50})
	if got := doc.ids(); !reflect.DeepEqual(got, fixtureIDs(100, 150)) {
		t.Errorf("award ids = %v, want N100..N149", got)
	}
	want := "🟢 Part 1/1 · 50 of 50 · done within the 150 awards examined"
	if doc.Total != 50 || doc.Status != "done" || doc.Summary != want {
		t.Errorf("total = %d, status = %q, summary = %q, want 50, done, %q (%.200s)", doc.Total, doc.Status, doc.Summary, want, text)
	}
}

// done and limit with the whole pool: matched 140 or 150 fits and is done;
// matched above the 150 the CLI ranks, or more than 3 parts, is still limit.
func TestMCPNSFStatusWithTheWholePool(t *testing.T) {
	cases := []struct {
		name    string
		amounts []string
		args    map[string]any
		summary string
		status  string
		parts   int
		total   int
	}{
		{"matched 140, part 1", sameAmounts(140, "1000"), map[string]any{"query": "quantum", "rows": 100},
			"🟡 Part 1/2 · 100 of 140 · ▶ next part=2", "more", 2, 140},
		{"matched 140, part 2 is done", sameAmounts(140, "1000"), map[string]any{"query": "quantum", "rows": 100, "part": 2},
			"🟢 Part 2/2 · 140 of 140 · done within the 150 awards examined", "done", 2, 140},
		{"matched 150 is done", sameAmounts(150, "1000"), map[string]any{"query": "quantum", "rows": 100, "part": 2},
			"🟢 Part 2/2 · 150 of 150 · done within the 150 awards examined", "done", 2, 150},
		{"matched 151 is above the pool", sameAmounts(151, "1000"), map[string]any{"query": "quantum", "rows": 100, "part": 2},
			"🔴 Part 2/2 · 150 of 150 · limit reached · results may be missing, narrow the search", "limit", 2, 150},
		{"matched above the pool, with max_amount", sameAmounts(160, "1000"), map[string]any{"query": "quantum", "rows": 100, "part": 2, "max_amount": 5000},
			"🔴 Part 2/2 · 150 of 150 · limit reached · results may be missing, narrow the search", "limit", 2, 150},
		{"more than 3 parts needed", sameAmounts(140, "1000"), map[string]any{"query": "quantum", "rows": 15, "part": 3},
			"🔴 Part 3/3 · 45 of 140 · limit reached · results may be missing, narrow the search", "limit", 3, 140},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			useNSFFixture(t, c.amounts)
			cs := connectMCP(t)
			doc, text := callNSF(t, cs, c.args)
			if doc.Summary != c.summary || doc.Status != c.status || doc.PartsTotal != c.parts || doc.Total != c.total {
				t.Errorf("summary=%q status=%q parts_total=%d total=%d, want %q %q %d %d (%.200s)",
					doc.Summary, doc.Status, doc.PartsTotal, doc.Total, c.summary, c.status, c.parts, c.total, text)
			}
		})
	}
}

// No part of a 150-award search exceeds the result cap: awards of realistic
// size (the longest live award, "climate" 2026-12-01, was 374 bytes compact;
// a 330-character title gives about 380) and awards about ten times that.
func TestMCPNSFPartsOf150StayUnderTheCap(t *testing.T) {
	cases := []struct {
		name     string
		titleLen string
		parts    int
		through  int // shown_through of the last part
	}{
		{"realistic awards", "330", 2, 150},
		{"3000-character titles", "3000", 3, 135},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			useNSFFixture(t, sameAmounts(150, "1000"))
			t.Setenv(nsfTitleLenEnv, c.titleLen)
			cs := connectMCP(t)
			var all []string
			for part := 1; part <= c.parts; part++ {
				doc, text := callNSF(t, cs, map[string]any{"query": "quantum", "rows": 100, "part": part})
				if len(text) > mcpMaxResultBytes {
					t.Errorf("part %d is %d bytes, above %d", part, len(text), mcpMaxResultBytes)
				}
				if doc.Total != 150 || doc.PartsTotal != c.parts {
					t.Errorf("part %d: total = %d, parts_total = %d, want 150 and %d", part, doc.Total, doc.PartsTotal, c.parts)
				}
				if part == c.parts && doc.ShownThrough != c.through {
					t.Errorf("last part: shown_through = %d, want %d", doc.ShownThrough, c.through)
				}
				all = append(all, doc.ids()...)
			}
			if !reflect.DeepEqual(all, fixtureIDs(0, c.through)) {
				t.Errorf("parts together = %d awards, want N0..N%d in order", len(all), c.through-1)
			}
		})
	}
}

// The web page's /api endpoints keep their ceiling of 100, /api/nsf included,
// and so does the rows per part of the MCP NSF tool: only the CLI argv of the
// MCP NSF snapshot asks for the whole pool. Both sides of the boundary, as
// literal numbers.
func TestAPIRowsCeilingStays100(t *testing.T) {
	missingCLI(t)
	for _, ep := range apiEndpoints() {
		if code, body := postBody(t, ep, `{"query":"cancer","rows":100}`); code != http.StatusBadGateway {
			t.Errorf("%s: rows=100 gave %d, want 502 (reached the CLI) (body: %s)", ep.name, code, body)
		}
		code, body := postBody(t, ep, `{"query":"cancer","rows":101}`)
		if code != http.StatusBadRequest || !strings.Contains(body, "rows must be at most 100") {
			t.Errorf("%s: rows=101 gave %d %q, want 400 rows must be at most 100", ep.name, code, body)
		}
	}
	cs := connectMCP(t)
	if text, isErr := callTool(t, cs, "search_nsf_awards", map[string]any{"query": "quantum", "rows": 101}); !isErr || !strings.Contains(text, "rows must be at most 100") {
		t.Errorf("MCP NSF rows=101: isError=%v text=%q, want rows must be at most 100", isErr, text)
	}
}

// nihRequestFromJSON decodes an /api/nih body the way the handler does, with
// unknown fields refused, so a test can set include_centers without naming a
// Go field.
func nihRequestFromJSON(t *testing.T, body string) *nihRequest {
	t.Helper()
	var req nihRequest
	dec := json.NewDecoder(strings.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return &req
}

// include_centers adds --include-centers right before --json; without it the
// argv is the one nihArgs built before the field existed.
func TestNIHArgsIncludeCenters(t *testing.T) {
	today := []string{"nih", "alzheimer", "--rows", "15", "--min-amount", "1000000", "--year", "2025", "--json"}
	withCenters := []string{"nih", "alzheimer", "--rows", "15", "--min-amount", "1000000", "--year", "2025", "--include-centers", "--json"}
	cases := []struct {
		body string
		want []string
	}{
		{`{"query":"alzheimer","min_amount":1000000,"year":2025}`, today},
		{`{"query":"alzheimer","min_amount":1000000,"year":2025,"include_centers":false}`, today},
		{`{"query":"alzheimer","min_amount":1000000,"year":2025,"include_centers":true}`, withCenters},
	}
	for _, c := range cases {
		got, err := nihArgs(nihRequestFromJSON(t, c.body))
		if err != nil {
			t.Fatalf("%s: %v", c.body, err)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: argv = %q, want %q", c.body, got, c.want)
		}
	}
	// omitempty: a request without centers marshals without the field.
	if b, _ := json.Marshal(nihRequestFromJSON(t, `{"query":"alzheimer","include_centers":false}`)); strings.Contains(string(b), "include_centers") {
		t.Errorf("include_centers false is marshalled: %s", b)
	}
}

// /api/nih decodes with DisallowUnknownFields, so the field must exist on
// nihRequest; with the echo-args helper the response is the argv the CLI got.
func TestAPINIHAcceptsIncludeCenters(t *testing.T) {
	useMCPHelper(t, "echo-args")
	ep := apiEndpoint{"nih", "/api/nih", handleNIH}
	for _, c := range []struct {
		body string
		flag bool
	}{
		{`{"query":"alzheimer","include_centers":true}`, true},
		{`{"query":"alzheimer","include_centers":false}`, false},
		{`{"query":"alzheimer"}`, false},
	} {
		code, body := postBody(t, ep, c.body)
		if code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200 (body: %s)", c.body, code, body)
		}
		var got []string
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatalf("%s: response is not the echoed argv: %v (%q)", c.body, err, body)
		}
		if has := slices.Contains(got, "--include-centers"); has != c.flag {
			t.Errorf("%s: argv %q has --include-centers = %v, want %v", c.body, got, has, c.flag)
		}
	}
}

// The MCP NIH tool passes include_centers on: the argv equals nihArgs's.
func TestMCPNIHIncludeCentersBuildsTheSameArgsAsTheAPI(t *testing.T) {
	useMCPHelper(t, "echo-args")
	cs := connectMCP(t)
	for _, centers := range []bool{true, false} {
		want, err := nihArgs(nihRequestFromJSON(t, fmt.Sprintf(`{"query":"alzheimer","year":2025,"include_centers":%v}`, centers)))
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(want, "--include-centers") != centers {
			t.Fatalf("include_centers %v: nihArgs argv %q", centers, want)
		}
		text, isErr := callTool(t, cs, "search_nih_awards", map[string]any{"query": "alzheimer", "year": 2025, "include_centers": centers})
		if isErr {
			t.Fatalf("include_centers %v: isError, text %q", centers, text)
		}
		var got []string
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("include_centers %v: result is not the echoed argv: %v (%q)", centers, err, text)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("include_centers %v: argv = %q, want %q", centers, got, want)
		}
	}
}

// listedTool returns one tool as tools/list shows it.
func listedTool(t *testing.T, name string) *mcp.Tool {
	t.Helper()
	res, err := connectMCP(t).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	for _, tool := range res.Tools {
		if tool.Name == name {
			return tool
		}
	}
	t.Fatalf("%s is not listed", name)
	return nil
}

// include_centers is an optional boolean in the schema Claude reads.
func TestMCPNIHSchemaHasOptionalIncludeCenters(t *testing.T) {
	b, err := json.Marshal(listedTool(t, "search_nih_awards").InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Required   []string `json:"required"`
		Properties map[string]struct {
			Type        any    `json:"type"`
			Description string `json:"description"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(b, &schema); err != nil {
		t.Fatal(err)
	}
	p, ok := schema.Properties["include_centers"]
	if !ok {
		t.Fatalf("schema has no include_centers property: %s", b)
	}
	if p.Type != "boolean" {
		t.Errorf("include_centers type = %v, want boolean", p.Type)
	}
	if slices.Contains(schema.Required, "include_centers") {
		t.Errorf("include_centers is required: %v", schema.Required)
	}
	if !strings.Contains(p.Description, "default false") {
		t.Errorf("include_centers description %q does not say default false", p.Description)
	}
}

// What was measured on the live server (2026-12-03) must be in what Claude
// reads, and the first sentence of each description stays as it was.
func TestMCPNIHAndOpenGrantsDescriptionsStateWhatWasMeasured(t *testing.T) {
	cases := []struct {
		tool  string
		first string
		want  []string
	}{
		{"search_nih_awards", "Search grants already AWARDED by NIH (NIH RePORTER) by keyword. ",
			[]string{"title and abstract", "excluded", "include_centers", "largest first", "award records", "ignores min_amount"}},
		{"search_open_grants", "Search OPEN funding opportunities on Grants.gov by keyword. ",
			[]string{"newest first", "shown", "totalHits"}},
	}
	for _, c := range cases {
		d := listedTool(t, c.tool).Description
		if !strings.HasPrefix(d, c.first) {
			t.Errorf("%s description %q does not start with %q", c.tool, d, c.first)
		}
		for _, w := range c.want {
			if !strings.Contains(d, w) {
				t.Errorf("%s description %q does not contain %q", c.tool, d, w)
			}
		}
	}
}
