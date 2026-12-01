package main

import (
	"context"
	"fmt"
	"log"
	"net/http"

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

// mcpInstructions is sent to the client at initialize and tells the model
// how the three tools differ.
const mcpInstructions = "Grantvera searches research funding. " +
	"search_open_grants lists OPEN funding opportunities from Grants.gov (deadlines, award ceilings). " +
	"search_nih_awards and search_nsf_awards list grants that were already AWARDED by NIH or NSF, " +
	"useful for seeing typical award sizes and who won them. " +
	"Results are raw JSON from public datasets; verify against the official agency record before relying on them."

// Tool inputs. The json names match the /api request bodies; the jsonschema
// tags become the field descriptions Claude reads. A field without omitempty
// is required in the generated schema, so only query is required.

type mcpSearchInput struct {
	Query         string `json:"query" jsonschema:"keywords to search for, for example cancer immunotherapy"`
	ClosingBefore string `json:"closing_before,omitempty" jsonschema:"only opportunities that close before this date, format YYYY-MM-DD"`
	Agency        string `json:"agency,omitempty" jsonschema:"agency code: NSF, HHS (includes NIH), DOD, DOE, DOC, NASA, EPA, USDA or ED; empty means any agency"`
	Rows          int    `json:"rows,omitempty" jsonschema:"number of results, 1 to 100, default 15"`
}

type mcpNIHInput struct {
	Query     string `json:"query" jsonschema:"keywords to search for, for example alzheimer"`
	MinAmount int    `json:"min_amount,omitempty" jsonschema:"only awards of at least this many US dollars"`
	Year      int    `json:"year,omitempty" jsonschema:"only awards from this fiscal year, for example 2025"`
	Rows      int    `json:"rows,omitempty" jsonschema:"number of results, 1 to 100, default 15"`
}

type mcpNSFInput struct {
	Query     string `json:"query" jsonschema:"keywords to search for, for example quantum computing"`
	MinAmount int    `json:"min_amount,omitempty" jsonschema:"only awards of at least this many US dollars"`
	Rows      int    `json:"rows,omitempty" jsonschema:"number of results, 1 to 100, default 15"`
}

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

	mcp.AddTool(s, readOnlyTool("search_open_grants", "Search open grant opportunities",
		"Search OPEN funding opportunities on Grants.gov by keyword. Optional filters: closing date, agency."),
		mcpSearch)
	mcp.AddTool(s, readOnlyTool("search_nih_awards", "Search awarded NIH grants",
		"Search grants already AWARDED by NIH (NIH RePORTER) by keyword. Optional filters: minimum amount, fiscal year."),
		mcpNIH)
	mcp.AddTool(s, readOnlyTool("search_nsf_awards", "Search awarded NSF grants",
		"Search grants already AWARDED by NSF by keyword. Optional filter: minimum amount."),
		mcpNSF)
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
	args, err := searchArgs(&searchRequest{
		Query:         in.Query,
		ClosingBefore: in.ClosingBefore,
		Agency:        in.Agency,
		Rows:          in.Rows,
	})
	if err != nil {
		return nil, nil, err
	}
	return mcpRunCLI(ctx, args)
}

func mcpNIH(ctx context.Context, _ *mcp.CallToolRequest, in mcpNIHInput) (*mcp.CallToolResult, any, error) {
	args, err := nihArgs(&nihRequest{
		Query:     in.Query,
		MinAmount: in.MinAmount,
		Year:      in.Year,
		Rows:      in.Rows,
	})
	if err != nil {
		return nil, nil, err
	}
	return mcpRunCLI(ctx, args)
}

func mcpNSF(ctx context.Context, _ *mcp.CallToolRequest, in mcpNSFInput) (*mcp.CallToolResult, any, error) {
	args, err := nsfArgs(&nsfRequest{
		Query:     in.Query,
		MinAmount: in.MinAmount,
		Rows:      in.Rows,
	})
	if err != nil {
		return nil, nil, err
	}
	return mcpRunCLI(ctx, args)
}

// mcpRunCLI runs the CLI and wraps its JSON as one text result.
//
// A returned error becomes a tool result with isError set, not a protocol
// error (the SDK does this for typed handlers), so Claude sees the message and
// can correct itself — for example retry with fewer rows. The messages are the
// same ones the /api endpoints send: runCLI never puts CLI stderr in them.
func mcpRunCLI(ctx context.Context, args []string) (*mcp.CallToolResult, any, error) {
	// MCP calls first take one of their own, fewer slots, and only then one of
	// the shared CLI slots in runCLI. However many MCP calls arrive at once,
	// the web page keeps at least defaultCLISlots - mcpCLISlots slots for itself.
	if err := mcpSem.acquire(ctx); err != nil {
		log.Printf("mcp: busy err=%v", err)
		return nil, nil, err
	}
	defer mcpSem.release()

	out, err := runCLI(ctx, args...)
	if err != nil {
		log.Printf("mcp: %v", err)
		return nil, nil, err
	}
	if len(out) > mcpMaxResultBytes {
		log.Printf("mcp: fail cmd=%s err=result_limit bytes=%d limit=%d", cliCmdLabel(args), len(out), mcpMaxResultBytes)
		return nil, nil, fmt.Errorf("result is %d bytes, above the %d-byte limit for one tool result; ask for fewer rows", len(out), mcpMaxResultBytes)
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(out)}},
	}, nil, nil
}
