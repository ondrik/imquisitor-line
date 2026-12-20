// Runs the UI end-to-end scenarios against mock.py in headless Chrome.
//
//   node run.mjs [--html FILE] [scenario...]
//
// Needs Node 22+, Python 3 and Chrome (google-chrome on the PATH, or $CHROME).
// Prints PASS / FAIL / ERROR per scenario; exits 1 on any FAIL or ERROR.
// Scenarios of open bugs (KNOWN_BUGS) that fail are XFAIL and don't fail the
// run; if one passes it is XPASS: the bug looks fixed, remove its entry.
// With IMQL_KNOWN_BUGS=1 known bugs are not expected to fail (for checking a fix).
import {spawn} from "node:child_process";
import path from "node:path";
import {fileURLToPath} from "node:url";
import {launch} from "./cdp.mjs";
import {scenarios} from "./scenarios.mjs";

// Scenario -> open issue it reproduces. Remove an entry when the bug is fixed.
const KNOWN_BUGS = {
  loadrace: 12,
  reconnect: 13,
  logout: 14,
  remotelogout: 14,
  previews: 15,
  loadingread: 16,
};
const issueURL = (n) => `https://github.com/ondrik/imquisitor-line/issues/${n}`;
const SCENARIO_TIMEOUT = 90_000;

const here = path.dirname(fileURLToPath(import.meta.url));
const args = process.argv.slice(2);
let html = path.join(here, "..", "index.html");
const names = [];
for (let i = 0; i < args.length; i++) {
  if (args[i] === "--html") html = path.resolve(args[++i]);
  else names.push(args[i]);
}
for (const n of names) if (!scenarios[n]) { console.error(`unknown scenario ${n}; have: ${Object.keys(scenarios).join(", ")}`); process.exit(2); }
const known = process.env.IMQL_KNOWN_BUGS === "1" ? {} : KNOWN_BUGS;
const gha = !!process.env.GITHUB_ACTIONS;

class Precondition extends Error {}

function startMock() {
  const mock = spawn("python3", [path.join(here, "mock.py"), "--port", "0", "--html", html], {stdio: ["ignore", "pipe", "inherit"]});
  return new Promise((resolve, reject) => {
    let buf = "";
    mock.stdout.on("data", (d) => {
      buf += d;
      const m = buf.match(/listening on (\d+)/);
      if (m) resolve({mock, base: `http://127.0.0.1:${m[1]}`});
    });
    mock.on("exit", (code) => reject(new Error(`mock.py exited (${code})`)));
  });
}

const {mock, base} = await startMock();
const ctl = async (p, body) => {
  const r = await fetch(base + p, body === undefined ? {} : {method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(body)});
  return r.json();
};

const results = [];
for (const name of names.length ? names : Object.keys(scenarios)) {
  const failures = [], pages = [];
  const t = {
    ctl,
    launch: async () => { const p = await launch(base + "/"); pages.push(p); return p; },
    need(cond, msg) { if (!cond) throw new Precondition(msg); },
    expect(cond, msg) { if (!cond) failures.push(msg); },
  };
  let error = null;
  const started = Date.now();
  let timer;
  try {
    await Promise.race([scenarios[name](t),
      new Promise((_, reject) => { timer = setTimeout(() => reject(new Error(`timed out after ${SCENARIO_TIMEOUT / 1000} s`)), SCENARIO_TIMEOUT); })]);
  } catch (e) {
    error = e instanceof Precondition ? `precondition failed: ${e.message}` : String(e.stack || e);
  } finally {
    clearTimeout(timer);
    for (const p of pages) await p.close().catch(() => {});
  }
  const issue = known[name];
  let status;
  if (error) status = "ERROR";
  else if (failures.length) status = issue ? "XFAIL" : "FAIL";
  else status = issue ? "XPASS" : "PASS";
  const secs = ((Date.now() - started) / 1000).toFixed(1);
  console.log(`${status.padEnd(5)} ${name} (${secs} s)${issue ? ` known bug #${issue} ${issueURL(issue)}` : ""}`);
  for (const f of failures) console.log(`        - ${f}`);
  if (error) console.log(`        ${error.replace(/\n/g, "\n        ")}`);
  if (status === "ERROR" || status === "FAIL") {
    const logs = pages.flatMap((p) => p.logs);
    if (logs.length) console.log(`        console: ${JSON.stringify(logs)}`);
    if (gha) console.log(`::error title=UI e2e ${name}::${status}: ${(error || failures.join("; ")).split("\n")[0]}`);
  }
  if (status === "XPASS") {
    const msg = `scenario ${name} passes although it is marked as known bug #${issue}; if the bug is fixed, remove it from KNOWN_BUGS in run.mjs and close the issue`;
    console.log(`        warning: ${msg}`);
    if (gha) console.log(`::warning title=UI e2e ${name} passes::${msg}`);
  }
  results.push(status);
}

mock.removeAllListeners("exit");
mock.kill();
const count = (s) => results.filter((r) => r === s).length;
console.log(`\n${count("PASS")} passed, ${count("XFAIL")} known bugs (expected failures), ${count("XPASS")} unexpectedly passed, ${count("FAIL")} failed, ${count("ERROR")} errors`);
process.exit(count("FAIL") + count("ERROR") ? 1 : 0);
