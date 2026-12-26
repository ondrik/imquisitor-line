# Mock of the imquisitor-line web backend for the UI end-to-end tests.
# Serves the real ../index.html (or --html FILE) at / with {{NONCE}} replaced and
# the same CSP as server.go, and fake /api/... JSON. Prints "listening on PORT"
# once it accepts connections.
#
# Usage: python3 mock.py [--port N] [--html FILE]      (port 0 = pick a free one)
# Control endpoints:
#   GET  /ctl/config?key=val...  msgdelay, readsdelay (ms), nmsgs, links (0/1), account (A/B),
#                                mutedline (0/1: g1 is muted in the LINE app),
#                                senddelay (ms), sendfail (0/1: /send answers 502),
#                                hide (a message id /messages leaves out, as if unsent unnoticed),
#                                file (0/1: message 3 is a file, served at /api/media/3),
#                                post (0/1: message 3 is a LINE post whose text LINE cut at 100 characters),
#                                msgfail (ms; >0: /messages of g1 answers 502 after msgdelay + msgfail)
#   GET  /ctl/state?logged_in=0|1
#   POST /ctl/push               JSON event -> broadcast to all open SSE streams
#   GET  /ctl/drop               close all open SSE streams (EventSource reconnects)
#   GET  /ctl/log                counters + recorded POST bodies; /ctl/reset clears them
import argparse, base64, http.server, json, os, sys, threading, time, queue, secrets
from urllib.parse import urlparse, parse_qs

HERE = os.path.dirname(os.path.abspath(__file__))
ap = argparse.ArgumentParser()
ap.add_argument("--port", type=int, default=0)
ap.add_argument("--html", default=os.path.join(HERE, "..", "index.html"))
ARGS = ap.parse_args()
cfg = {"msgdelay": 0, "readsdelay": 0, "nmsgs": 3, "links": 0, "account": "A", "mutedline": 0,
       "senddelay": 0, "sendfail": 0, "hide": 0, "file": 0, "msgfail": 0, "post": 0}
state = {"logged_in": True}
log = {"preview": 0, "messages": 0, "reads": 0, "posts": [], "sse_connects": 0, "media": []}
lock = threading.Lock()
subs = []  # list of queue.Queue
T0 = 1766230000000
# A 1x1 PNG, for LINE emoji pictures (/api/sticon/...).
FILE = bytes(4 << 20)  # the file of message 3 (with file=1)
PNG = base64.b64decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")

def chats():
    if cfg["account"] == "A":
        g1 = {"id": "g1", "name": "Group", "group": True, "last_time": T0 + 10**6, "preview": "hi"}
        if cfg["mutedline"]: g1.update(muted=True, muted_line=True)
        return [g1,
                {"id": "u2", "name": "Ann", "last_time": T0, "preview": "You: Great (wonderful)",
                 "preview_emoji": [{"start": 11, "end": 22, "product": "p1", "emoji": "002"}]}]
    return [{"id": "z9", "name": "Other account chat", "last_time": T0, "preview": "B"}]

POST_TEXT = "I'll check current guidance on feeding after a tongue-tie release, let-down, and latch pain, then pu"

def msgs(chat):
    n = cfg["nmsgs"]
    out = []
    for i in range(1, n + 1):
        text = ("see https://example.com/page%d" % i) if cfg["links"] else ("old message %d" % i)
        out.append({"id": str(i), "chat": chat, "from": "u2" if i % 2 else "me", "from_me": i % 2 == 0,
                    "sender_name": "Ann" if i % 2 else "You", "time": T0 + i * 1000, "text": text})
        if cfg["file"] and i == 3:
            out[-1].update(text="[File]", placeholder=True, media={"kind": "file", "name": "big.zip", "size": len(FILE)})
        if cfg["post"] and i == 3:
            out[-1].update(text="[Post]", placeholder=True, post={"kind": "post", "text": POST_TEXT, "cut": True,
                                                                  "url": "https://line.me/R/group/home/posts/post?homeId=g1&postId=7"})
    return [m for m in out if m["id"] != str(cfg["hide"])]

def older(chat):
    return {"messages": [{"id": str(9000 + i), "chat": chat, "from": "u2", "sender_name": "Ann",
                          "time": T0 - 100000 + i * 1000, "text": "older %d" % i} for i in range(30)],
            "has_more": False}

def status():
    return {"logged_in": state["logged_in"], "connected": True, "name": "Me" + cfg["account"],
            "login": {"step": "idle"}, "unread": 0, "title": "LINE"}

def broadcast(evt):
    with lock:
        for q in subs: q.put(evt)

