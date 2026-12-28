package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Two gaps of the open-grants search are closed here, for /api/search and the
// MCP tool alike. Both were measured on the live service on 2026-12-28.
//
//   - Grants.gov matches an agency code exactly. The departments file their
//     opportunities under sub-agency codes, so agency HHS alone matched 0 of 439
//     (USDA 0 of 20, DOD 0 of 50, DOE 0 of 13). Joining the department's codes
//     with "|" matches all of them.
//   - The CLI applies --closing-before to the --rows newest opportunities only,
//     so a deadline search missed every match behind them.

// openPoolRows is the --rows of a search with closing_before: more than all
// open opportunities together (804 on 2026-12-28), so the filter sees each one.
const openPoolRows = 1000

// agencyParts are the top-level Grants.gov codes of a department that has more
// than its own. The DOE Office of Science files under PAMS.
var agencyParts = map[string][]string{"DOE": {"DOE", "PAMS"}}

// agencyFallback is used while Grants.gov's own list cannot be read. It holds
// the codes that had open opportunities on 2026-12-28; a code that matches
// nothing does no harm. A department that is not listed is its own only code.
var agencyFallback = map[string]string{
	"HHS":  "HHS|HHS-ACF|HHS-ACF-ORR|HHS-ACL|HHS-CDC-NCHHSTP|HHS-CDC-OPHPR|HHS-CDC-HHSCDCERA|HHS-FDA|HHS-HRSA|HHS-NIH11|HHS-OPHS",
	"DOD":  "DOD|DOD-AMC-ACCAPGN|DOD-AMC-ACCAPGADA|DOD-AMC-ACCAPGD|DOD-AFRL|DOD-USAFA|DOD-AFOSR|DOD-DARPA-DSO|DOD-DARPA-IPTO|DOD-AMRAA|DOD-DTRA|DOD-AMC|DOD-COE-ERDC|DOD-ONR-NRL|DOD-ONR-SUP|DOD-ONR-SEA-CRANE|DOD-ONR-SEA-N00178|DOD-ONR|DOD-AF347CS|DOD-WHS",
	"DOE":  "DOE|DOE-ARPAE|DOE-GFO|DOE-01|DOE-ID|DOE-NETL|PAMS|PAMS-SC",
	"DOC":  "DOC|DOC-DOCNOAAERA|DOC-EDA|DOC-NIST",
	"NASA": "NASA|NASA-HQ",
	"USDA": "USDA|USDA-AMS|USDA-APHIS|USDA-FSA|USDA-FNS1|USDA-FSIS|USDA-FAS|USDA-FS|USDA-NIFA|USDA-RBCS|USDA-RUS",
}

const (
	agencyListTTL     = 24 * time.Hour   // new sub-agencies appear rarely
	agencyListRetry   = 10 * time.Minute // after a failure, before the next try
	agencyListTimeout = 4 * time.Second
	agencyListMaxBody = 1 << 20
)

// agencyListURL is a variable so tests can point it at a local server.
var agencyListURL = "https://api.grants.gov/v1/api/search2"

// agencyCode is the shape of a Grants.gov code. The codes become part of a CLI
// flag value, so anything else in the answer is dropped.
var agencyCode = regexp.MustCompile(`^[A-Z0-9][A-Za-z0-9-]{0,39}$`)

var agencyList struct {
	sync.Mutex
	codes map[string][]string // top-level code to its codes, itself included
	next  time.Time           // when to read the list again
}

// agencyFilter returns the --agency value that covers a whole department.
func agencyFilter(code string) string {
	l := &agencyList
	l.Lock()
	defer l.Unlock()
	if now := time.Now(); now.After(l.next) {
		codes, err := fetchAgencyCodes()
		if err != nil {
			log.Printf("agencies: %v", err)
			l.next = now.Add(agencyListRetry)
		} else {
			l.codes, l.next = codes, now.Add(agencyListTTL)
		}
	}
	if l.codes == nil {
		if f := agencyFallback[code]; f != "" {
			return f
		}
		return code
	}
	tops := agencyParts[code]
	if tops == nil {
		tops = []string{code}
	}
	all := []string{code}
	for _, top := range tops {
		for _, c := range append([]string{top}, l.codes[top]...) {
			if !slices.Contains(all, c) {
				all = append(all, c)
			}
		}
	}
	return strings.Join(all, "|")
}

// fetchAgencyCodes reads which codes have open opportunities now. The request
// carries no search text.
func fetchAgencyCodes() (map[string][]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), agencyListTimeout)
	defer cancel()
	body := []byte(`{"keyword":"","oppStatuses":"posted","rows":1}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, agencyListURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("grants.gov agency list: HTTP %d", resp.StatusCode)
	}
	var doc struct {
		Data struct {
			Agencies []struct {
				Value string `json:"value"`
				Subs  []struct {
					Value string `json:"value"`
				} `json:"subAgencyOptions"`
			} `json:"agencies"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, agencyListMaxBody)).Decode(&doc); err != nil {
		return nil, fmt.Errorf("grants.gov agency list: %w", err)
	}
	codes := map[string][]string{}
	for _, a := range doc.Data.Agencies {
		list := []string{}
		for _, s := range a.Subs {
			if agencyCode.MatchString(s.Value) {
				list = append(list, s.Value)
			}
		}
		codes[a.Value] = list
	}
	if len(codes) == 0 {
		return nil, errors.New("grants.gov agency list: empty")
	}
	return codes, nil
}

// trimOpenGrants cuts a deadline search back to the rows the caller asked for
// and reports in closing_matches how many opportunities passed the filter.
// Without closing_before the CLI already returned the right rows. A result in a
// shape it does not recognise comes back unchanged.
func trimOpenGrants(out []byte, req *searchRequest) ([]byte, error) {
	if req.ClosingBefore == "" {
		return out, nil
	}
	var doc map[string]json.RawMessage
	var opps []json.RawMessage
	if json.Unmarshal(out, &doc) != nil || doc["opportunities"] == nil || json.Unmarshal(doc["opportunities"], &opps) != nil {
		return out, nil
	}
	matches := len(opps)
	opps = append([]json.RawMessage{}, opps[:min(matches, req.Rows)]...) // [] rather than null
	list, err := json.Marshal(opps)
	if err != nil {
		return out, nil
	}
	doc["opportunities"] = list
	doc["shown"] = json.RawMessage(fmt.Sprint(len(opps)))
	doc["closing_matches"] = json.RawMessage(fmt.Sprint(matches))
	return json.Marshal(doc)
}
