package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The /mcp endpoint lets Claude (claude.ai, the desktop app, the mobile apps)
// call the same three searches the web page offers, as MCP tools.
//
// It is a thin adapter, on purpose. The tools build their CLI arguments with
// the same searchArgs / nihArgs / nsfArgs functions the /api handlers use, so
// the web page and the MCP tools cannot drift apart on what a valid request
// is, and every CLI run still goes through runCLI: the same concurrency slots,
// timeout, output caps and JSON check.
//
// The protocol itself is left to the official Go SDK
// (github.com/modelcontextprotocol/go-sdk) rather than written by hand: the
// MCP specification changes (2026-07-28 was its largest revision), and the SDK
// tracks those changes and keeps older protocol versions working.
//
// Transport choices, all set in newMCPHandler:
//
//   - Stateless: no Mcp-Session-Id, no per-client state kept in memory. One
//     POST is one complete call, so a restart or a Watchtower deploy loses
//     nothing, and GET/DELETE answer 405.
//   - JSONResponse: answers are application/json, not an event stream. Every
//     tool here returns one result and never streams progress.
//   - MaxRequestBodyBytes: the same 64 KiB ceiling as the /api endpoints.
//
// Access control is NOT in this file. The tools only read public, keyless
// data, and Caddy admits /mcp only from Anthropic's published egress range;
// see README.md. What this file adds on top: its own, smaller share of the CLI
// slots (mcpCLISlots), a size cap per result (mcpMaxResultBytes), and
// cross-origin protection against browser requests.

// mcpMaxResultBytes caps the text one tool call returns. claude.ai and the
// desktop app accept about 150,000 characters per tool result; this stays
// under that with room to spare. The largest CLI output measured on the live
// server (2026-10-16, query "cancer", rows=100) was 42551 bytes, so a normal
// search is far below it. Above it the call fails with a message that tells
// Claude to ask for fewer rows, instead of a result that gets cut off.
const mcpMaxResultBytes = 140000

// mcpCLISlots is how many MCP tool calls may run the CLI at once. The CLI
// slots (semaphore.go, four by default) are shared with the web page, and
// /mcp has no sign-in: anyone using Claude who knows the URL can call it. Two
// is half the default, so a burst of MCP calls can slow the page but never
// take every slot from it. A judgement, not a measurement, like cliSlotWait.
const mcpCLISlots = 2

var mcpSem = newCLISemaphore(mcpCLISlots)

// mcpSlotWait is how long an MCP call waits for one of the MCP slots. It is
// longer than cliSlotWait because Claude often calls several tools at once:
// with 3 s, one of three parallel calls failed as busy (live, 2026-12-28). The
// 10 s is a judgement. A var so tests can shorten it.
var mcpSlotWait = 10 * time.Second

// mcpInstructions is sent to the client at initialize and tells the model
// how the three tools differ.
const mcpInstructions = "Grantvera searches research funding. " +
	"search_open_grants lists OPEN funding opportunities from Grants.gov (deadlines, award ceilings). " +
	"search_nih_awards and search_nsf_awards list grants that were already AWARDED by NIH or NSF, " +
	"useful for seeing typical award sizes and who won them. " +
	"An NSF search examines only about 150 awards that NSF returns for the keyword, so a short or empty list does not prove that no such award exists. " +
	"Results are raw JSON from public datasets; the official agency record is authoritative. " +
	"This product uses the Grants.gov API but is not endorsed or certified by the U.S. Department of Health and Human Services."

// Tool inputs. The json names match the /api request bodies; the jsonschema
// tags become the field descriptions Claude reads. A field without omitempty
// is required in the generated schema, so only query is required.

type mcpSearchInput struct {
	Query         string `json:"query" jsonschema:"keywords to search for, for example cancer immunotherapy"`
	ClosingBefore string `json:"closing_before,omitempty" jsonschema:"only opportunities that close on or before this date, format YYYY-MM-DD"`
	Agency        string `json:"agency,omitempty" jsonschema:"agency code: NSF, HHS (includes NIH), DOD, DOE, DOC, NASA, EPA, USDA or ED; empty means any agency"`
	Rows          int    `json:"rows,omitempty" jsonschema:"number of results, 1 to 100, default 15"`
}

