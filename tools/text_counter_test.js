// Static + behaviour checks for the "N / 500" text counters.
// Reads index.html, or the HTML file given as the first argument (mutation run).
"use strict";
const fs = require("fs");
const path = require("path");
const vm = require("vm");

// Mutations: pass a changed copy of index.html, app.js or style.css as the argument;
// the file is recognised by its extension and replaces the real one.
const rd = (n) => fs.readFileSync(path.join(__dirname, "..", n), "utf8").replace(/\r\n/g, "\n");
const arg = process.argv[2] ? fs.readFileSync(process.argv[2], "utf8").replace(/\r\n/g, "\n") : null;
const ext = process.argv[2] ? path.extname(process.argv[2]) : "";
const page = ext === ".html" ? arg : rd("index.html");
const js = ext === ".js" ? arg : rd("app.js");
const cssSrc = ext === ".css" ? arg : rd("style.css");
const html = page;
const goSrc = fs.readFileSync(path.join(__dirname, "..", "main.go"), "utf8");

let ran = 0, failed = 0;
function check(label, ok) {
  ran++;
  if (!ok) failed++;
  console.log((ok ? "PASS  " : "FAIL  ") + label);
}
const count = (re) => (html.match(re) || []).length;
const ids = ["open-query", "nih-query", "nsf-query"];

// T1 markup
for (const id of ids) {
  check("T1 input " + id + " has maxlength=\"500\"", new RegExp("<input[^>]*id=\"" + id + "\"[^>]*maxlength=\"500\"").test(html));
  check("T1 one counter for " + id, count(new RegExp("class=\"text-counter\" data-for=\"" + id + "\" aria-live=\"polite\"", "g")) === 1);
}
check("T1 no other maxlength in the page", count(/maxlength=/g) === 3);
for (const id of ids) check("T1 " + id + " wired to updateTextCounters via data-input", new RegExp("<input[^>]*id=\"" + id + "\"[^>]*data-input=\"updateTextCounters\"").test(html));

// T2 CSS
const css = cssSrc.replace(/\s+/g, " ");
check("T2 grey base colour", /\.text-counter\.text-counter \{[^}]*color: #aaa/.test(css));
check("T2 amber warn colour", /\.text-counter\.is-warn \{ color: #fbbf24; \}/.test(css));
check("T2 red over colour", /\.text-counter\.is-over \{ color: #ff8080; \}/.test(css));
check("T2 no inline style on counters", !/class="text-counter"[^>]*style=/.test(html));

// T3 constants agree with the server
const jsMax = /const TEXT_MAX = (\d+), TEXT_WARN = (\d+);/.exec(js);
const goMax = /const maxTextRunes = (\d+)/.exec(goSrc);
check("T3 TEXT_MAX is 500", !!jsMax && jsMax[1] === "500");
check("T3 TEXT_WARN is 450", !!jsMax && jsMax[2] === "450");
check("T3 JS TEXT_MAX equals Go maxTextRunes", !!jsMax && !!goMax && jsMax[1] === goMax[1]);

// T4 behaviour of updateTextCounters in a tiny fake DOM
const m = /const TEXT_MAX[^]*?function updateTextCounters\(\) \{[^]*?\n    \}\n/.exec(js);
check("T4 updateTextCounters found", !!m);
if (m) {
  function mk(id) {
    const cls = new Set();
    return {
      dataset: { for: id }, textContent: "", cls,
      classList: { toggle: (c, on) => (on ? cls.add(c) : cls.delete(c)) },
    };
  }
  const els = {}, counters = [];
  for (const id of ids) { els[id] = { value: "" }; counters.push(mk(id)); }
  const sandbox = {
    document: {
      querySelectorAll: () => counters,
      getElementById: (id) => els[id] || null,
    },
  };
  vm.createContext(sandbox);
  vm.runInContext(m[0] + "\nthis.update = updateTextCounters;", sandbox);
  const probe = (v) => { els["open-query"].value = v; sandbox.update(); return counters[0]; };
  let c = probe("");
  check("T4 empty -> '0 / 500', grey", c.textContent === "0 / 500" && !c.cls.has("is-warn") && !c.cls.has("is-over"));
  c = probe("a".repeat(449));
  check("T4 449 -> grey", c.textContent === "449 / 500" && !c.cls.has("is-warn"));
  c = probe("a".repeat(450));
  check("T4 450 -> amber", c.textContent === "450 / 500" && c.cls.has("is-warn") && !c.cls.has("is-over"));
  c = probe("a".repeat(500));
  check("T4 500 -> amber, not red", c.cls.has("is-warn") && !c.cls.has("is-over"));
  c = probe("a".repeat(501));
  check("T4 501 -> red", c.textContent === "501 / 500" && c.cls.has("is-over"));
  c = probe("😀".repeat(300));
  check("T4 emoji counted as characters (300, not 600)", c.textContent === "300 / 500");
  els["open-query"].value = "";
  els["nih-query"].value = "x".repeat(460);
  sandbox.update();
  check("T4 each counter reads its own field", counters[0].textContent === "0 / 500" && counters[1].textContent === "460 / 500" && counters[1].cls.has("is-warn"));
}

// T5 wiring
check("T5 INPUT_ACTIONS has updateTextCounters", /const INPUT_ACTIONS = \{\s*updateTextCounters: \(\) => updateTextCounters\(\),/.test(js));
check("T5 initial refresh before the delegated listeners", /\n    updateTextCounters\(\);\n    document\.addEventListener\('click', e => delegate\('data-action'/.test(js));
const om = /function openModal\(name, prefill, opener\) \{[^]*?\n    \}\n/.exec(js);
check("T5 openModal prefill refreshes counters", !!om && /input\.value = prefill;\s*updateTextCounters\(\);/.test(om[0]));

console.log("\n" + (ran - failed) + "/" + ran + " passed");
process.exit(failed ? 1 : 0);
