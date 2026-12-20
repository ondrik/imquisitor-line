// Minimal Chrome DevTools Protocol driver: starts headless Chrome on a page
// and lets a scenario evaluate JavaScript in it and send input events.
// Chrome is $CHROME, or google-chrome on the PATH. Needs Node 22+ (WebSocket).
import {spawn} from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";

export const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// Waits for Chrome to print its DevTools WebSocket URL on stderr.
function devtoolsURL(chrome) {
  return new Promise((resolve, reject) => {
    let buf = "";
    const timer = setTimeout(() => reject(new Error("Chrome did not start within 20 s:\n" + buf)), 20000);
    chrome.stderr.on("data", (d) => {
      buf += d;
      const m = buf.match(/DevTools listening on (ws:\/\/\S+)/);
      if (m) { clearTimeout(timer); resolve(m[1]); }
    });
    chrome.on("exit", (code) => { clearTimeout(timer); reject(new Error(`Chrome exited (${code}):\n` + buf)); });
  });
}

export async function launch(url) {
  const profile = fs.mkdtempSync(path.join(os.tmpdir(), "imql-e2e-"));
  const chrome = spawn(process.env.CHROME || "google-chrome", [
    "--headless=new", "--no-sandbox", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
    "--remote-debugging-port=0", `--user-data-dir=${profile}`, "--window-size=1000,700", "about:blank"],
  {stdio: ["ignore", "ignore", "pipe"], detached: true}); // own process group, to kill its helpers too
  let ws;
  const exited = new Promise((r) => chrome.on("exit", r));
  // close kills Chrome and its helper processes and removes its profile.
  const close = async () => {
    try { ws?.close(); } catch { /* ignore */ }
    try { process.kill(-chrome.pid, "SIGKILL"); } catch { /* already gone */ }
    await exited;
    for (let i = 0; i < 20; i++) {
      try { fs.rmSync(profile, {recursive: true, force: true}); return; } catch { await sleep(100); } // helpers may still be writing
    }
    console.error(`warning: could not remove ${profile}`);
  };
  try {
    const browserURL = await devtoolsURL(chrome);
    const port = new URL(browserURL).port;
    let target;
    for (let i = 0; i < 50 && !target; i++) {
      try { target = (await (await fetch(`http://127.0.0.1:${port}/json/list`)).json()).find((t) => t.type === "page"); } catch { /* not yet */ }
      if (!target) await sleep(100);
    }
    if (!target) throw new Error("no page target in Chrome");
    ws = new WebSocket(target.webSocketDebuggerUrl);
    await new Promise((resolve, reject) => { ws.addEventListener("open", resolve); ws.addEventListener("error", reject); });
  } catch (e) {
    await close();
    throw e;
  }
  let id = 0;
  const pending = new Map(), logs = [];
  ws.addEventListener("message", (e) => {
    const msg = JSON.parse(e.data);
    if (msg.id && pending.has(msg.id)) { pending.get(msg.id)(msg); pending.delete(msg.id); }
    else if (msg.method === "Runtime.consoleAPICalled") logs.push(msg.params.args.map((a) => a.value ?? a.description).join(" "));
    else if (msg.method === "Runtime.exceptionThrown") logs.push("exception: " + (msg.params.exceptionDetails.exception?.description || msg.params.exceptionDetails.text));
  });
  const send = (method, params = {}) => new Promise((r) => { const i = ++id; pending.set(i, r); ws.send(JSON.stringify({id: i, method, params})); });
  // ev evaluates expr in the page (awaiting promises) and returns its value.
  const ev = async (expr) => {
    const r = await send("Runtime.evaluate", {expression: expr, awaitPromise: true, returnByValue: true});
    if (r.error) throw new Error("eval: " + r.error.message);
    if (r.result?.exceptionDetails) throw new Error("eval: " + (r.result.exceptionDetails.exception?.description || r.result.exceptionDetails.text));
    return r.result?.result?.value;
  };
  const key = async (k, code, vk) => {
    await send("Input.dispatchKeyEvent", {type: "keyDown", key: k, code, windowsVirtualKeyCode: vk});
    await send("Input.dispatchKeyEvent", {type: "keyUp", key: k, code, windowsVirtualKeyCode: vk});
  };
  await send("Runtime.enable");
  await send("Page.enable");
  await send("Page.navigate", {url});
  for (let i = 0; i < 100; i++) {
    if (await ev("typeof selectChat === 'function' && chats.length > 0").catch(() => false)) break;
    await sleep(100);
  }
  return {send, ev, key, enter: () => key("Enter", "Enter", 13), type: (text) => send("Input.insertText", {text}), logs, close};
}