type mcpNIHInput struct {
	Query     string `json:"query" jsonschema:"keywords to search for, for example alzheimer"`
	MinAmount int    `json:"min_amount,omitempty" jsonschema:"only awards of at least this many US dollars"`
	Year      int    `json:"year,omitempty" jsonschema:"only awards from this fiscal year, for example 2025"`
	Rows      int    `json:"rows,omitempty" jsonschema:"number of results, 1 to 100, default 15"`
	// A bool with omitempty is optional in the schema, and false is the default.
	IncludeCenters bool `json:"include_centers,omitempty" jsonschema:"also include center, program and consortium awards (P30, U01, UM1, ...); default false; these awards are far larger, so the typical award rises too"`
}

type mcpNSFInput struct {
	Query     string `json:"query" jsonschema:"keywords to search for, for example quantum computing"`
	MinAmount int    `json:"min_amount,omitempty" jsonschema:"only awards of at least this many US dollars (inclusive)"`
	MaxAmount int    `json:"max_amount,omitempty" jsonschema:"only awards of at most this many US dollars (inclusive)"`
	Rows      int    `json:"rows,omitempty" jsonschema:"number of results per part, 1 to 100, default 15"`
	Part      int    `json:"part,omitempty" jsonschema:"which part of the results to return, 1 to 3, default 1; use next_part from the previous result"`
}

// mcpNSFMaxParts is the most parts one NSF search is split into.
const mcpNSFMaxParts = 3

// nsfPoolRows is the --rows the MCP NSF tool hands the CLI: its whole pool.
// The CLI ranks at most nsfPoolPages 6 x nsfPageSize 25 = 150 awards
// (cli-src/internal/sources/nsf.go) and only then cuts the list to --rows, so
// relevance.matched is at most 150 and rows 150 returns every match (live
// 2026-12-01, rows 150: quantum, cancer and climate showed 125, 125 and 109,
// shown equal to matched). With maxRows (100) the tool never saw matched - 100
// of them. This does not widen the pool: it is still 150 of NSF's matches. The
// /api endpoints and the rows per part keep maxRows.
const nsfPoolRows = 150

// mcpNSFDescription is what Claude reads about search_nsf_awards. It says what
// the tool returns and what the paging fields mean, and never tells Claude how
// to behave: Anthropic's connector directory rejects descriptions that do.
const mcpNSFDescription = "Search grants already AWARDED by NSF by keyword. " +
	"Optional filters: min_amount and max_amount are inclusive, in US dollars. " +
	"Each search examines only about 150 awards that NSF returns for the keyword, and the amount filters see only " +
	"those that match among them, so a short or empty list does not prove that no such award exists. " +
	"With an amount filter, awards whose amount is 0 or missing are excluded and counted in amount_unknown_excluded. " +
	"Results come in parts of rows awards; the first field, summary, says which part this is and what comes next. " +
	"Status more means that another part exists; part=next_part returns it. A search has at most 3 parts. " +
	"Status limit means that matches may be missing. " +
	"Status done means done within the examined awards, not that NSF has no more matching awards."

// mcpNIHDescription is what Claude reads about search_nih_awards. The search
// fields are the CLI's (cli-src/internal/sources/nih.go, nihSearchFields); the
// order, one row per project, total and typical_award were measured on the
// live server (2026-12-03). Tests check the key phrases.
const mcpNIHDescription = "Search grants already AWARDED by NIH (NIH RePORTER) by keyword. " +
	"The keyword is matched in the title and abstract. " +
	"Optional filters: min_amount in US dollars, year (fiscal year), include_centers. " +
	"By default only research grants (R01, R21, DP1, ...) are searched. " +
	"Center, program and consortium awards (P30, U01, UM1, ...) are excluded unless include_centers is true. " +
	"With include_centers true, typical_award includes them too, and they are far larger. " +
	"The list is sorted by amount, largest first, so it shows the largest awards, not typical ones. " +
	"Each project appears once, with its largest support year. " +
	"total counts award records (one per support year), not projects. " +
	"typical_award ignores min_amount but keeps the year filter."

// mcpOpenGrantsDescription is what Claude reads about search_open_grants. The
// order and the loose keyword match were measured on the live server
// (2026-12-03); shown and totalHits are the CLI's JSON fields
// (cli-src/internal/cli/search.go).
const mcpOpenGrantsDescription = "Search OPEN funding opportunities on Grants.gov by keyword. " +
	"Optional filters: closing_before (YYYY-MM-DD), agency (a department with its sub-agencies). " +
	"Results are sorted newest first, not by relevance. " +
	"The keyword match is loose, so some titles can be off topic. " +
	"shown is the number of opportunities in this result; totalHits is the number Grants.gov matched before the closing_before filter. " +
	"With closing_before, closing_matches is the number that close on or before that date; opportunities without a closing date are left out."

