// The Grants.gov API terms ask every product that uses the API to show this
// sentence: https://www.grants.gov/api/terms-conditions
//
// Run: node tools/grants_gov_notice_test.js
"use strict";
const fs = require("fs");
const path = require("path");
const notice = "This product uses the Grants.gov API but is not endorsed or certified by the U.S. Department of Health and Human Services.";
let failed = 0;
for (const file of ["index.html", "mcp.go"]) {
  const text = fs.readFileSync(path.join(__dirname, "..", file), "utf8").replace(/\s+/g, " ");
  const ok = text.includes(notice);
  if (!ok) failed++;
  console.log((ok ? "PASS  " : "FAIL  ") + file + " shows the Grants.gov notice");
}
process.exit(failed ? 1 : 0);
