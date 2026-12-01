package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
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
const mcpHelperEnv = "GRANTVERA_MCP_TEST_HELPER"

func init() {
	switch os.Getenv(mcpHelperEnv) {
	case "echo-args":
		_ = json.NewEncoder(os.Stdout).Encode(os.Args[1:])
		os.Exit(0)
	case "big-json":
		os.Stdout.Write([]byte(`"` + strings.Repeat("x", mcpMaxResultBytes+10) + `"`))
		os.Exit(0)
	}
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