// readOnlyTool marks a tool as reading only. OpenWorldHint stays true: the
// tools reach external services (Grants.gov, NIH RePORTER, NSF Awards).
func readOnlyTool(name, title, description string) *mcp.Tool {
	openWorld := true
	return &mcp.Tool{
		Name:        name,
		Title:       title,
		Description: description,
		Annotations: &mcp.ToolAnnotations{
			Title:          title,
			ReadOnlyHint:   true,
			IdempotentHint: true,
			OpenWorldHint:  &openWorld,
		},
	}
}

// newMCPServer builds the MCP server with its three tools. One server is
// shared by every request: the handler is stateless and the tools keep no
// state of their own.
func newMCPServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{
		Name:       "grantvera",
		Title:      "Grantvera",
		Version:    appVersion,
		WebsiteURL: "https://grantvera.pubvera.com",
	}, &mcp.ServerOptions{Instructions: mcpInstructions})

	mcp.AddTool(s, readOnlyTool("search_open_grants", "Search open grant opportunities", mcpOpenGrantsDescription), mcpSearch)
	mcp.AddTool(s, readOnlyTool("search_nih_awards", "Search awarded NIH grants", mcpNIHDescription), mcpNIH)
	mcp.AddTool(s, readOnlyTool("search_nsf_awards", "Search awarded NSF grants", mcpNSFDescription), mcpNSF)
	return s
}

// newMCPHandler returns the HTTP handler for /mcp.
//
// The cross-origin wrapper refuses POSTs that a browser marks as coming from
// another site (Sec-Fetch-Site / Origin), so a web page cannot use a visitor's
// browser to call /mcp. Server-to-server calls, which is what Claude makes,
// carry neither header and pass.
func newMCPHandler() http.Handler {
	s := newMCPServer()
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		MaxRequestBodyBytes:          maxBodyBytes,
		PropagateRequestCancellation: true,
	})
	return http.NewCrossOriginProtection().Handler(h)
}

func mcpSearch(ctx context.Context, _ *mcp.CallToolRequest, in mcpSearchInput) (*mcp.CallToolResult, any, error) {
	req := &searchRequest{
		Query:         in.Query,
		ClosingBefore: in.ClosingBefore,
		Agency:        in.Agency,
		Rows:          in.Rows,
	}
	args, err := searchArgs(req)
	if err != nil {
		return nil, nil, err
	}
	return mcpRunCLI(ctx, args, func(out []byte) ([]byte, error) { return trimOpenGrants(out, req) })
}

func mcpNIH(ctx context.Context, _ *mcp.CallToolRequest, in mcpNIHInput) (*mcp.CallToolResult, any, error) {
	args, err := nihArgs(&nihRequest{
		Query:          in.Query,
		MinAmount:      in.MinAmount,
		Year:           in.Year,
		Rows:           in.Rows,
		IncludeCenters: in.IncludeCenters,
	})
	if err != nil {
		return nil, nil, err
	}
	return mcpRunCLI(ctx, args, nil)
}

