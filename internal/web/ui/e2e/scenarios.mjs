// UI end-to-end scenarios. Each one drives index.html in headless Chrome
// against mock.py and checks the CORRECT behaviour:
//   t.need(cond, msg)   a precondition; if it fails the scenario is broken (ERROR)
//   t.expect(cond, msg) the behaviour under test; failures are collected (FAIL)
// Scenarios for open bugs are listed in KNOWN_BUGS in run.mjs.
import {sleep} from "./cdp.mjs";

const T0 = 1766230000000;
const TEXT = `document.getElementById("messages").innerText.replace(/\\s+/g, " ")`;
const visible = (id) => `(!document.getElementById(${JSON.stringify(id)}).classList.contains("hidden") && !!document.getElementById(${JSON.stringify(id)}).offsetParent)`;

async function reset(t, config = "") {
  await t.ctl("/ctl/config?msgdelay=0&readsdelay=0&nmsgs=3&links=0&account=A&mutedline=0&senddelay=0&sendfail=0&hide=0&file=0&msgfail=0&post=0");
  await t.ctl("/ctl/state?logged_in=1");
  if (config) await t.ctl("/ctl/config?" + config);
  await t.ctl("/ctl/reset");
}

const liveMessage = (id, text) => ({type: "message", chat: "g1", message: {id, chat: "g1", from: "u2", sender_name: "Ann", time: T0 + 5000, text}});

// After logging in again as account B, nothing of account A's open chat is left.
async function expectCleanAfterRelogin(t, p) {
  t.need((await p.ev("JSON.stringify(chats.map((c) => c.name))")) === JSON.stringify(["Other account chat"]), "chat list of account B shown after login");
  t.expect((await p.ev("openChat && openChat.id")) === null, "no chat is open after logging in again");
  t.expect(!(await p.ev(visible("conv-header"))), "the old chat's header is hidden");
  t.expect(!(await p.ev(visible("composer"))), "the old chat's composer is hidden");
  t.expect((await p.ev(TEXT)).trim() === "Select a chat", `the message pane says "Select a chat" (got ${JSON.stringify((await p.ev(TEXT)).slice(0, 80))})`);
  t.expect((await p.ev("stickerPacks")) === null, "account A's sticker packs are not cached any more");
  await p.ev("document.getElementById('text').focus(); 1");
  await p.type("hello");
  await p.enter();
  await sleep(500);
  const posts = (await t.ctl("/ctl/log")).posts.filter((x) => x.path.startsWith("/api/chats/g1/"));
  t.expect(posts.length === 0, `nothing is sent to account A's chat g1 (got ${JSON.stringify(posts)})`);
}

async function waitPreviews(p, n) {
  for (let i = 0; i < 150; i++) {
    if (await p.ev(`document.querySelectorAll(".link-preview").length >= ${n}`)) return;
    await sleep(100);
  }
}