class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    def log_message(self, *a): pass
    def send(self, body, ct="application/json", code=200, extra=None):
        if isinstance(body, (list, dict)): body = json.dumps(body)
        if isinstance(body, str): body = body.encode()
        self.send_response(code)
        self.send_header("Content-Type", ct); self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        for k, v in (extra or {}).items(): self.send_header(k, v)
        self.end_headers(); self.wfile.write(body)
    def body(self):
        n = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(n) if n else b""
        try: return json.loads(raw or b"null")
        except Exception: return None
    def do_GET(self):
        u = urlparse(self.path); p = u.path; q = {k: v[0] for k, v in parse_qs(u.query).items()}
        if p == "/":
            nonce = secrets.token_hex(8)
            with open(ARGS.html, encoding="utf-8") as f:
                html = f.read().replace("{{NONCE}}", nonce)
            csp = ("default-src 'none'; script-src 'nonce-%s'; style-src 'nonce-%s'; img-src 'self' data:; "
                   "media-src 'self' blob:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'") % (nonce, nonce)
            return self.send(html, "text/html; charset=utf-8", extra={"Content-Security-Policy": csp})
        if p == "/ctl/config":
            for k, v in q.items(): cfg[k] = v if k == "account" else int(v)
            return self.send(cfg)
        if p == "/ctl/state":
            state["logged_in"] = q.get("logged_in") == "1"; return self.send(state)
        if p == "/ctl/drop":
            with lock:
                for s in subs: s.put(None)
            return self.send({"dropped": len(subs)})
        if p == "/ctl/log": return self.send(log)
        if p == "/ctl/reset":
            log.update(preview=0, messages=0, reads=0, posts=[], media=[]); return self.send(log)
        if p == "/api/state": return self.send(status())
        if not state["logged_in"] and p not in ("/api/events",):
            return self.send({"error": "not logged in"}, code=409)
        if p == "/api/chats": return self.send(chats())
        parts = p.split("/")
        if len(parts) == 5 and parts[2] == "chats":
            cid, what = parts[3], parts[4]
            if what == "messages":
                log["messages"] += 1; time.sleep(cfg["msgdelay"] / 1000)
                if cfg["msgfail"] and cid == "g1":
                    time.sleep(cfg["msgfail"] / 1000); return self.send({"error": "LINE said no"}, code=502)
                return self.send(msgs(cid))
            if what == "reads":
                log["reads"] += 1; time.sleep(cfg["readsdelay"] / 1000); return self.send({"u2": T0 + 10**6})
            if what == "older": return self.send(older(cid))
            if what == "members": return self.send([{"mid": "u2", "name": "Ann"}, {"mid": "u3", "name": "Bob"}])
        if p == "/api/preview":
            log["preview"] += 1
            return self.send({"url": q.get("url"), "domain": "example.com", "title": "T " + q.get("url", "")})
        if p == "/api/stickers": return self.send([{"id": "1" + cfg["account"], "name": "Pack of " + cfg["account"], "stickers": ["5"]}])
        if p == "/api/reactions": return self.send([])
        if p == "/api/emoji":
            return self.send([{"id": "p1", "name": "Smiles", "emoji": [{"id": "001", "text": "(smile)"}, {"id": "002", "text": "(emoji)"}]}])
        if p.startswith("/api/sticon/"): return self.send(PNG, "image/png")
        if p.startswith("/api/media/"):
            log["media"].append(self.path)
            if p == "/api/media/3" and cfg["file"]:
                extra = {"Content-Disposition": "attachment; filename=big.zip"} if "save" in q else {}
                return self.send(FILE, "application/octet-stream", extra=extra)
            return self.send({"error": "unknown media"}, code=404)
        if p == "/api/friends": return self.send([])
        if p == "/api/events":
            log["sse_connects"] += 1
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream"); self.send_header("Cache-Control", "no-store")
            self.send_header("Connection", "close"); self.end_headers()
            self.close_connection = True
            qq = queue.Queue()
            with lock: subs.append(qq)
            try:
                self.wfile.write(b"retry: 500\n\n"); self.wfile.flush()
                while True:
                    try: evt = qq.get(timeout=20)
                    except queue.Empty:
                        self.wfile.write(b": ping\n\n"); self.wfile.flush(); continue
                    if evt is None: break
                    self.wfile.write(("data: " + json.dumps(evt) + "\n\n").encode()); self.wfile.flush()
            except Exception: pass
            finally:
                with lock: subs.remove(qq)
            return
        return self.send({"error": "nope"}, code=404)
    def do_POST(self):
        p = urlparse(self.path).path; b = self.body()
        if p == "/ctl/push": broadcast(b); return self.send({"ok": True, "subs": len(subs)})
        log["posts"].append({"path": p, "body": b})
        if p == "/api/logout":
            state["logged_in"] = False; return self.send(status())
        if p.endswith("/send"):
            time.sleep(cfg["senddelay"] / 1000)
            if cfg["sendfail"]: return self.send({"error": "LINE said no"}, code=502)
            return self.send({"id": "s%d" % len(log["posts"]), "chat": p.split("/")[3], "from": "me", "from_me": True,
                              "sender_name": "You", "time": int(time.time() * 1000), "text": (b or {}).get("text", ""),
                              "emoji": (b or {}).get("emoji") or []})
        return self.send({"ok": True})

class Server(http.server.ThreadingHTTPServer):
    daemon_threads = True
    def handle_error(self, request, client_address):
        # The page went away mid-response (Chrome closed, navigation): not an error.
        if not isinstance(sys.exc_info()[1], (BrokenPipeError, ConnectionResetError)):
            super().handle_error(request, client_address)

srv = Server(("127.0.0.1", ARGS.port), H)
print("listening on %d" % srv.server_address[1], flush=True)
srv.serve_forever()