// mcpNSF has rules the other two tools do not need. The NSF CLI applies
// --min-amount to the rows best-ranked matches it was asked for, not to every
// match: "--min-amount applies only to the top 2 ranked NSF results of 22
// matches" (measured 2026-12-01, live server). A request for 5 awards of at
// least 500000 therefore came back with whichever of the 5 best matches reached
// 500000, often one. So with min_amount the CLI is asked for its whole pool
// (nsfPoolRows), the awards it returns already pass the minimum, and
// pageNSFResult cuts them to the rows the caller asked for. The /api endpoints
// are left as they are.
//
// The CLI (pinned commit, internal/cli/nsf.go) has no maximum-amount flag and
// no offset flag, so max_amount and the parts are done here, inside the
// nsfPoolRows best-ranked matches the CLI hands over. Asking for nsfPoolRows is
// also what a later part needs: part 2 must know the awards of part 1 to start
// after them. So every call, with or without a filter and for every part, asks
// the CLI for nsfPoolRows, and the parts of one search read one stored snapshot of
// that run (mcpNSFSnapshot): NSF's pool changes between two runs, and parts
// cut from different runs had different totals, a duplicate and gaps (measured
// 2026-12-01). The CLI ranks with a stable sort of one fixed pool and only
// then cuts it to --rows (sources/nsf.go, nsfRank), so the first rows of the
// nsfPoolRows list are the awards a smaller --rows returned.
func mcpNSF(ctx context.Context, _ *mcp.CallToolRequest, in mcpNSFInput) (*mcp.CallToolResult, any, error) {
	req := &nsfRequest{
		Query:     in.Query,
		MinAmount: in.MinAmount,
		Rows:      in.Rows,
	}
	args, err := nsfArgs(req)
	if err != nil {
		return nil, nil, err
	}
	if in.MaxAmount < 0 {
		return nil, nil, fmt.Errorf("max_amount must not be negative")
	}
	if in.MinAmount > 0 && in.MaxAmount > 0 && in.MaxAmount < in.MinAmount {
		return nil, nil, fmt.Errorf("max_amount (%d) is below min_amount (%d); max_amount must be at least min_amount", in.MaxAmount, in.MinAmount)
	}
	if in.Part < 0 || in.Part > mcpNSFMaxParts {
		return nil, nil, fmt.Errorf("part must be between 1 and %d", mcpNSFMaxParts)
	}
	// nsfArgs has normalised req: Rows is now the number the caller wants.
	opt := nsfPageOptions{MinAmount: in.MinAmount, MaxAmount: in.MaxAmount, Size: req.Rows, Part: max(in.Part, 1), Reach: nsfPoolRows}
	req.Rows = nsfPoolRows
	args = nsfArgv(req)
	out, err := mcpNSFSnapshot(ctx, strings.Join(args, "\x00"), args)
	if err != nil {
		return nil, nil, err
	}
	// pageNSFResult works on a copy, so the stored snapshot is never changed.
	return mcpResult(args, out, func(out []byte) ([]byte, error) { return pageNSFResult(bytes.Clone(out), opt) })
}

// The NSF snapshot cache. One search's parts are separate tool calls, and each
// CLI run costs 6 NSF API requests and sees a pool that may have changed since
// the last run. So the raw output of one successful run is kept, keyed by the
// exact CLI argv (query, min_amount, --rows nsfPoolRows); max_amount, rows and
// part are applied to it afterwards and are not in the key.
//
// mcpNSFSnapshotTTL is how long a snapshot is reused: long enough for Claude to
// fetch every part of one search, short enough that a new search sees new
// awards. A judgement, not a measurement. At most mcpNSFSnapshotMax snapshots
// are kept, the oldest evicted first. A live raw output for 150 rows was
// 39-44 KB (2026-12-01; 28-36 KB for 100), so the cache holds about 0.7 MB in
// practice; the hard bound is mcpNSFSnapshotMax times maxCLIStdout (1 MiB),
// 16 MiB.
const (
	mcpNSFSnapshotTTL = 10 * time.Minute
	mcpNSFSnapshotMax = 16
)

// mcpNow is the cache's clock, a variable so tests can move time.
var mcpNow = time.Now

type nsfSnapshot struct {
	out    []byte
	stored time.Time
	seq    uint64 // store order: the smallest is the oldest
}

// nsfRun is one CLI run in progress; done is closed when out and err are set.
type nsfRun struct {
	done chan struct{}
	out  []byte
	err  error
}

var mcpNSFCache = struct {
	sync.Mutex
	entries  map[string]nsfSnapshot
	inFlight map[string]*nsfRun
	seq      uint64
}{entries: map[string]nsfSnapshot{}, inFlight: map[string]*nsfRun{}}