export const scenarios = {
  // Control: opening a chat shows its header, messages and composer.
  async openchat(t) {
    await reset(t);
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1')");
      t.expect((await p.ev("document.getElementById('conv-name').textContent")) === "Group", "header shows the chat name");
      const text = await p.ev(TEXT);
      for (const m of ["old message 1", "old message 2", "old message 3"]) t.expect(text.includes(m), `"${m}" is shown`);
      t.expect(await p.ev(visible("composer")), "composer is visible");
    } finally { await p.close(); }
  },

  // A LINE emoji in the chat list's last-message line is a picture, as in
  // the chat, not its "(wonderful)" text.
  async previewemoji(t) {
    await reset(t);
    const p = await t.launch();
    try {
      const sel = `[...document.querySelectorAll("#chats .chat")].find((c) => c.textContent.includes("Ann")).querySelector(".preview")`;
      t.need(await p.ev(`!!(${sel})`), "Ann's chat is listed with a preview");
      t.expect((await p.ev(`${sel}.textContent`)) === "You: Great ", `the text around the emoji is shown (got ${JSON.stringify(await p.ev(`${sel}.textContent`))})`);
      const img = `${sel}.querySelector("img.inline-emoji")`;
      t.expect(await p.ev(`!!${img} && ${img}.alt === "(wonderful)" && ${img}.getAttribute("src").includes("p1") && ${img}.getAttribute("src").includes("002")`),
        `the emoji is a picture of p1/002 with its text as alt (got ${await p.ev(`${sel}.innerHTML`)})`);
    } finally { await p.close(); }
  },

  // A chat muted in the LINE app: the helper can't unmute it, so the bell is
  // dimmed, the header says so, and a click explains it instead of doing nothing.
  async linemuted(t) {
    await reset(t, "mutedline=1");
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1')");
      t.expect(await p.ev(visible("conv-note")), `the header says "Muted in LINE"`);
      t.expect(await p.ev("document.getElementById('mute-btn').classList.contains('line-muted')"), "the bell is dimmed");
      t.expect(!(await p.ev("document.getElementById('mute-btn').disabled")), "the bell can be clicked");
      await p.ev("document.getElementById('mute-btn').click(); 1");
      await sleep(300);
      t.expect(/unmute this chat in LINE/.test(await p.ev("(document.getElementById('toast') || {}).textContent || ''")), "clicking explains where to unmute it");
      const posts = (await t.ctl("/ctl/log")).posts.filter((x) => x.path.endsWith("/mute"));
      t.expect(posts.length === 0, `nothing is sent to the helper (got ${JSON.stringify(posts)})`);
      await p.ev("selectChat('u2')");
      t.expect(!(await p.ev(visible("conv-note"))), "a chat not muted in LINE has no note");
      t.expect(!(await p.ev("document.getElementById('mute-btn').classList.contains('line-muted')")), "and a normal bell");
    } finally { await p.close(); }
  },

  // Control: Enter sends the draft to the open chat and shows the sent message.
  async send(t) {
    await reset(t);
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1')");
      await p.ev("document.getElementById('text').focus(); 1");
      await p.type("hello there");
      await p.enter();
      await sleep(500);
      const posts = (await t.ctl("/ctl/log")).posts.filter((x) => x.path.endsWith("/send"));
      t.expect(posts.length === 1 && posts[0].path === "/api/chats/g1/send" && posts[0].body.text === "hello there", `one POST /api/chats/g1/send {"text":"hello there"} (got ${JSON.stringify(posts)})`);
      t.expect((await p.ev("document.getElementById('text').value")) === "", "draft is cleared");
      t.expect((await p.ev(TEXT)).includes("hello there"), "the sent message is shown");
    } finally { await p.close(); }
  },

  // #48: pressing Enter again while a slow send is in flight must not send
  // the same message twice.
  async doublesend(t) {
    await reset(t, "senddelay=800");
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1')");
      await p.ev("document.getElementById('text').focus(); 1");
      await p.type("hello");
      await p.enter();
      await sleep(100);
      await p.enter();
      await sleep(1500);
      const posts = (await t.ctl("/ctl/log")).posts.filter((x) => x.path.endsWith("/send"));
      t.expect(posts.length === 1, `one send (got ${JSON.stringify(posts.map((x) => x.body))})`);
    } finally { await p.close(); }
  },

  // #49: text typed while a send is in flight survives the send's response.
  async typeafter(t) {
    await reset(t, "senddelay=800");
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1')");
      await p.ev("document.getElementById('text').focus(); 1");
      await p.type("hello");
      await p.enter();
      await sleep(100);
      await p.type(" second thought");
      await sleep(1200);
      const v = await p.ev("document.getElementById('text').value");
      t.expect(v.includes("second thought"), `text typed during the send is kept (got ${JSON.stringify(v)})`);
      const posts = (await t.ctl("/ctl/log")).posts.filter((x) => x.path.endsWith("/send"));
      t.expect(posts.length === 1 && posts[0].body.text === "hello", `only "hello" was sent (got ${JSON.stringify(posts.map((x) => x.body))})`);
    } finally { await p.close(); }
  },

  // #49: a draft written in another chat while a send is in flight survives.
  async switchchat(t) {
    await reset(t, "senddelay=800");
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1')");
      await p.ev("document.getElementById('text').focus(); 1");
      await p.type("hello g1");
      await p.enter();
      await sleep(100);
      await p.ev("selectChat('u2')");
      await p.ev("const i = document.getElementById('text'); i.focus(); i.select(); 1");
      await p.type("private note for Ann");
      t.need((await p.ev("document.getElementById('text').value")) === "private note for Ann", "draft typed in u2");
      await sleep(1200);
      const v = await p.ev("document.getElementById('text').value");
      t.expect(v === "private note for Ann", `u2 draft is kept after the g1 send returns (got ${JSON.stringify(v)})`);
    } finally { await p.close(); }
  },

  // #49: a send that fails puts the draft back, with its mention and reply
  // target, so it can be sent again.
  async sendfail(t) {
    await reset(t, "sendfail=1");
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1')");
      await p.ev(`document.querySelector('.m[data-id="1"] .reply-btn').click(); 1`);
      await p.ev("document.getElementById('text').focus(); 1");
      await p.type("@An");
      await sleep(300);
      t.need(await p.ev(visible("mention-list")), "mention list opens on @An");
      await p.enter();
      await p.type("look");
      await p.enter();
      await sleep(500);
      t.need((await t.ctl("/ctl/log")).posts.filter((x) => x.path.endsWith("/send")).length === 1, "one failed send");
      t.expect(await p.ev(visible("send-error")), "the error is shown");
      const st = await p.ev("({draft: document.getElementById('text').value, mentions: pendingMentions.length, reply: replyTarget && replyTarget.id})");
      t.expect(st.draft === "@Ann look" && st.mentions === 1 && st.reply === "1", `the draft is back with its mention and reply (got ${JSON.stringify(st)})`);
      await t.ctl("/ctl/config?sendfail=0");
      await p.enter();
      await sleep(500);
      const posts = (await t.ctl("/ctl/log")).posts.filter((x) => x.path.endsWith("/send"));
      const b = posts[1]?.body || {};
      t.expect(posts.length === 2 && b.text === "@Ann look" && b.reply_to === "1" && b.mentions?.length === 1,
        `sent again as a reply with the mention (got ${JSON.stringify(posts.map((x) => x.body))})`);
    } finally { await p.close(); }
  },

  // #49: a send that fails after the user went to another chat puts the
  // draft back into its own chat, not into the open one.
  async sendfailaway(t) {
    await reset(t, "sendfail=1&senddelay=600");
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1')");
      await p.ev("document.getElementById('text').focus(); 1");
      await p.type("for the group");
      await p.enter();
      await sleep(100);
      await p.ev("selectChat('u2')");
      await sleep(1000);
      t.expect((await p.ev("document.getElementById('text').value")) === "", "Ann's composer stays empty");
      t.expect(/Not sent to Group/.test(await p.ev("(document.getElementById('toast') || {}).textContent || ''")), "a toast says the group's message was not sent");
      await p.ev("selectChat('g1')");
      const v = await p.ev("document.getElementById('text').value");
      t.expect(v === "for the group", `the group's draft is back (got ${JSON.stringify(v)})`);
    } finally { await p.close(); }
  },

  // #50: a draft typed in one chat must not follow the user into another chat.
  async draftcarry(t) {
    await reset(t);
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1')");
      await p.ev("document.getElementById('text').focus(); 1");
      await p.type("secret for group");
      await p.ev("selectChat('u2')");
      await sleep(300);
      const draft = await p.ev("document.getElementById('text').value");
      t.expect(draft === "", `composer is empty in Ann's chat (got ${JSON.stringify(draft)})`);
      await p.ev("document.getElementById('text').focus(); 1");
      await p.enter();
      await sleep(500);
      const posts = (await t.ctl("/ctl/log")).posts.filter((x) => x.path === "/api/chats/u2/send");
      t.expect(posts.length === 0, `nothing written for the group is sent to Ann (got ${JSON.stringify(posts.map((x) => x.body))})`);
    } finally { await p.close(); }
  },

  // #50: each chat keeps its draft, with picked mentions and reply target,
  // when the user switches away and back.
  async draftback(t) {
    await reset(t);
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1')");
      await p.ev(`document.querySelector('.m[data-id="1"] .reply-btn').click(); 1`);
      await p.ev("document.getElementById('text').focus(); 1");
      await p.type("@An");
      await sleep(300);
      t.need(await p.ev(visible("mention-list")), "mention list opens on @An");
      await p.enter();
      await p.type("hi");
      await p.ev("selectChat('u2')");
      t.expect(!(await p.ev(visible("reply-bar"))), "no reply bar in Ann's chat");
      await p.ev("selectChat('g1')");
      const st = await p.ev(`({draft: document.getElementById('text').value, mentions: pendingMentions.length, reply: replyTarget && replyTarget.id, bar: ${visible("reply-bar")}})`);
      t.expect(st.draft === "@Ann hi" && st.mentions === 1 && st.reply === "1" && st.bar, `the group's draft is back (got ${JSON.stringify(st)})`);
      await p.ev("document.getElementById('text').focus(); 1");
      await p.enter();
      await sleep(500);
      const posts = (await t.ctl("/ctl/log")).posts.filter((x) => x.path.endsWith("/send"));
      const b = posts[0]?.body || {};
      t.expect(posts.length === 1 && posts[0].path === "/api/chats/g1/send" && b.reply_to === "1" && b.mentions?.length === 1,
        `sent to the group as a reply with the mention (got ${JSON.stringify(posts)})`);
    } finally { await p.close(); }
  },

  // #50: clicking the already-open chat must not drop the picked mention.
  async reclick(t) {
    await reset(t);
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1')");
      await sleep(300);
      await p.ev("document.getElementById('text').focus(); 1");
      await p.type("@An");
      await sleep(300);
      t.need(await p.ev(visible("mention-list")), "mention list opens on @An");
      await p.enter();
      await p.type("look at this");
      t.need((await p.ev("pendingMentions.length")) === 1, "one mention picked");
      await p.ev(`[...document.querySelectorAll("#chats .chat")].find((c) => c.textContent.includes("Group")).click(); 1`);
      await sleep(500);
      await p.ev("document.getElementById('text').focus(); 1");
      await p.enter();
      await sleep(500);
      const posts = (await t.ctl("/ctl/log")).posts.filter((x) => x.path === "/api/chats/g1/send");
      const b = posts[0]?.body || {};
      t.expect(posts.length === 1 && Array.isArray(b.mentions) && b.mentions.length === 1,
        `sent with the mention (got ${JSON.stringify(posts.map((x) => x.body))})`);
    } finally { await p.close(); }
  },

  // #52: Safari/WKWebView: the Enter that confirms an IME conversion arrives
  // after compositionend, with isComposing=false and keyCode 229. It must
  // not send the draft.
  async imeenter(t) {
    await reset(t);
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1')");
      await p.ev(`(() => {
        const ta = document.getElementById("text");
        ta.focus();
        ta.dispatchEvent(new CompositionEvent("compositionstart", {bubbles: true, data: ""}));
        ta.value = "\\u3053\\u3093\\u306b\\u3061\\u306f";
        ta.dispatchEvent(new CompositionEvent("compositionend", {bubbles: true, data: ta.value}));
        // WebKit order: compositionend, then keydown Enter (isComposing false, keyCode 229).
        const e = new KeyboardEvent("keydown", {key: "Enter", code: "Enter", keyCode: 229, which: 229, isComposing: false, bubbles: true, cancelable: true});
        ta.dispatchEvent(e);
        return e.keyCode;
      })()`);
      await sleep(500);
      const posts = (await t.ctl("/ctl/log")).posts.filter((x) => x.path.endsWith("/send"));
      t.expect(posts.length === 0, `the Enter confirming the IME conversion sends nothing (got ${JSON.stringify(posts)})`);
      const v = await p.ev("document.getElementById('text').value");
      t.expect(v === "こんにちは", `the draft keeps the converted text (got ${JSON.stringify(v)})`);
    } finally { await p.close(); }
  },

  // #68: typing in the chat search box while a chat is still loading: the
  // search box keeps the focus, nothing ends up in the message draft.
  async focussteal(t) {
    await reset(t, "msgdelay=1500");
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1'); 1");            // starts the slow /messages load
      await p.ev("document.getElementById('search').focus(); 1");
      await p.type("An");
      await sleep(2500);                            // the load finishes
      await p.type("n");
      const st = JSON.parse(await p.ev(`JSON.stringify({active: document.activeElement.id, search: document.getElementById("search").value, draft: document.getElementById("text").value})`));
      t.expect(st.active === "search", `the search box keeps the focus (got ${JSON.stringify(st.active)})`);
      t.expect(st.search === "Ann", `the search box has "Ann" (got ${JSON.stringify(st.search)})`);
      t.expect(st.draft === "", `the message draft is empty (got ${JSON.stringify(st.draft)})`);
    } finally { await p.close(); }
  },

  // The emoji panel: opens from the composer, inserts a Unicode emoji at the
  // caret and puts focus back in the draft; Escape and a click outside close it.
  async emojipanel(t) {
    await reset(t);
    const p = await t.launch();
    try {
      await p.ev("localStorage.clear(); selectChat('g1')");
      await p.ev("document.getElementById('text').focus(); 1");
      await p.type("hi  there");
      await p.ev("document.getElementById('text').setSelectionRange(3, 3); 1");
      await p.ev("document.getElementById('emoji-btn').click(); 1");
      t.need(await p.ev(visible("emoji-panel")), "the emoji panel opens");
      t.expect((await p.ev("document.getElementById('emoji-btn').getAttribute('aria-expanded')")) === "true", "the button says the panel is open");
      t.need(await p.ev(`!!document.querySelector("#emoji-panel .sp-tabs button[title='Smileys']")`), "there is a Smileys tab");
      await p.ev(`document.querySelector("#emoji-panel .sp-tabs button[title='Smileys']").click(); 1`);
      t.expect(await p.ev(visible("emoji-panel")), "choosing a tab keeps the panel open");
      t.need((await p.ev(`document.querySelector("#emoji-panel .ep-grid button").textContent`)) === "😀", "the Smileys tab starts with 😀");
      await p.ev(`(() => { const b = document.querySelector("#emoji-panel .ep-grid button"); b.focus(); b.click(); return 1; })()`);
      t.expect((await p.ev("document.getElementById('text').value")) === "hi 😀 there", `the emoji is inserted at the caret (got ${JSON.stringify(await p.ev("document.getElementById('text').value"))})`);
      t.expect((await p.ev("document.activeElement && document.activeElement.id")) === "text", "focus is back in the draft");
      t.expect((await p.ev("document.getElementById('text').selectionStart")) === 5, "the caret is after the emoji");
      await p.key("Escape", "Escape", 27);
      t.expect(!(await p.ev(visible("emoji-panel"))), "Escape closes the panel");
      t.expect((await p.ev("document.getElementById('emoji-btn').getAttribute('aria-expanded')")) === "false", "the button says the panel is closed");
      await p.ev("document.getElementById('emoji-btn').click(); 1");
      t.expect((await p.ev(`(document.querySelector("#emoji-panel .sp-tabs button.active") || {}).title`)) === "Smileys", "reopened, it shows the last tab");
      await p.ev(`document.querySelector("#emoji-panel .sp-tabs button[title='Recently used']").click(); 1`);
      t.expect((await p.ev(`[...document.querySelectorAll("#emoji-panel .ep-grid button")].map((b) => b.textContent).join("")`)) === "😀", "the Recently used tab has 😀");
      await p.ev("document.getElementById('messages').click(); 1");
      t.expect(!(await p.ev(visible("emoji-panel"))), "a click outside closes the panel");
      const posts = (await t.ctl("/ctl/log")).posts.filter((x) => x.path.endsWith("/send"));
      t.expect(posts.length === 0, "nothing was sent");
    } finally { await p.close(); }
  },

  // A LINE emoji picked in the panel is sent as an emoji span over its text
  // (UTF-16 offsets) and shown as a picture in the sent message.
  async lineemojisend(t) {
    await reset(t);
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1')");
      await p.ev("document.getElementById('text').focus(); 1");
      await p.type("čau 😀 ");
      await p.ev("document.getElementById('emoji-btn').click(); 1");
      await p.ev(`document.querySelector("#emoji-panel .sp-tabs button[title='LINE emoji']").click(); 1`);
      let ok = false;
      for (let i = 0; i < 50 && !ok; i++) {
        ok = await p.ev(`!!document.querySelector("#emoji-panel .ep-grid button[title='(smile)']")`);
        if (!ok) await sleep(100);
      }
      t.need(ok, "the LINE emoji tab lists the user's LINE emoji");
      t.expect((await p.ev(`(document.querySelector("#emoji-panel .ep-head") || {}).textContent`)) === "Smiles", "under the pack's name");
      await p.ev(`document.querySelector("#emoji-panel .ep-grid button[title='(smile)']").click(); 1`);
      await p.type(" ok");
      t.need((await p.ev("document.getElementById('text').value")) === "čau 😀 (smile) ok", `draft is "čau 😀 (smile) ok" (got ${JSON.stringify(await p.ev("document.getElementById('text').value"))})`);
      await p.enter();
      await sleep(500);
      const posts = (await t.ctl("/ctl/log")).posts.filter((x) => x.path.endsWith("/send"));
      const want = JSON.stringify([{start: 7, end: 14, product: "p1", emoji: "001"}]);
      t.expect(posts.length === 1 && posts[0].path === "/api/chats/g1/send" && posts[0].body.text === "čau 😀 (smile) ok" &&
        JSON.stringify(posts[0].body.emoji) === want, `POST /api/chats/g1/send with emoji ${want} (got ${JSON.stringify(posts)})`);
      t.expect(await p.ev(`!!document.querySelector("#messages img.inline-emoji[alt='(smile)']")`), "the sent message shows the LINE emoji as a picture");
      t.expect((await p.ev("pendingEmoji.length")) === 0, "the picked emoji are forgotten after sending");
    } finally { await p.close(); }
  },

  // A LINE emoji whose text was edited, or a draft cleared and retyped, is
  // sent as plain text.
  async lineemojibroken(t) {
    await reset(t);
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1')");
      const pick = async () => {
        await p.ev("document.getElementById('emoji-btn').click(); 1");
        await p.ev(`document.querySelector("#emoji-panel .sp-tabs button[title='LINE emoji']").click(); 1`);
        for (let i = 0; i < 50; i++) {
          if (await p.ev(`!!document.querySelector("#emoji-panel .ep-grid button[title='(smile)']")`)) break;
          await sleep(100);
        }
        await p.ev(`document.querySelector("#emoji-panel .ep-grid button[title='(smile)']").click(); 1`);
        await p.key("Escape", "Escape", 27);
      };
      const edit = (js) => p.ev(`(() => { const t = document.getElementById('text'); ${js}; t.dispatchEvent(new Event('input')); return t.value; })()`);
      await p.ev("document.getElementById('text').focus(); 1");
      await p.type("a ");
      await pick();
      t.need((await p.ev("document.getElementById('text').value")) === "a (smile)", "the LINE emoji's text is in the draft");
      await edit("t.value = t.value.slice(0, -1)");   // delete the ")"
      await p.enter();
      await sleep(500);
      let posts = (await t.ctl("/ctl/log")).posts.filter((x) => x.path.endsWith("/send"));
      t.expect(posts.length === 1 && posts[0].body.text === "a (smile" && !("emoji" in posts[0].body), `a broken emoji text is sent as text, without emoji (got ${JSON.stringify(posts)})`);
      await pick();
      await edit("t.value = ''");
      await edit("t.value = 'b (smile)'");
      await p.enter();
      await sleep(500);
      posts = (await t.ctl("/ctl/log")).posts.filter((x) => x.path.endsWith("/send"));
      t.expect(posts.length === 2 && posts[1].body.text === "b (smile)" && !("emoji" in posts[1].body), `after clearing the draft, typed "(smile)" is just text (got ${JSON.stringify(posts.slice(1))})`);
    } finally { await p.close(); }
  },

  // Suggestions while typing: "love" offers ❤️ in a strip above the draft
  // (not over it); Tab adds the first one after the word, which stays, and it
  // goes to "Recently used". Matching ignores case and accents ("Diky" finds
  // "díky"). Escape hides the strip for that word; ↓ + Enter picks.
  async suggestemoji(t) {
    await reset(t);
    const p = await t.launch();
    try {
      await p.ev("localStorage.clear(); selectChat('g1')");
      await p.ev("document.getElementById('text').focus(); 1");
      await p.type("I love");
      t.need(await p.ev(visible("suggest")), "typing \"love\" shows the suggestion strip");
      const strip = await p.ev(`[...document.querySelectorAll("#suggest button")].map((b) => b.textContent)`);
      t.expect(strip.includes("❤️") && strip.length <= 8, `the strip offers ❤️, at most 8 items (got ${JSON.stringify(strip)})`);
      t.expect(await p.ev(`(() => { const s = document.getElementById("suggest").getBoundingClientRect(), x = document.getElementById("text").getBoundingClientRect(); return s.bottom <= x.top; })()`), "the strip is above the draft, not over it");
      t.expect((await p.ev(`document.querySelectorAll("#suggest button.active").length`)) === 0, "nothing is highlighted at first");
      await p.key("Tab", "Tab", 9);
      t.expect((await p.ev("document.getElementById('text').value")) === "I love " + strip[0], `Tab adds the first emoji after the word (got ${JSON.stringify(await p.ev("document.getElementById('text').value"))})`);
      t.expect((await p.ev("document.activeElement && document.activeElement.id")) === "text", "focus stays in the draft");
      t.expect(!(await p.ev(visible("suggest"))), "the strip is hidden after picking");
      t.expect((await p.ev("recentEmoji().map((x) => x.u).join('')")) === strip[0], "the picked emoji is in Recently used");
      await p.type(" Diky");
      t.expect((await p.ev(`[...document.querySelectorAll("#suggest button")].map((b) => b.textContent)`)).includes("🙏"), "\"Diky\" (no accent, capital) offers 🙏 for \"díky\"");
      await p.key("Escape", "Escape", 27);
      t.expect(!(await p.ev(visible("suggest"))), "Escape hides the strip");
      await p.type("x");
      t.expect(!(await p.ev(visible("suggest"))), "and it stays hidden while that word is typed");
      await p.type(" cake");
      t.need(await p.ev(visible("suggest")), "a new word shows the strip again");
      await p.key("ArrowDown", "ArrowDown", 40);
      await p.key("ArrowDown", "ArrowDown", 40);
      t.expect((await p.ev(`[...document.querySelectorAll("#suggest button")].findIndex((b) => b.classList.contains("active"))`)) === 1, "↓ ↓ highlights the second emoji");
      const second = await p.ev(`document.querySelectorAll("#suggest button")[1].textContent`);
      await p.enter();
      const v = await p.ev("document.getElementById('text').value");
      t.expect(v.endsWith(" cake " + second), `Enter picks the highlighted emoji (got ${JSON.stringify(v)})`);
      await sleep(300);
      const posts = (await t.ctl("/ctl/log")).posts.filter((x) => x.path.endsWith("/send"));
      t.expect(posts.length === 0, `Enter on a highlighted suggestion does not send (got ${JSON.stringify(posts)})`);
    } finally { await p.close(); }
  },

  // A suggested LINE emoji (its text matches the typed word) is added as its
  // text and sent as a LINE emoji span, like one from the picker.
  async suggestline(t) {
    await reset(t);
    const p = await t.launch();
    try {
      await p.ev("localStorage.clear(); selectChat('g1')");
      await p.ev("document.getElementById('text').focus(); 1");
      await p.type("smile");
      let ok = false;
      for (let i = 0; i < 50 && !ok; i++) {
        ok = await p.ev(`!!document.querySelector("#suggest button[title='(smile)'] img")`);
        if (!ok) await sleep(100);
      }
      t.need(ok, "typing \"smile\" offers the LINE emoji (smile)");
      const kinds = await p.ev(`[...document.querySelectorAll("#suggest button")].map((b) => b.querySelector("img") ? "L" : "U").join("")`);
      t.expect(/^U+L+$/.test(kinds), `Unicode emoji come first, then LINE emoji (got ${kinds})`);
      await p.ev(`document.querySelector("#suggest button[title='(smile)']").dispatchEvent(new MouseEvent("mousedown", {bubbles: true, cancelable: true})); 1`);
      t.need((await p.ev("document.getElementById('text').value")) === "smile (smile)", `draft is "smile (smile)" (got ${JSON.stringify(await p.ev("document.getElementById('text').value"))})`);
      t.expect((await p.ev("recentEmoji().map((x) => x.text || x.u).join(' ')")) === "(smile)", "the LINE emoji is in Recently used");
      await p.enter();
      await sleep(500);
      const posts = (await t.ctl("/ctl/log")).posts.filter((x) => x.path.endsWith("/send"));
      const want = JSON.stringify([{start: 6, end: 13, product: "p1", emoji: "001"}]);
      t.expect(posts.length === 1 && posts[0].body.text === "smile (smile)" && JSON.stringify(posts[0].body.emoji) === want,
        `POST /api/chats/g1/send with emoji ${want} (got ${JSON.stringify(posts)})`);
      t.expect(!(await p.ev(visible("suggest"))), "the strip is hidden after sending");
    } finally { await p.close(); }
  },

  // With the strip shown but nothing highlighted, Enter sends as usual.
  async suggestenter(t) {
    await reset(t);
    const p = await t.launch();
    try {
      await p.ev("localStorage.clear(); selectChat('g1')");
      await p.ev("document.getElementById('text').focus(); 1");
      await p.type("so cool");
      t.need(await p.ev(visible("suggest")), "the strip is shown for \"cool\"");
      await p.enter();
      await sleep(500);
      const posts = (await t.ctl("/ctl/log")).posts.filter((x) => x.path.endsWith("/send"));
      t.expect(posts.length === 1 && posts[0].body.text === "so cool", `Enter sends "so cool" (got ${JSON.stringify(posts)})`);
      t.expect(!(await p.ev(visible("suggest"))), "the strip is hidden after sending");
      t.expect((await p.ev("document.getElementById('text').value")) === "", "draft is cleared");
    } finally { await p.close(); }
  },

  // No suggestions inside a mention, in the middle of a word, for one letter,
  // after another chat is opened, or when they are turned off in the emoji panel.
  async suggestnone(t) {
    await reset(t);
    const p = await t.launch();
    try {
      await p.ev("localStorage.clear(); selectChat('g1')");
      const val = (v, caret) => p.ev(`(() => { const t = document.getElementById('text'); t.focus(); t.value = ${JSON.stringify(v)}; t.setSelectionRange(${caret ?? v.length}, ${caret ?? v.length}); t.dispatchEvent(new Event('input')); return 1; })()`);
      await p.ev("document.getElementById('text').focus(); 1");
      await p.type("@An");
      await sleep(300);
      t.expect(!(await p.ev(visible("suggest"))), "no emoji strip while typing the mention \"@An\"");
      t.need(await p.ev(visible("mention-list")), "the mention list is shown instead");
      await p.key("Escape", "Escape", 27);
      await val("lovely day", 4);
      t.expect(!(await p.ev(visible("suggest"))), "no strip with the caret in the middle of a word");
      await val("a");
      t.expect(!(await p.ev(visible("suggest"))), "no strip for a single letter");
      await val("love");
      t.need(await p.ev(visible("suggest")), "the strip is shown for \"love\"");
      await p.ev("selectChat('u2')");
      t.expect(!(await p.ev(visible("suggest"))), "opening another chat hides the strip");
      await p.ev("document.getElementById('emoji-btn').click(); 1");
      t.need(await p.ev("document.getElementById('suggest-on').checked"), "the emoji panel's \"Suggest emoji\" box is on by default");
      await p.ev("document.getElementById('suggest-on').click(); 1");
      t.expect((await p.ev("localStorage.getItem('imql-suggest')")) === "0", "turning it off is remembered");
      await p.key("Escape", "Escape", 27);
      await val("love");
      t.expect(!(await p.ev(visible("suggest"))), "no strip when suggestions are off");
    } finally { await p.close(); }
  },

  // #51: a new message in the open, focused chat is marked read even when
  // the chat is muted (the helper sends notify:false for muted chats).
  async mutedread(t) {
    await reset(t, "mutedline=1");
    const p = await t.launch();
    try {
      await p.ev("document.hasFocus = () => true; 1");
      await p.ev("selectChat('g1')");
      await sleep(600);
      await t.ctl("/ctl/reset");
      await t.ctl("/ctl/push", {...liveMessage("10", "muted live message"), notify: false});
      await sleep(800);
      t.need((await p.ev(TEXT)).includes("muted live message"), "the new message is shown in the open chat");
      const reads = (await t.ctl("/ctl/log")).posts.filter((x) => x.path === "/api/chats/g1/read");
      t.expect(reads.length === 1, `the open muted chat is marked read (got ${reads.length} read POSTs)`);
    } finally { await p.close(); }
  },

  // Control for #51: same, with notify:true (an unmuted chat).
  async unmutedread(t) {
    await reset(t);
    const p = await t.launch();
    try {
      await p.ev("document.hasFocus = () => true; 1");
      await p.ev("selectChat('g1')");
      await sleep(600);
      await t.ctl("/ctl/reset");
      await t.ctl("/ctl/push", {...liveMessage("10", "live message"), notify: true});
      await sleep(800);
      const reads = (await t.ctl("/ctl/log")).posts.filter((x) => x.path === "/api/chats/g1/read");
      t.expect(reads.length === 1, `the open chat is marked read (got ${reads.length} read POSTs)`);
    } finally { await p.close(); }
  },

  // #66: a text selection in a message survives read receipts, reactions,
  // new messages and unsends elsewhere in the chat, and the list updated in
  // place looks the same as one rendered from scratch.
  async keepselection(t) {
    await reset(t);
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1')");
      await sleep(300);
      const sel = `(() => { const w = document.createTreeWalker(document.getElementById("messages"), NodeFilter.SHOW_TEXT);
        let n; while ((n = w.nextNode())) if (n.data.includes("old message 2")) break;
        const r = document.createRange(); r.selectNodeContents(n);
        const s = getSelection(); s.removeAllRanges(); s.addRange(r); return s.toString(); })()`;
      const kept = async (what) => {
        const got = await p.ev("getSelection().toString()");
        t.expect(got.includes("old message 2"), `selection survives ${what} (got ${JSON.stringify(got)})`);
        await p.ev(sel);
      };
      t.need((await p.ev(sel)).includes("old message 2"), "text of a message is selected");
      await t.ctl("/ctl/push", {type: "read", chat: "g1", reads: {u2: T0 + 9000}});
      await sleep(300);
      await kept(`a "read" event`);
      t.expect((await p.ev(`document.querySelector('.m[data-id="2"] .read')?.textContent`)) === "Read 1", "message 2 says Read 1");
      await t.ctl("/ctl/push", {type: "reaction", chat: "g1", id: "1", reactions: [{from: "u2", type: 2}]});
      await sleep(300);
      await kept(`a "reaction" event on another message`);
      t.expect(await p.ev(`!!document.querySelector('.m[data-id="1"] .reacts .react-chip')`), "message 1 shows the reaction");
      await t.ctl("/ctl/push", {type: "message", chat: "g1", message: {id: "4", chat: "g1", from: "u2", sender_name: "Ann", time: T0 + 4000, text: "live four"}});
      await sleep(300);
      await kept("a new message");
      await t.ctl("/ctl/push", {type: "unsend", chat: "g1", id: "1"});
      await sleep(300);
      await kept("unsending another message");
      const text = await p.ev(TEXT);
      t.expect(text.includes("live four") && !text.includes("old message 1"), `the new message is shown, the unsent one gone (got ${JSON.stringify(text.slice(0, 200))})`);
      const same = `(() => { const box = document.getElementById("messages"), a = box.innerHTML; renderMessages(false); return a === box.innerHTML; })()`;
      t.expect(await p.ev(same), "the list updated in place is the same as one rendered from scratch");
      // Unsending 3 makes 4 the first of Ann's run; a message on a later day gets a day heading.
      await t.ctl("/ctl/push", {type: "unsend", chat: "g1", id: "3"});
      await t.ctl("/ctl/push", {type: "message", chat: "g1", message: {id: "5", chat: "g1", from: "me", from_me: true, sender_name: "You", time: T0 + 3 * 86400000, text: "days later"}});
      await sleep(300);
      t.expect(await p.ev(same), "also after an unsend that regroups and a message on a new day");
    } finally { await p.close(); }
  },

  // #69: a message unsent while the event stream was down is gone after the
  // reconnect; a message just sent here (newer than the fetched page) stays.
  async unsendwhiledown(t) {
    await reset(t);
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1')");
      t.need((await p.ev(TEXT)).includes("old message 2"), "message 2 is shown");
      await p.ev("document.getElementById('text').focus(); 1");
      await p.type("just sent");
      await p.enter();
      await sleep(500);
      t.need((await p.ev(TEXT)).includes("just sent"), "the sent message is shown");
      await t.ctl("/ctl/config?hide=2");  // unsent while no stream is connected: no event
      const connects = (await t.ctl("/ctl/log")).sse_connects;
      await t.ctl("/ctl/drop");
      await sleep(2000);
      t.need((await t.ctl("/ctl/log")).sse_connects > connects, "the event stream reconnected");
      t.need((await t.ctl("/ctl/log")).messages >= 2, "the open chat was resynced");
      const ids = await p.ev("messages.map((m) => m.id)");
      t.expect(!ids.includes("2"), `unsent message 2 is gone from the open chat (got ids ${JSON.stringify(ids)})`);
      t.expect(!(await p.ev(TEXT)).includes("old message 2"), "unsent message 2 is not rendered");
      t.expect((await p.ev(TEXT)).includes("just sent"), "the message just sent stays");
    } finally { await p.close(); }
  },

  // #67: Save on a file card checks the file can be had, then lets
  // IMquisitor save it; the page doesn't read the whole file into memory.
  async filesave(t) {
    await reset(t, "file=1");
    const p = await t.launch();
    try {
      await p.ev(`window.__reads = 0; window.__saved = [];
        for (const k of ["blob", "arrayBuffer", "text", "json", "formData"]) {
          const o = Response.prototype[k];
          Response.prototype[k] = function (...a) { if (this.url.includes("/api/media/")) __reads++; return o.apply(this, a); };
        }
        HTMLAnchorElement.prototype.click = function () { const u = new URL(this.href); __saved.push(u.pathname + u.search); }; 1`);
      await p.ev("selectChat('g1')");
      await sleep(300);
      t.need(await p.ev(`!!document.querySelector('.m[data-id="3"] .file-card')`), "message 3 is a file card");
      await p.ev(`document.querySelector('.m[data-id="3"] .file-card').dispatchEvent(new MouseEvent("click", {bubbles: true, cancelable: true})); 1`);
      let state = "";
      for (let i = 0; i < 30 && state !== "Saved"; i++) {
        await sleep(100);
        state = await p.ev(`document.querySelector('.m[data-id="3"] .file-save').textContent`);
      }
      t.expect(state === "Saved", `the card says Saved (got ${JSON.stringify(state)})`);
      t.expect(JSON.stringify(await p.ev("__saved")) === JSON.stringify(["/api/media/3?save=big.zip"]), `IMquisitor is asked to save /api/media/3?save=big.zip once (got ${JSON.stringify(await p.ev("__saved"))})`);
      t.expect((await p.ev("__reads")) === 0, `the page doesn't read the file into memory (got ${await p.ev("__reads")} body reads)`);
    } finally { await p.close(); }
  },

  // Control: a live message in the open, loaded chat is shown.
  async livemessage(t) {
    await reset(t);
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1')");
      await t.ctl("/ctl/push", liveMessage("4", "NEW live message"));
      await sleep(500);
      t.expect((await p.ev(TEXT)).includes("NEW live message"), "the live message is shown");
      t.expect((await p.ev(TEXT)).includes("old message 3"), "the history stays");
    } finally { await p.close(); }
  },

  // #12: a message that arrives while the chat is first loading stays.
  async loadrace(t) {
    await reset(t, "msgdelay=1200&nmsgs=1");
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1'); 1");
      await sleep(250);
      await t.ctl("/ctl/push", liveMessage("2", "NEW live message"));
      await sleep(300);
      t.need((await p.ev(TEXT)).includes("NEW live message"), "the live message is shown while the chat loads");
      await sleep(1700);
      const ids = await p.ev("messages.map((m) => m.id)");
      // (The page may also have loaded older history, 9000.., by now.)
      t.expect(JSON.stringify(ids.slice(-2)) === JSON.stringify(["1", "2"]), `messages end with [1, 2] after the load (got ${JSON.stringify(ids.slice(-5))})`);
      const text = await p.ev(TEXT);
      t.expect(text.includes("old message 1") && text.includes("NEW live message"), `both messages are shown (got ${JSON.stringify(text.slice(0, 120))})`);
    } finally { await p.close(); }
  },

  // LINE sends only the start of a post: the card says so and links to it.
  async postcut(t) {
    await reset(t, "post=1");
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1')");
      await sleep(300);
      const card = await p.ev(`(document.querySelector('.m[data-id="3"] .card') || {}).innerText || ""`);
      t.expect(card.includes("then pu…"), `the cut text ends with … (got ${JSON.stringify(card)})`);
      t.expect(card.includes("rest is in the LINE app"), "the card says the rest is in the LINE app");
      const href = await p.ev(`(document.querySelector('.m[data-id="3"] .card a.c-link') || {}).href || ""`);
      t.expect(href.startsWith("https://line.me/R/group/home/posts/post"), `an "Open in LINE" link (got ${JSON.stringify(href)})`);
    } finally { await p.close(); }
  },

  // A chat whose first load fails after the user has gone on to another chat
  // must not put its error into the chat that is open now.
  async loadfailaway(t) {
    await reset(t, "msgfail=1000&nmsgs=1");
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1'); 1");
      await sleep(200);
      await p.ev("selectChat('u2'); 1");  // loads at once; g1 fails 800 ms later
      await sleep(1500);
      const text = await p.ev(TEXT);
      t.expect(await p.ev("openChat.id") === "u2", "Ann's chat is open");
      t.expect(!text.includes("Could not load"), `no error from the other chat (got ${JSON.stringify(text.slice(0, 120))})`);
      t.expect(text.includes("old message 1"), `Ann's messages are shown (got ${JSON.stringify(text.slice(0, 120))})`);
      // Opening the failed chat again shows its own error.
      await p.ev("selectChat('g1'); 1");
      await sleep(1300);
      t.expect((await p.ev(TEXT)).includes("Could not load messages"), "the failed chat shows its error when opened");
    } finally { await p.close(); }
  },

  // #16: an opening chat says "Loading…", also after a read receipt arrives.
  async loadingread(t) {
    await reset(t, "msgdelay=1200&nmsgs=1");
    let p = await t.launch();
    try {
      await p.ev("selectChat('g1'); 1");
      await sleep(250);
      const text = await p.ev(TEXT);
      t.expect(text.includes("Loading…") && !text.includes("No recent messages"), `"Loading…" while /messages is slow (got ${JSON.stringify(text.slice(0, 80))})`);
    } finally { await p.close(); }

    await reset(t, "msgdelay=1500&readsdelay=3000&nmsgs=1");
    p = await t.launch();
    try {
      await p.ev("selectChat('g1'); 1");
      await sleep(200);
      t.need((await p.ev(TEXT)).includes("Loading…"), `"Loading…" right after opening`);
      await t.ctl("/ctl/push", {type: "read", chat: "g1", reads: {u2: T0}});
      await sleep(200);
      const text = await p.ev(TEXT);
      t.expect(text.includes("Loading…") && !text.includes("No recent messages"), `"Loading…" after a read event during the load (got ${JSON.stringify(text.slice(0, 80))})`);
      await sleep(1500);
      t.expect((await p.ev(TEXT)).includes("old message 1"), "the history is shown once loaded");
    } finally { await p.close(); }
  },

  // #13: an event-stream reconnect keeps the reply target, picked mentions,
  // loaded older history and scroll position.
  async reconnect(t) {
    await reset(t, "nmsgs=40");
    const p = await t.launch();
    try {
      await p.ev("selectChat('g1')");
      await p.ev("loadOlder()");
      await p.ev(`document.querySelector('.m[data-id="5"] .reply-btn').click(); 1`);
      await p.ev("document.getElementById('text').focus(); 1");
      await p.type("@An");
      await sleep(300);
      t.need(await p.ev(visible("mention-list")), "mention list opens on @An");
      await p.enter();
      await p.type("are you there");
      await p.ev("document.getElementById('messages').scrollTop = 400; 1");
      await sleep(200);
      const snap = `({draft: document.getElementById('text').value, reply: replyTarget && replyTarget.id, replyBar: ${visible("reply-bar")}, mentions: pendingMentions.length, n: messages.length, scrollTop: document.getElementById('messages').scrollTop})`;
      const before = await p.ev(snap);
      t.need(before.reply === "5" && before.replyBar && before.mentions === 1 && before.n === 70 && before.draft === "@Ann are you there", `set up: ${JSON.stringify(before)}`);
      const connects = (await t.ctl("/ctl/log")).sse_connects;
      await t.ctl("/ctl/drop");
      await sleep(2000);
      t.need((await t.ctl("/ctl/log")).sse_connects > connects, "the event stream reconnected");
      const after = await p.ev(snap);
      t.expect(after.draft === before.draft, `draft kept (got ${JSON.stringify(after.draft)})`);
      t.expect(after.reply === "5" && after.replyBar, `reply target kept (got ${after.reply}, bar ${after.replyBar})`);
      t.expect(after.mentions === 1, `picked mention kept (got ${after.mentions})`);
      t.expect(after.n === 70, `older history kept (got ${after.n} messages, want 70)`);
      t.expect(Math.abs(after.scrollTop - before.scrollTop) <= 5, `scroll position kept (got ${after.scrollTop}, want ${before.scrollTop})`);
      await p.ev("document.getElementById('text').focus(); 1");
      await p.enter();
      await sleep(500);
      const posts = (await t.ctl("/ctl/log")).posts.filter((x) => x.path === "/api/chats/g1/send");
      const b = posts[0]?.body || {};
      t.expect(posts.length === 1 && b.reply_to === "5" && Array.isArray(b.mentions) && b.mentions.length === 1,
        `sent as a reply to 5 with the mention (got ${JSON.stringify(posts.map((x) => x.body))})`);
    } finally { await p.close(); }
  },

  // #14: the Log out button clears the open chat and per-account caches.
  async logout(t) {
    await reset(t);
    const p = await t.launch();
    try {
      await p.ev("toggleStickers(true); 1");
      await sleep(300);
      await p.ev("toggleStickers(false); 1");
      await p.ev("selectChat('g1')");
      await p.ev("window.confirm = () => true; document.getElementById('logout').click(); 1");
      await sleep(500);
      t.need(await p.ev(visible("login")), "login screen shown after Log out");
      await t.ctl("/ctl/config?account=B");
      await t.ctl("/ctl/state?logged_in=1");
      await t.ctl("/ctl/push", {type: "status"});
      await sleep(800);
      await expectCleanAfterRelogin(t, p);
    } finally { await p.close(); }
  },

  // #14: a logout from another device clears the open chat too, so the
  // composer can't send to it under the next account.
  async remotelogout(t) {
    await reset(t);
    const p = await t.launch();
    try {
      await p.ev("toggleStickers(true); 1");
      await sleep(300);
      await p.ev("toggleStickers(false); 1");
      await p.ev("selectChat('g1')");
      await t.ctl("/ctl/state?logged_in=0");
      await t.ctl("/ctl/push", {type: "status"});
      await sleep(500);
      t.need(await p.ev(visible("login")), "login screen shown after the remote logout");
      await t.ctl("/ctl/config?account=B");
      await t.ctl("/ctl/state?logged_in=1");
      await t.ctl("/ctl/push", {type: "status"});
      await sleep(800);
      await expectCleanAfterRelogin(t, p);
    } finally { await p.close(); }
  },

  // #15: each link preview is fetched once, also with more than 300 links.
  async previews(t) {
    for (const n of [301, 400]) {
      await reset(t, `nmsgs=${n}&links=1`);
      const p = await t.launch();
      try {
        await p.ev("window.__pf = 0; const __of = window.fetch; window.fetch = (u, ...a) => { if (String(u).startsWith('/api/preview')) __pf++; return __of(u, ...a); }; 1");
        await p.ev("selectChat('g1')");
        await waitPreviews(p, n);
        t.need((await p.ev("document.querySelectorAll('.link-preview').length")) >= n, `n=${n}: all previews rendered`);
        const first = await p.ev("__pf");
        t.expect(first === n, `n=${n}: ${n} preview fetches for the first render (got ${first})`);
        const per = [];
        for (let i = 0; i < 3; i++) {
          await p.ev("__pf = 0; 1");
          await t.ctl("/ctl/push", {type: "read", chat: "g1", reads: {u2: T0 + i}});
          await sleep(300);
          await waitPreviews(p, n);
          per.push(await p.ev("__pf"));
        }
        t.expect(per.every((x) => x === 0), `n=${n}: no preview fetches when a read receipt re-renders the chat (got ${JSON.stringify(per)})`);
      } finally { await p.close(); }
    }
  },
};
