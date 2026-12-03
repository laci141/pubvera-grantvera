// Centers switch test: the NIH modal carries a native checkbox switch for
// include_centers, wired through INPUT_ACTIONS (no inline handler under the
// CSP), with its colours and reduced-motion rule in style.css.
//
// Run: node tools/centers_switch_test.js
"use strict";
const fs = require("fs");
const path = require("path");

const read = f => fs.readFileSync(path.join(__dirname, "..", f), "utf8").replace(/\r\n/g, "\n");
const html = read("index.html");
const js = read("app.js");
const css = read("style.css");

let failed = 0;
function check(label, ok) {
  if (!ok) failed++;
  console.log((ok ? "PASS" : "FAIL") + "  " + label);
}

const inputTag = (html.match(/<input[^>]*id="nih-centers"[^>]*>/) || [""])[0];
check("1  index.html has <input id=\"nih-centers\">", inputTag !== "");
check("1  it is type=checkbox", /type="checkbox"/.test(inputTag));
check("1  it has role=switch", /role="switch"/.test(inputTag));
check("1  it has data-input=showCenters", /data-input="showCenters"/.test(inputTag));
check("1  it is unchecked by default", inputTag !== "" && !/\bchecked\b/.test(inputTag));
check("1  it points at the hint", /aria-describedby="nih-centers-hint"/.test(inputTag));
check("1  no inline handler on it", !/\son[a-z]+=/i.test(inputTag));
check("2  label for=nih-centers", /<label[^>]*for="nih-centers"/.test(html));
check("2  initial state text OFF ✕", /id="nih-centers-state"[^>]*>OFF ✕</.test(html));
check("2  initial word EXCLUDED", /id="nih-centers-word"[^>]*>EXCLUDED</.test(html));
check("2  label words Centers &amp; consortia:", html.indexOf("Centers &amp; consortia: ") !== -1);
check("2  initial hint text", /id="nih-centers-hint"[^>]*>Research grants only \(R01, R21, DP1, \.\.\.\)\. Applies when you press Search\.</.test(html));
const sw = html.indexOf('id="nih-centers"'), btn = html.indexOf('id="nih-btn"'), rows = html.indexOf('id="nih-rows"');
check("2  switch sits after the rows slider and before the Search button", sw > rows && sw < btn);

const ia = (js.match(/const INPUT_ACTIONS = \{[\s\S]*?\n    \};/) || [""])[0];
check("3  INPUT_ACTIONS has showCenters", /\bshowCenters\s*:/.test(ia));
check("3  showCenters uses textContent, not innerHTML", /showCenters/.test(ia) && !/innerHTML/.test(ia));

check("4  style.css has the ON fill #15803d", /#15803d/i.test(css));
check("4  style.css has the OFF fill #b91c1c", /#b91c1c/i.test(css));
const rm = (css.match(/@media \(prefers-reduced-motion: reduce\) \{[\s\S]*?\n    \}/) || [""])[0];
check("4  reduced-motion block sets the switch track transition to none", /\.switch-track[^{]*\{[^}]*transition:\s*none/.test(rm));
check("4  the switch has a :focus-visible ring", /:focus-visible[^{]*\{[^}]*outline:\s*2px solid[^}]*outline-offset:\s*2px/.test(css.slice(css.indexOf(".switch-input"))));
check("4  no new backdrop-filter in the switch rules", !/switch[^{]*\{[^}]*backdrop-filter/.test(css));

// 5  geometry: the knob never covers the state text, and the text is larger.
const rule = sel => {
  const esc = sel.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  return (css.match(new RegExp("(?:^|\\n)\\s*" + esc + "\\s*\\{([^}]*)\\}")) || ["", ""])[1];
};
const track = rule(".switch-track");
const knob = rule(".switch-track::before");
const onTrack = rule(".switch-input:checked + .switch-track");
const onKnob = rule(".switch-input:checked + .switch-track::before");
const state = rule(".switch-state");
const label = rule(".switch-group .switch");
const firstHtml = (css.match(/(^|\n)\s*(html\s*\{[^}]*\})/) || [0, 0, ""])[2];
const px = (decl, prop) => ((decl.match(new RegExp("(?:^|[;\\s])" + prop + ":\\s*(\\d+)px")) || [0, 0])[1] | 0);
check("5  an html rule has -webkit-text-size-adjust: 100%", /(^|\n)\s*html\s*\{[^}]*-webkit-text-size-adjust:\s*100%/.test(css));
check("5  an html rule has unprefixed text-size-adjust: 100%", /(^|\n)\s*html\s*\{[^}]*[^-]text-size-adjust:\s*100%/.test(css));
check("5  first html rule is exactly html { scroll-behavior: smooth; } (R7 literal)", firstHtml === "html { scroll-behavior: smooth; }");
check("5  track width 128px", px(track, "width") === 128);
check("5  track height 48px", px(track, "height") === 48);
check("5  track border-radius 24px", /border-radius:\s*24px/.test(track));
check("5  track font-size 17px", /font-size:\s*17px/.test(track));
check("5  knob is a 40px circle", px(knob, "width") === 40 && px(knob, "height") === 40);
check("5  knob top/left 4px", px(knob, "top") === 4 && px(knob, "left") === 4);
check("5  checked knob translateX(80px)", /translateX\(80px\)/.test(onKnob));
check("5  state text 17px / 700 / nowrap",
  /font-size:\s*17px/.test(state) && /font-weight:\s*700/.test(state) && /white-space:\s*nowrap/.test(state));
check("5  unchecked padding-left 52px (knob side), right 10px",
  /padding-left:\s*52px/.test(track) && /padding-right:\s*10px/.test(track));
check("5  checked padding-left 10px, padding-right 52px (knob side)",
  /padding-left:\s*10px/.test(onTrack) && /padding-right:\s*52px/.test(onTrack));
check("5  .switch-text font-size 1.25rem", /font-size:\s*1\.25rem/.test(rule(".switch-text")));
check("5  .switch-hint font-size 1rem", /font-size:\s*1rem/.test(rule(".switch-hint")));
check("5  label row min-height >= 56px", px(label, "min-height") >= 56);
check("5  label uses display: grid", /display:\s*grid/.test(label));
check("5  label has no flex-wrap", !/flex-wrap/.test(label));
check("5  label has no fixed height (min-height only)", !/(^|[;\s])height:/.test(label));
check("5  a max-width 480px media rule sets the label to one column",
  /@media \(max-width: 480px\) \{\s*\.switch-group \.switch \{[^}]*grid-template-columns:\s*minmax\(0, 1fr\);/.test(css));
const tx = (onKnob.match(/translateX\((\d+)px\)/) || [0, 0])[1] | 0;
check("5  knob travel fits: left + knob + gap + travel == track width (" +
  px(knob, "left") + "+" + px(knob, "width") + "+" + px(knob, "left") + "+" + tx + " vs " + px(track, "width") + ")",
  px(knob, "left") + px(knob, "width") + px(knob, "left") + tx === px(track, "width") && px(track, "width") === 128);

if (failed) {
  console.error("\n" + failed + " check(s) FAILED");
  process.exit(1);
}
console.log("\nall centers switch checks passed");