// mcpNSFSnapshot returns the raw CLI output for args, from the cache when a
// fresh snapshot is stored. Otherwise one caller (the leader) runs the CLI
// under the usual MCP and CLI slots, and concurrent callers with the same key
// wait for that run instead of starting their own. A cache hit takes no slot.
// Only a successful run whose top-level "incomplete" is not true is stored, so
// a retry after a failure or a partial NSF pool fetches again. The returned
// bytes are shared: callers must not change them.
func mcpNSFSnapshot(ctx context.Context, key string, args []string) ([]byte, error) {
	c := &mcpNSFCache
	c.Lock()
	if s, ok := c.entries[key]; ok {
		if mcpNow().Sub(s.stored) < mcpNSFSnapshotTTL {
			c.Unlock()
			return s.out, nil
		}
		delete(c.entries, key)
	}
	if run, ok := c.inFlight[key]; ok {
		c.Unlock()
		select {
		case <-run.done:
			return run.out, run.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	run := &nsfRun{done: make(chan struct{})}
	c.inFlight[key] = run
	c.Unlock()

	run.out, run.err = mcpExec(ctx, args)

	c.Lock()
	delete(c.inFlight, key)
	if run.err == nil && !nsfIncomplete(run.out) {
		if len(c.entries) >= mcpNSFSnapshotMax {
			oldest, found := "", false
			for k, s := range c.entries {
				if !found || s.seq < c.entries[oldest].seq {
					oldest, found = k, true
				}
			}
			delete(c.entries, oldest)
		}
		c.seq++
		c.entries[key] = nsfSnapshot{out: run.out, stored: mcpNow(), seq: c.seq}
	}
	c.Unlock()
	close(run.done)
	return run.out, run.err
}

// nsfIncomplete reports whether a CLI result says that NSF paging failed.
func nsfIncomplete(out []byte) bool {
	var doc struct {
		Incomplete bool `json:"incomplete"`
	}
	return json.Unmarshal(out, &doc) == nil && doc.Incomplete
}

// nsfPageOptions says which part of an NSF result pageNSFResult returns.
type nsfPageOptions struct {
	MinAmount int // inclusive; 0 or less means no minimum
	MaxAmount int // inclusive; 0 means no maximum
	Size      int // awards per part: the rows the caller asked for
	Part      int // 1 to mcpNSFMaxParts
	Reach     int // the most ranked matches the CLI was or can be asked for (nsfPoolRows)
}

// nsfPageInfo is the paging state of one part, as the summary line shows it.
type nsfPageInfo struct {
	Part, PartsTotal, Total, ShownThrough int
	Status                                string // "more", "done" or "limit"
	NextPart                              *int   // nil on the last part
	UnknownExcluded                       int
	Examined                              int  // relevance.examined; 0 when unknown
	Incomplete                            bool // the CLI's incomplete: NSF paging failed
}

// summary is one line that can head the part's table. Chat markdown
// has no text colour, so the status is a coloured emoji. "done" says within
// how many examined awards: a separate chat read a bare "done" as a complete
// search, and it is not one (the CLI examines about 150 of NSF's matches).
func (p nsfPageInfo) summary() string {
	head := fmt.Sprintf("Part %d/%d · %d of %d · ", p.Part, p.PartsTotal, p.ShownThrough, p.Total)
	var line string
	switch {
	case p.Status == "more" && p.NextPart != nil:
		line = "🟡 " + head + "▶ next part=" + strconv.Itoa(*p.NextPart)
	case p.Status == "limit":
		line = "🔴 " + head + "limit reached · results may be missing, narrow the search"
		if p.Incomplete {
			line += " · NSF paging failed, retry later"
		}
	case p.Examined > 0:
		line = "🟢 " + head + fmt.Sprintf("done within the %d awards examined", p.Examined)
	default:
		line = "🟢 " + head + "done within the awards examined"
	}
	if p.UnknownExcluded > 0 {
		line += fmt.Sprintf(" · ⚪ %d with unknown amount excluded", p.UnknownExcluded)
	}
	return line
}

// nsfAwardAmount reads an award's fundsObligatedAmt the way the CLI's
// sources.ParseMoney does ("$1,500,000", "500000.00"). An amount that is 0,
// empty, missing or not a number is unknown: NSF records 2638814, 2630533 and
// 2540987 carry "0" while 50000 / 50000 / 243639 were obligated, so 0 must
// never pass as a cheap award.
func nsfAwardAmount(award json.RawMessage) (int64, bool) {
	var a struct {
		Amount json.RawMessage `json:"fundsObligatedAmt"`
	}
	if json.Unmarshal(award, &a) != nil || len(a.Amount) == 0 {
		return 0, false
	}
	s := string(a.Amount)
	if a.Amount[0] == '"' && json.Unmarshal(a.Amount, &s) != nil {
		return 0, false
	}
	s = strings.NewReplacer("$", "", ",", "", " ", "").Replace(strings.TrimSpace(s))
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || !(f > 0) || math.IsInf(f, 0) {
		return 0, false
	}
	return int64(f), true
}

// pageNSFResult applies the amount filters to an NSF CLI result, keeps the
// requested part of what passes, and adds the paging fields with the summary
// line as the FIRST field of the JSON. The awards keep the CLI's rank order:
// the CLI's output carries no score, so Grantvera cannot re-rank or break ties
// itself, and the CLI's order is a stable sort of one fixed pool, the same for
// every --rows value. Every other field is copied as it came. A result in a
// shape it does not recognise comes back unchanged, byte for byte.
//
// total is the number of awards that passed the keyword and amount filters
// among those the tool can get from the CLI (at most Reach). status is "limit"
// on the last part when more than mcpNSFMaxParts parts would be needed, or when
// relevance.matched shows the CLI found more matches than Reach, which the tool
// never sees, or when the CLI's incomplete is true (NSF paging failed, so the
// pool itself is partial). The incomplete field is copied unchanged.
func pageNSFResult(out []byte, o nsfPageOptions) ([]byte, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(out, &doc); err != nil || doc == nil {
		return out, nil
	}
	rawAwards, ok := doc["awards"]
	if !ok {
		return out, nil
	}
	var awards []json.RawMessage
	if err := json.Unmarshal(rawAwards, &awards); err != nil {
		return out, nil
	}
	matched := -1
	var rel struct {
		Matched  *int `json:"matched"`
		Examined int  `json:"examined"`
	}
	if r, ok := doc["relevance"]; !ok || json.Unmarshal(r, &rel) != nil {
		rel.Matched, rel.Examined = nil, 0
	}
	if rel.Matched != nil {
		matched = *rel.Matched
	}
	incomplete := false
	if v, ok := doc["incomplete"]; ok && json.Unmarshal(v, &incomplete) != nil {
		incomplete = false
	}

	filtered := o.MinAmount > 0 || o.MaxAmount > 0
	kept, unknown := awards, 0
	if filtered {
		kept = make([]json.RawMessage, 0, len(awards))
		for _, a := range awards {
			amount, known := nsfAwardAmount(a)
			switch {
			case !known:
				unknown++
			case o.MinAmount > 0 && amount < int64(o.MinAmount):
			case o.MaxAmount > 0 && amount > int64(o.MaxAmount):
			default:
				kept = append(kept, a)
			}
		}
	}
	total := len(kept)
	// Without an amount filter, part 1 asked the CLI for only Size rows; the
	// matches after them are reachable in later parts, up to Reach.
	if !filtered && matched > total && o.Reach > total {
		total = min(matched, o.Reach)
	}

	// Every part has the same size, small enough that the largest award times
	// the size stays under the result cap, whichever part it is.
	size := max(o.Size, 1)
	longest := 0
	for _, a := range kept {
		longest = max(longest, len(a))
	}
	doc["awards"] = json.RawMessage("[]")
	empty, err := json.Marshal(doc)
	if err != nil {
		return out, nil
	}
	if longest > 0 {
		size = min(size, max((mcpMaxResultBytes-len(empty)-512)/(longest+1), 1))
	}

	needed := (total + size - 1) / size
	info := nsfPageInfo{Part: o.Part, PartsTotal: min(max(needed, 1), mcpNSFMaxParts), Total: total, UnknownExcluded: unknown,
		Examined: rel.Examined, Incomplete: incomplete}
	if o.Part > info.PartsTotal {
		return nil, fmt.Errorf("part %d is beyond the last part of this search: parts_total is %d", o.Part, info.PartsTotal)
	}
	start := min((o.Part-1)*size, len(kept))
	page := kept[start:min(start+size, len(kept))]
	info.ShownThrough = start + len(page)
	switch {
	case o.Part < info.PartsTotal:
		info.Status = "more"
		next := o.Part + 1
		info.NextPart = &next
	case needed > mcpNSFMaxParts || matched > o.Reach || incomplete:
		info.Status = "limit"
	default:
		info.Status = "done"
	}

	if len(awards) == 0 {
		doc["awards"] = rawAwards // as the CLI sent it, null or []
	} else if doc["awards"], err = json.Marshal(page); err != nil {
		return out, nil
	}
	if _, ok := doc["shown"]; ok {
		doc["shown"] = json.RawMessage(strconv.Itoa(len(page)))
	}
	nextPart := json.RawMessage("null")
	if info.NextPart != nil {
		nextPart = json.RawMessage(strconv.Itoa(*info.NextPart))
	}
	status, _ := json.Marshal(info.Status)
	doc["part"] = json.RawMessage(strconv.Itoa(info.Part))
	doc["parts_total"] = json.RawMessage(strconv.Itoa(info.PartsTotal))
	doc["total"] = json.RawMessage(strconv.Itoa(info.Total))
	doc["shown_through"] = json.RawMessage(strconv.Itoa(info.ShownThrough))
	doc["status"] = status
	doc["next_part"] = nextPart
	doc["amount_unknown_excluded"] = json.RawMessage(strconv.Itoa(info.UnknownExcluded))
	delete(doc, "summary")

	// encoding/json writes map keys sorted, so the summary is put in front by
	// hand. SetEscapeHTML(false) keeps "&" in titles readable.
	var body, summary bytes.Buffer
	for _, x := range []struct {
		buf *bytes.Buffer
		v   any
	}{{&body, doc}, {&summary, info.summary()}} {
		enc := json.NewEncoder(x.buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(x.v); err != nil {
			return out, nil
		}
	}
	res := []byte(`{"summary":`)
	res = append(res, bytes.TrimSpace(summary.Bytes())...)
	res = append(res, ',')
	return append(res, bytes.TrimSpace(body.Bytes())[1:]...), nil
}

// limitNSFAwards keeps the first want entries of the "awards" list of an NSF
// result and sets "shown" to match, if the result has that field. Every other
// field is copied as it came, numbers included (they stay raw JSON). Anything
// it does not recognise comes back unchanged, byte for byte: a result in a
// shape nobody planned for is better returned whole than damaged.
func limitNSFAwards(out []byte, want int) []byte {
	if want < 1 {
		return out
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(out, &doc); err != nil {
		return out
	}
	rawAwards, ok := doc["awards"]
	if !ok {
		return out
	}
	var awards []json.RawMessage
	if err := json.Unmarshal(rawAwards, &awards); err != nil || len(awards) <= want {
		return out
	}
	kept, err := json.Marshal(awards[:want])
	if err != nil {
		return out
	}
	doc["awards"] = kept
	if _, ok := doc["shown"]; ok {
		doc["shown"] = json.RawMessage(strconv.Itoa(want))
	}
	trimmed, err := json.Marshal(doc)
	if err != nil {
		return out
	}
	return trimmed
}

// mcpRunCLI runs the CLI and wraps its JSON as one text result. A non-nil
// post may reshape the CLI's JSON first (see pageNSFResult), or refuse it with
// an error the caller reads; the size limit below applies to what is actually
// returned.
//
// A returned error becomes a tool result with isError set, not a protocol
// error (the SDK does this for typed handlers), so Claude sees the message and
// can correct itself — for example retry with fewer rows. The messages are the
// same ones the /api endpoints send: runCLI never puts CLI stderr in them.
func mcpRunCLI(ctx context.Context, args []string, post func([]byte) ([]byte, error)) (*mcp.CallToolResult, any, error) {
	out, err := mcpExec(ctx, args)
	if err != nil {
		return nil, nil, err
	}
	return mcpResult(args, out, post)
}

// mcpExec runs the CLI for an MCP call. MCP calls first take one of their own,
// fewer slots, and only then one of the shared CLI slots in runCLI. However
// many MCP calls arrive at once, the web page keeps at least
// defaultCLISlots - mcpCLISlots slots for itself.
func mcpExec(ctx context.Context, args []string) ([]byte, error) {
	if err := mcpSem.acquireWithin(ctx, mcpSlotWait); err != nil {
		log.Printf("mcp: busy err=%v", err)
		return nil, err
	}
	defer mcpSem.release()

	out, err := runCLI(ctx, args...)
	if err != nil {
		log.Printf("mcp: %v", err)
		return nil, err
	}
	return out, nil
}

// mcpResult applies post and the size limit to a CLI output and wraps it as
// one text result.
func mcpResult(args []string, out []byte, post func([]byte) ([]byte, error)) (*mcp.CallToolResult, any, error) {
	var err error
	if post != nil {
		if out, err = post(out); err != nil {
			log.Printf("mcp: fail cmd=%s err=%v", cliCmdLabel(args), err)
			return nil, nil, err
		}
	}
	if len(out) > mcpMaxResultBytes {
		log.Printf("mcp: fail cmd=%s err=result_limit bytes=%d limit=%d", cliCmdLabel(args), len(out), mcpMaxResultBytes)
		return nil, nil, fmt.Errorf("result is %d bytes, above the %d-byte limit for one tool result; ask for fewer rows", len(out), mcpMaxResultBytes)
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(out)}},
	}, nil, nil
}
