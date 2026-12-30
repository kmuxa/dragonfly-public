// The Files page: what is syncing, from where to where, when the next sync is,
// and the buttons to control it. Everything comes from the gateway's
// /api/files/ routes, which never contact a provider just to show the page.
// Kept short on purpose: an icon and a few words, with the details one click away.
(() => {
  if (location.pathname.replace(/\/$/, "") !== "/storage") return;
  let root, state = null, error = "", timer = 0, loading = false, flash = null, busy = false;
  const parts = new Map(); // each card, and what it last showed
  const filter = { kind: "", entries: null, open: {} };
  let tab = "activity", opened = ""; // the tab, and which part of the plan is unfolded
  let trash = null, picked = new Set();

  // ── small helpers ────────────────────────────────────────────────
  function h(tag, attributes = {}, ...children) {
    const node = document.createElement(tag);
    for (const [key, value] of Object.entries(attributes)) {
      if (value === undefined || value === null || value === false) continue;
      if (key.startsWith("on")) node.addEventListener(key.slice(2), value);
      else if (key === "class") node.className = value;
      else node.setAttribute(key, value === true ? "" : value);
    }
    node.append(...children.flat(4).filter((child) => child !== null && child !== undefined && child !== false && child !== ""));
    return node;
  }
  const size = (bytes) => {
    let n = Number(bytes) || 0, unit = 0;
    while (n >= 1024 && unit < 4) { n /= 1024; unit++; }
    return `${unit < 2 || n >= 100 ? Math.round(n) : n.toFixed(1)} ${["B", "KB", "MB", "GB", "TB"][unit]}`;
  };
  const files = (n) => `${Number(n || 0).toLocaleString()} file${n === 1 ? "" : "s"}`;
  const clock = (date) => date.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
  function at(value) {
    const date = new Date(value);
    if (!value || Number.isNaN(date.getTime())) return "";
    const day = (d) => new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime();
    const days = Math.round((day(date) - day(new Date())) / 86_400_000);
    const name = { 0: "today", 1: "tomorrow", [-1]: "yesterday" }[days]
      || date.toLocaleDateString([], Math.abs(days) < 7 ? { weekday: "short" } : { day: "numeric", month: "short" });
    return `${name} ${clock(date)}`;
  }
  function span(ms) {
    const minutes = Math.round(Math.abs(ms) / 60_000);
    if (minutes < 1) return "a moment";
    if (minutes < 60) return `${minutes} min`;
    if (minutes < 48 * 60) return `${Math.round(minutes / 60)} h`;
    return `${Math.round(minutes / 1440)} days`;
  }
  const time = (value) => value ? h("time", { datetime: value, title: new Date(value).toLocaleString() }, at(value)) : "never";
  const base = (path) => path.split("/").pop();
  const folder = (path) => path.split("/").slice(0, -1).join("/");
  const inManager = (path) => `/files/${path.split("/").filter(Boolean).map(encodeURIComponent).join("/")}`;
  const SVG = "http://www.w3.org/2000/svg";
  function icon(name, kind = "") {
    const svg = document.createElementNS(SVG, "svg"), use = document.createElementNS(SVG, "use");
    svg.setAttribute("class", `df-icon ${kind}`);
    svg.setAttribute("aria-hidden", "true");
    use.setAttribute("href", `/assets/files-icons.svg?v=20261230-1#${name}`);
    svg.append(use);
    return svg;
  }
  const tile = (name, kind = "") => h("span", { class: `df-tile ${kind}` }, icon(name));
  const kindsOfFile = [["image", /\.(jpe?g|png|gif|webp|heic|avif|svg|bmp|dng)$/i], ["film", /\.(mp4|mov|mkv|webm|avi|3gp|m4v)$/i], ["music", /\.(mp3|m4a|ogg|opus|wav|flac|aac)$/i],
    ["file-text", /\.(pdf|docx?|odt|txt|md|rtf|xlsx?|ods|csv|pptx?|odp|html?)$/i], ["file-archive", /\.(zip|tar|gz|7z|rar|xz)$/i]];
  const fileIcon = (name) => icon(kindsOfFile.find(([, looks]) => looks.test(name))?.[0] || "file");
  const marks = { drive: "at-drive", mega: "at-mega", dropbox: "at-dropbox", onedrive: "at-onedrive", box: "at-box", filen: "at-filen" };
  const mark = (type) => icon(marks[type] || "cloud");
  const bar = (percent, label, kind = "") => h("span", { class: `df-meter ${kind}`, role: "progressbar", "aria-label": label, "aria-valuemin": 0, "aria-valuemax": 100, "aria-valuenow": Math.round(percent) },
    h("span", { style: `width: ${Math.max(0, Math.min(100, percent))}%` }));
  const button = (label, does, body, kind = "", glyph = "") => h("button", { type: "button", class: `df-btn ${kind}`, onclick: (event) => act(does, body, event.currentTarget) }, glyph && icon(glyph), label);
  // "run ./install.sh --files" with the command set apart.
  const upper = (text) => String(text || "").replace(/^./, (c) => c.toUpperCase());
  const words = (text) => String(text || "").split(/(\.\/install\.sh(?: --[a-z-]+)?)/).map((part, i) => i % 2 ? h("code", {}, part) : part);

  async function api(name, body) {
    const response = await fetch(`/api/files/${name}`, {
      method: body === undefined ? "GET" : "POST", credentials: "same-origin",
      headers: body === undefined ? {} : { "Content-Type": "application/json" },
      body: body === undefined ? undefined : JSON.stringify(body),
      signal: AbortSignal.timeout(name === "trash" ? 120_000 : 20_000),
    });
    const kind = response.headers.get("Content-Type") || "";
    if (response.redirected || !kind.includes("json")) throw new Error("Sign in to the dashboard again (reload this page)");
    const reply = await response.json();
    if (!response.ok) throw new Error(reply.message || "That didn't work");
    return reply;
  }

  let forget = 0;
  async function act(does, body = {}, from) {
    if (busy) return;
    busy = true;
    from?.setAttribute("aria-busy", "true");
    from?.closest("details.df-menu")?.removeAttribute("open");
    try {
      flash = { ok: true, text: (await api(does, body)).message };
      if (does === "restore") { picked = new Set(); trash = null; }
    } catch (problem) {
      flash = { ok: false, text: problem.message };
    } finally {
      busy = false;
      from?.removeAttribute("aria-busy");
      filter.entries = null;
      clearTimeout(forget);
      if (flash.ok) forget = setTimeout(() => { flash = null; render(); }, 8_000);
      await load(true);
    }
  }

  // ── keeping it current ───────────────────────────────────────────
  async function load(force = false) {
    if (loading && !force) return;
    loading = true;
    clearTimeout(timer);
    try {
      const before = state;
      state = await api("state");
      error = "";
      // Something finished: the activity list has news.
      if (before && (before.running !== state.running || before.status?.mirror?.lastRun !== state.status?.mirror?.lastRun)) {
        filter.entries = null;
        trash = trash && !state.running ? null : trash;
      }
      if (!filter.entries) filter.entries = (await api(`activity?limit=40${filter.kind ? `&kind=${filter.kind}` : ""}`)).entries;
    } catch (problem) {
      error = problem.name === "TimeoutError" ? "No answer yet; trying again" : problem.message;
    } finally {
      loading = false;
      if (tab === "trash" && !trash && state && !state.running && !state.starting && !error) showTrash();
      render();
      schedule();
    }
  }
  function schedule() {
    clearTimeout(timer);
    if (document.hidden) return;
    timer = setTimeout(load, state?.running || state?.starting ? 2_000 : 15_000);
  }

  // Replace a card only when what it shows has changed, so an open list, the
  // keyboard focus and a text selection stay as they are.
  function card(name, data, build) {
    const key = JSON.stringify(data);
    const known = parts.get(name);
    if (known?.key === key) return;
    const built = build();
    if (known) {
      const open = [...known.node.querySelectorAll("details[open][data-keep]")].map((d) => d.dataset.keep);
      const focus = known.node.contains(document.activeElement) ? document.activeElement.textContent : null;
      open.forEach((k) => built.querySelector(`details[data-keep="${k}"]`)?.setAttribute("open", ""));
      known.node.replaceWith(built);
      if (focus) [...built.querySelectorAll("button, summary, a")].find((b) => b.textContent === focus)?.focus({ preventScroll: true });
    } else slots[name].replaceWith(built);
    parts.set(name, { key, node: built });
  }

  // ── the cards ────────────────────────────────────────────────────
  const steps = { starting: "Getting ready", checking: "Comparing both sides", moving: "Moving", copying: "Copying", confirming: "Making sure they arrived", removing: "Moving to the trash", restoring: "Taking out of the trash" };
  const deeds = { copy: ["arrow-up-from-line", "Copied"], adopt: ["arrow-down-to-line", "Brought in"], move: ["move", "Moved"], trash: ["trash-2", "To trash"], restore: ["rotate-ccw", "Restored"], sort: ["inbox", "Sorted"] };
  const route = (from, to) => h("span", { class: "df-route" }, from || "?", from && to && from !== to ? [icon("arrow-right"), h("span", { class: "df-sr" }, " to "), to] : "");
  const asking = () => state.needs.some((n) => n.actions?.some((a) => a.do === "decide"));
  const until = (value) => at(value).replace(/^today /, "");
  const fact = (glyph, label, ...value) => h("span", { class: "df-fact" }, icon(glyph), h("span", { class: "color-subdue" }, label), h("strong", {}, value));

  function pauseMenu() {
    const hour = String(state.nightlyHour).padStart(2, "0");
    return h("details", { class: "df-menu", "data-keep": "pause" }, h("summary", { class: "df-btn" }, icon("pause"), "Pause", icon("chevron-down")),
      h("div", { class: "df-menu-list" },
        button("For 1 hour", "pause", { for: "1h" }), button(`Until tonight's sync, ${hour}:00`, "pause", { for: "tonight" }),
        button("Until tomorrow, 08:00", "pause", { for: "tomorrow" }), button("Until I resume", "pause", {})));
  }

  // The one thing to see first: is it fine, and what can I do?
  function hero(kind, glyph, title, text, actions) {
    return h("section", { class: `df-card df-now df-is-${kind}`, "aria-label": "Syncing" }, h("div", { class: "df-hero" },
      h("span", { class: `df-disc ${kind === "busy" ? "df-spin" : ""}` }, icon(glyph)),
      h("div", { class: "df-hero-text" }, h("h2", {}, title), text && h("p", {}, text)),
      h("div", { class: "df-ct-actions" }, actions)));
  }

  function nowCard() {
    const { run, running, starting, hold, status, next } = state;
    if (running) return busyCard(run);
    const mirror = status.mirror || {}, plan = state.plan;
    const waiting = state.changedSincePlan || ["copies", "moves", "adopt", "trash"].some((k) => plan[k]?.count);
    const empty = plan.at && !plan.libraryFiles && !waiting && !mirror.adopted && !mirror.copied && !asking();
    const start = button("Sync now", "sync", {}, "df-btn-main", "refresh-cw");
    const go = [start, pauseMenu()];
    let node;
    if (starting) node = hero("busy", "refresh-cw", "Starting…", "", []);
    else if (hold) node = hero("paused", "pause", hold.until ? `Paused until ${until(hold.until)}` : "Paused", "Rearrange your files freely. Nothing syncs until you resume.", [button("Resume", "resume", {}, "df-btn-main", "play")]);
    else if (state.protected) node = hero("bad", "triangle-alert", "Paused to protect your accounts", "See what it needs from you below.", []);
    else if (empty) node = hero("idle", "folder-input", "Your library is empty", "Move files into Library to get a second copy of them.", [h("a", { class: "df-btn df-btn-main", href: "/files/", target: "_blank", rel: "noreferrer" }, icon("folder-open"), "Add files"), pauseMenu()]);
    else if (!mirror.lastRun) node = hero("idle", "clock", "Not synced yet", "", go);
    else if (!mirror.ok && !mirror.halted) node = hero("bad", "triangle-alert", "The last sync didn't finish", words(mirror.message), go);
    else if (mirror.halted) node = hero("paused", "clock", "Stopped partway", "Finished files stay. The rest goes next time.", go);
    else if (asking()) node = hero("paused", "circle-help", "Waiting for your answer", "", go);
    else if (waiting) node = hero("idle", "clock", "Changes to sync", "", go);
    else node = hero("ok", "check", "Up to date", "", go);
    const did = [["copied", "copied"], ["moved", "moved"], ["adopted", "brought in"], ["deleted", "to trash"]].filter(([k]) => mirror[k]).map(([k, w]) => `${mirror[k].toLocaleString()} ${w}`);
    const facts = [];
    if (!hold && !starting && next.at) facts.push(fact("calendar-clock", "Next", new Date(next.at) - Date.now() < 60_000 ? "in a moment" : time(next.at), h("span", { class: "color-subdue" }, ` ${next.why.replace(/^the /, "")}`)));
    if (mirror.lastRun) facts.push(fact("history", "Last", time(mirror.lastRun), h("span", { class: "color-subdue" }, ` ${did.join(", ") || "nothing to do"}`)));
    const planned = parted.filter(([k]) => plan[k]?.count);
    const check = !starting && !state.protected && h("span", { class: "df-check" }, plan.at ? h("span", { class: "size-h6 color-subdue" }, state.changedSincePlan ? "changed since " : "checked ", time(plan.at)) : "", button("Check for changes", "check", {}, "df-btn-quiet", "eye"));
    if (facts.length || check) node.append(h("div", { class: "df-facts" }, facts, check));
    const trouble = [run.mode === "restore" && run.state !== "done" && run.message ? `Restore: ${run.message}` : "", run.mode === "check" && run.state === "failed" ? `Check: ${run.message}` : ""].filter(Boolean);
    if (trouble.length) node.append(h("p", { class: "color-negative" }, words(trouble.join(" · "))));
    if (planned.length) node.append(planPart(planned));
    return node;
  }

  function busyCard(run) {
    const total = run.totalFiles, percent = run.totalBytes ? run.bytes / run.totalBytes * 100 : total ? run.files / total * 100 : 0;
    const title = run.mode === "check" ? "Checking for changes" : run.mode === "restore" ? "Restoring" : run.pausing ? "Pausing…" : "Syncing";
    const node = hero("busy", "refresh-cw", title, run.pausing ? "Finishing the files in progress" : [steps[run.step] || run.step, !total && run.detail ? ` · ${run.detail}` : ""],
      [run.mode === "sync" && !run.pausing && pauseMenu(), button("Stop", "stop", {}, "df-btn-stop", "square")]);
    if (total) node.append(h("div", { class: "df-progress" }, bar(percent, "Progress of this sync"), h("strong", {}, `${Math.floor(percent)}%`)));
    const facts = [total ? fact("file", "Files", `${run.files.toLocaleString()} of ${total.toLocaleString()}`) : "", run.totalBytes ? fact("hard-drive", "Size", `${size(run.bytes)} of ${size(run.totalBytes)}`) : "",
      run.speed ? fact("gauge", "Speed", `${size(run.speed)}/s`) : "", run.eta ? fact("hourglass", "Left", `about ${span(run.eta * 1000)}`) : ""].filter(Boolean);
    if (facts.length) node.append(h("div", { class: "df-facts" }, facts));
    if (run.active.length || run.recent.length) node.append(h("ul", { class: "df-transfers list" },
      run.active.map((f) => h("li", {}, fileIcon(f.path), h("span", { class: "color-highlight df-file", title: f.path }, base(f.path)), route(f.from, f.to), bar(f.percent, f.path), h("span", { class: "df-num" }, `${f.percent}%`))),
      [...run.recent].reverse().slice(0, 5).map((f) => h("li", { class: "color-subdue" }, icon(f.error ? "triangle-alert" : "circle-check", f.error ? "df-bad" : "df-good"), h("span", { class: "df-file", title: f.path }, base(f.path)), route(f.from, f.to), h("span", { class: f.error ? "color-negative" : "df-deed" }, f.error || deeds[f.do]?.[1] || f.do), h("span", { class: "df-num" }, size(f.size))))));
    return node;
  }

  const fileList = (items) => h("ul", { class: "df-list list" }, items.map((i) => typeof i === "string" ? h("li", {}, fileIcon(i), h("span", { class: "df-path" }, i))
    : h("li", {}, fileIcon(i.newPath || i.path), h("span", { class: "df-path" }, i.old || i.newPath ? [i.old || i.path, icon("arrow-right"), i.newPath || i.path] : i.path, i.error ? h("span", { class: "color-negative" }, ` ${i.error}`) : ""), i.do === "sort" || !(i.from || i.to || i.account) ? "" : route(i.from || i.account, i.to))));

  // What a sync would do, as a row of counts; one opens to show its files.
  const parted = [["copies", "arrow-up-from-line", "to copy"], ["moves", "move", "to move"], ["adopt", "arrow-down-to-line", "to bring in"], ["trash", "trash-2", "to trash"], ["nofit", "hard-drive", "without room"], ["bad", "triangle-alert", "skipped after an error"]];
  function planPart(rows) {
    const { plan } = state;
    const chips = rows.map(([k, glyph, text]) => h("button", { type: "button", class: `df-chip ${["nofit", "bad"].includes(k) ? "df-chip-warn" : ""}`, "aria-expanded": String(opened === k), onclick: () => { opened = opened === k ? "" : k; render(); } },
      icon(glyph), h("strong", {}, plan[k].count.toLocaleString()), text, plan[k].bytes && k !== "moves" ? h("span", { class: "color-subdue" }, size(plan[k].bytes)) : "", icon("chevron-down")));
    const shown = rows.find(([k]) => k === opened);
    return h("div", { class: "df-plan" }, h("div", { class: "df-chips" }, chips),
      shown ? fileList(plan[opened].sample) : "", shown && plan[opened].count > plan[opened].sample.length ? h("p", { class: "size-h6 color-subdue" }, `The first ${plan[opened].sample.length}.`) : "");
  }

  function needsCard() {
    if (!state.needs.length) return h("div", { hidden: true });
    return h("section", { class: "df-card df-attention", "aria-label": "Needs you" }, h("h2", {}, icon("triangle-alert"), "Needs you", h("span", { class: "df-count" }, String(state.needs.length))),
      h("ul", { class: "df-needs list" }, state.needs.map((n, i) => {
        const answers = n.actions?.some((a) => a.do === "decide");
        const details = [h("p", {}, words(`${upper(n.text)}${/[.!?]$/.test(n.text) ? "" : "."}`)), n.step && h("p", {}, words(upper(n.step))), n.sample?.length ? fileList(n.sample) : ""];
        return h("li", {}, n.account ? tile(marks[n.type] || "cloud") : tile(answers ? "circle-help" : "shield-check"),
          h("div", { class: "df-need" }, h("p", { class: "color-highlight" }, n.account && h("strong", {}, n.account), n.title), h("details", { "data-keep": `need-${n.account || i}` }, h("summary", {}, answers ? "See which files" : "What to do"), details)),
          n.actions?.length ? h("div", { class: "df-ct-actions" }, n.actions.map((a) => button(a.label, a.do, a.body, a.danger ? "df-btn-stop" : ""))) : "");
      })));
  }

  function flowCard() {
    const list = state.status.accounts?.list || [], phone = state.status.phone || {};
    const label = { full: "Full", nospace: "No storage", signin: "Sign in again", paused: "Paused", held: "Not used", down: "No answer" };
    const head = (glyph, title, note, big, unit) => h("div", { class: "df-side-head" }, tile(glyph), h("div", {}, h("h3", {}, title), h("p", { class: "size-h6 color-subdue" }, note)), big ? h("p", { class: "df-big" }, h("strong", {}, big), h("span", { class: "size-h6 color-subdue" }, unit)) : "");
    const side = (group, glyph, title, note) => {
      const rows = list.filter((a) => a.group === group);
      const known = rows.filter((a) => a.total && ["ok", "full"].includes(a.state));
      if (!rows.length) return "";
      return h("div", { class: `df-side df-at-${group}` }, head(glyph, title, note, known.length ? size(known.reduce((n, a) => n + (a.free || 0), 0)) : "", "free"),
        h("ul", { class: "list" }, rows.map((a) => {
          const good = ["ok", "full"].includes(a.state);
          return h("li", { class: "df-account" }, mark(a.type), h("span", { class: "df-file color-highlight" }, a.name),
            label[a.state] ? h("span", { class: `df-tag ${good || a.state === "held" || a.state === "nospace" ? "" : "df-tag-warn"}` }, label[a.state]) : a.total ? h("span", { class: "size-h6 color-subdue" }, `${size(a.free)} free`) : "",
            good && a.total ? bar(a.used / a.total * 100, `${a.name}: ${size(a.used)} of ${size(a.total)} used`, a.used / a.total > 0.9 ? "df-meter-warn" : "") : "");
        })));
    };
    const link = (href, text) => h("a", { href, target: "_blank", rel: "noreferrer" }, text);
    const device = phone.updatedAt
      ? [head("smartphone", phone.device || "Phone", "Camera and Keep"), h("ul", { class: "df-phone list" }, h("li", {}, icon("history"), "Last backup ", time(phone.updatedAt)), h("li", {}, icon("arrow-up-from-line"), `${phone.uploaded || 0} uploaded`),
        phone.deleteOn === false ? h("li", {}, icon("smartphone"), "Everything stays on the phone") : h("li", {}, icon("trash-2"), `${phone.waitingToDelete || 0} on the phone, removed after ${phone.keepDays || 30} days`),
        phone.staying && phone.deleteOn !== false ? h("li", {}, icon("smartphone"), `${phone.staying.toLocaleString()} in "On my phone", never removed`) : ""), phone.error ? h("p", { class: "color-negative size-h6" }, phone.error) : ""]
      : [head("smartphone", "Phone", "Not set up yet"), h("details", { "data-keep": "phone" }, h("summary", {}, "Set it up"), h("ol", {},
        h("li", {}, "Install ", link("https://f-droid.org/packages/com.termux/", "Termux"), " and ", link("https://f-droid.org/packages/com.termux.api/", "Termux:API"), " from F-Droid (not Google Play)."),
        h("li", {}, "On the server: ", words("./install.sh --files-phone")), h("li", {}, "Do what it prints, on the phone.")))];
    const join = (glyph) => h("span", { class: "df-arrow" }, icon(glyph));
    return h("section", { class: "df-card df-flow", "aria-label": "Where your files are" }, h("div", { class: "df-side df-at-phone" }, device), join("arrow-right"), side("library", "library", "Library", "What you arrange"),
      join("arrow-left-right"), side("mirror", "copy", "Mirror", "The second copy"), side("browse", "eye", "Browse only", "Never synced"));
  }

  // ── activity, schedule, trash and help share one card ────────────
  const kinds = [["", "Everything"], ["sync", "Syncs"], ["you", "Your changes"], ["phone", "Phone"], ["telegram", "Telegram"], ["inbox", "Inbox"], ["pause", "Pauses"]];
  const does = { upload: ["upload", "Uploaded"], mkdir: ["folder-plus", "New folder"], rename: ["pencil", "Renamed"], move: ["move", "Moved"], copy: ["copy", "Copied"], remove: ["trash-2", "Deleted"] };
  const place = (path) => (path || "/").replace(/^\//, "") || "/";
  // An entry as [icon, title, details]. Older entries have only their sentence.
  function telling(e) {
    if (e.kind === "you" && does[e.action]) {
      const [glyph, word] = does[e.action];
      const what = e.names?.length === 1 && e.count === 1 ? e.names[0] : `${e.count || 0} items`;
      const where = e.action === "rename" ? [icon("arrow-right"), e.newName || "new names", e.from ? ` in ${place(e.from)}` : ""] : e.from && e.to ? [place(e.from), icon("arrow-right"), place(e.to)] : place(e.to || e.from);
      return [glyph, `${word} ${what}`, where];
    }
    if (e.kind === "sync") {
      const title = { finished: "Synced", paused: "Sync paused", stopped: "Sync stopped", failed: "Sync failed" }[e.ended];
      const rest = e.text.split(": ").slice(1).join(": ");
      return [e.ok === false ? "triangle-alert" : "refresh-cw", title ? (e.mode === "restore" ? title.replace("Synced", "Restored").replace("Sync", "Restore") : title) : e.text.split(": ")[0], rest];
    }
    if (e.kind === "pause") return [e.text.startsWith("Paused") ? "pause" : "play", e.text, ""];
    const [first, ...rest] = e.text.split(": ");
    return [{ telegram: "send", inbox: "inbox", phone: "smartphone", you: "circle-help" }[e.kind] || "file", rest.length ? first : e.text, rest.join(": ")];
  }
  function activityTab() {
    const more = async (id) => {
      try { filter.open[id] = (await api(`activity?id=${id}`)).entries[0]?.files || []; } catch { filter.open[id] = []; }
      render();
    };
    const pick = h("select", { "aria-label": "Show", onchange: (event) => { filter.kind = event.target.value; filter.entries = null; load(true); } }, kinds.map(([kind, text]) => h("option", { value: kind, selected: filter.kind === kind }, text)));
    if (!filter.entries) return [pick, h("p", { class: "color-subdue" }, "Loading…")];
    if (!filter.entries.length) return [pick, h("p", { class: "df-empty" }, icon("history"), "Nothing here yet")];
    let day = "";
    return [pick, h("ul", { class: "df-activity list" }, filter.entries.map((e) => {
      const date = new Date(e.at), on = at(e.at).replace(/ \S+( [AP]M)?$/i, ""), first = on !== day;
      day = on;
      const [glyph, title, details] = telling(e), list = filter.open[e.id] || e.files || [];
      return [first ? h("li", { class: "df-day" }, on) : "", h("li", {}, tile(glyph, e.ok === false ? "df-tile-bad" : ""),
        h("div", {}, h("p", { class: "color-highlight" }, title), details.length || (e.by && !["schedule", "you", "phone"].includes(e.by)) ? h("p", { class: "size-h6 color-subdue" }, details, e.by && !["schedule", "you", "phone"].includes(e.by) && e.kind !== "telegram" ? ` ${details.length ? "· " : ""}from ${e.by}` : "") : "",
          list.length ? h("details", { "data-keep": `act-${e.id}` }, h("summary", {}, files(e.fileCount)), fileList(list), e.fileCount > list.length && !filter.open[e.id] ? h("button", { type: "button", class: "df-ct-link", onclick: () => more(e.id) }, `Show all ${e.fileCount}`) : "") : ""),
        h("time", { class: "size-h6 color-subdue", datetime: e.at, title: date.toLocaleString() }, clock(date)))];
    }))];
  }

  const jobs = { sync: "refresh-cw", inbox: "inbox", phone: "smartphone", space: "hard-drive", health: "stethoscope", search: "text-search" };
  function scheduleTab() {
    return h("ul", { class: "df-schedule list" }, state.schedule.map((s) => h("li", {}, tile(jobs[s.id] || "clock"), h("div", {}, h("p", { class: "color-highlight" }, s.name), h("p", { class: "size-h6 color-subdue" }, upper(s.rule))),
      h("p", { class: "df-when" }, h("span", { class: "size-h6 color-subdue" }, "Last"), time(s.last)),
      h("p", { class: "df-when" }, h("span", { class: "size-h6 color-subdue" }, "Next"), s.next ? (new Date(s.next) - Date.now() < 60_000 ? "in a moment" : time(s.next)) : s.why || (s.id === "search" && state.search?.state !== "building" ? h("button", { type: "button", class: "df-ct-link", onclick: (event) => act("index", {}, event.currentTarget) }, "Rebuild now") : "when needed")))));
  }

  async function showTrash() {
    trash = "loading"; render();
    try { trash = await api("trash"); } catch (problem) { trash = { error: problem.message, files: [] }; }
    render();
  }
  function trashTab() {
    if (!trash || trash === "loading") return h("p", { class: "df-empty" }, icon("refresh-cw", "df-turn"), "Looking in each mirror account…");
    if (trash.error) return [h("p", { class: "color-negative" }, trash.error), h("button", { type: "button", class: "df-btn", onclick: showTrash }, icon("rotate-ccw"), "Try again")];
    if (!trash.files.length) return h("p", { class: "df-empty" }, icon("trash-2"), "The trash is empty");
    const id = (f) => `${f.account}:${f.path}`;
    const label = () => picked.size ? `Restore ${files(picked.size)}` : "Restore";
    const text = h("span", {}, label());
    const restore = h("button", { type: "button", class: "df-btn df-btn-main", disabled: !picked.size, onclick: (event) => act("restore", { files: trash.files.filter((f) => picked.has(id(f))).map(({ account, path, size: bytes }) => ({ account, path, size: bytes })) }, event.currentTarget) }, icon("rotate-ccw"), text);
    const toggle = (f, on) => { on ? picked.add(id(f)) : picked.delete(id(f)); restore.disabled = !picked.size; text.textContent = label(); };
    return [h("div", { class: "df-ct-actions" }, restore, h("span", { class: "size-h6 color-subdue" }, `Kept for ${state.trashDays} days`, trash.total > trash.files.length ? ` · the latest ${trash.files.length} of ${trash.total}` : "")),
      h("ul", { class: "df-list df-trash list" }, trash.files.map((f) => {
        const box = h("input", { type: "checkbox", onchange: (event) => toggle(f, event.target.checked) });
        box.checked = picked.has(id(f));
        return h("li", {}, h("label", {}, box, fileIcon(f.name), h("span", { class: "color-highlight df-path" }, f.name), h("span", { class: "size-h6 color-subdue" }, `${size(f.size)} · ${f.daysLeft} days left`)));
      }))];
  }

  function helpTab() {
    const rows = [["pencil", "Add, change or move in Library", "The mirror follows"], ["trash-2", "Delete in Library", "The mirror's copy waits in the trash"], ["folder-input", "Add to a mirror's Dragonfly folder", "It comes into the library too"],
      ["shield-check", "Change or delete in a mirror", "It's put right from the library"], ["folder", "Anything outside those folders", "Never touched, never backed up"],
      ["pause", "Pause", "Files in progress finish; then all waits until you resume"], ["square", "Stop", "Ends this sync now; the schedule goes on"]];
    return h("ul", { class: "df-rules list" }, rows.map(([glyph, you, then]) => h("li", {}, tile(glyph), h("strong", {}, you), icon("arrow-right"), h("span", {}, then))));
  }

  const tabs = [["activity", "history", "Activity", activityTab], ["schedule", "calendar-clock", "Schedule", scheduleTab], ["trash", "trash-2", "Trash", trashTab], ["help", "circle-help", "How it works", helpTab]];
  function openTab(name) {
    tab = name;
    if (name === "trash" && !trash) showTrash(); else render();
    root.querySelector(`#df-tab-${name}`)?.focus({ preventScroll: true });
  }
  function moreCard() {
    const move = (event) => {
      const step = { ArrowRight: 1, ArrowLeft: -1 }[event.key];
      if (step) openTab(tabs[(tabs.findIndex(([name]) => name === tab) + step + tabs.length) % tabs.length][0]);
    };
    return h("section", { class: "df-card df-more" }, h("div", { class: "df-tabs", role: "tablist", "aria-label": "More about your files", onkeydown: move }, tabs.map(([name, glyph, text]) =>
      h("button", { type: "button", role: "tab", id: `df-tab-${name}`, "aria-selected": String(tab === name), "aria-controls": "df-tab-panel", tabindex: tab === name ? 0 : -1, onclick: () => openTab(name) }, icon(glyph), text))),
    h("div", { class: "df-panel", role: "tabpanel", id: "df-tab-panel", "aria-labelledby": `df-tab-${tab}` }, tabs.find(([name]) => name === tab)[3]()));
  }

  // ── finding a file ───────────────────────────────────────────────
  function searchState() {
    const s = state?.search || {}, n = Number(s.items || 0).toLocaleString();
    if (s.state === "building") return `Building the search index, ${n} so far. Some files won't show yet.`;
    if (s.state === "failed") return `The search index couldn't be built: ${s.message}. Try "Rebuild now" under Schedule.`;
    return s.state === "ok" ? "" : "Search works once your accounts are connected.";
  }
  const indexNote = () => { const text = searchState(); return h("p", { class: "size-h6 color-subdue df-index", hidden: !text }, text); };

  function finder() {
    const results = h("div", { class: "df-find-results", role: "status", "aria-live": "polite" });
    let wait = 0, latest = 0;
    async function find(text, page = 1) {
      const mine = ++latest;
      if (text.length < 2) { results.replaceChildren(); return; }
      try {
        const response = await fetch("/files/api/fs/search", { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ parent: "/", keywords: text, scope: 0, page, per_page: 25, password: "" }), signal: AbortSignal.timeout(20_000) });
        const reply = await response.json();
        if (mine !== latest) return;
        if (reply.code !== 200) throw new Error(reply.message);
        const list = page > 1 ? results.querySelector("ul") : h("ul", { class: "df-list df-found list" });
        list.append(...(reply.data.content || []).map((f) => {
          const full = `${f.parent.replace(/\/$/, "")}/${f.name}`;
          return h("li", {}, h("a", { href: inManager(full), target: "_blank", rel: "noreferrer" }, f.is_dir ? icon("folder") : fileIcon(f.name), h("span", { class: "df-path" }, h("span", { class: "color-highlight" }, f.name), h("span", { class: "size-h6 color-subdue" }, folder(full).replace(/^\//, "").replaceAll("/", " › ") || "Home")), f.is_dir ? "" : h("span", { class: "size-h6 color-subdue" }, size(f.size))));
        }));
        const left = reply.data.total - list.children.length;
        results.replaceChildren(reply.data.total ? "" : h("p", { class: "df-empty" }, icon("search"), "No file or folder has that in its name"), list,
          left > 0 ? h("button", { type: "button", class: "df-btn", onclick: () => find(text, page + 1) }, `Show more (${left.toLocaleString()})`) : "");
      } catch {
        if (mine === latest) results.replaceChildren(h("p", { class: "color-negative" }, "Search isn't available right now. Is the file manager running?"));
      }
    }
    const input = h("input", { type: "search", id: "df-find", autocomplete: "off", "aria-label": "Find a file by name in every account", placeholder: "Find a file by name in every account", oninput: () => { clearTimeout(wait); wait = setTimeout(() => find(input.value.trim()), 300); } });
    return h("section", { class: "df-find", role: "search" }, h("div", { class: "df-find-row" }, h("label", { class: "df-find-box" }, icon("search"), input), h("a", { class: "df-btn df-btn-main", href: "/files/", target: "_blank", rel: "noreferrer" }, icon("folder-open"), "Open file manager")), results, slots.index);
  }

  const slots = {};
  function build() {
    for (const name of ["index", "now", "needs", "flow", "more"]) slots[name] = h("div", { hidden: true });
    slots.flash = h("p", { role: "status", hidden: true });
    root.replaceChildren(finder(), slots.now, slots.needs, slots.flow, slots.more, slots.flash);
  }

  function render() {
    const text = error || flash?.text || "";
    slots.flash.hidden = !text;
    slots.flash.className = `df-flash ${error || !flash?.ok ? "df-flash-error" : "df-flash-ok"}`;
    if (slots.flash.textContent !== text) slots.flash.textContent = text;
    if (!state) return;
    const { run, running, starting, hold, status, next, needs, plan } = state;
    const minute = Math.floor(Date.now() / 60_000); // "in 5 min" moves on
    card("index", searchState(), indexNote);
    card("now", [running ? run : [run.mode, run.state, run.message], starting, hold, status.mirror, next, state.protected, plan, needs, state.changedSincePlan, opened, running || minute], nowCard);
    card("needs", needs, needsCard);
    card("flow", [status.accounts?.list, status.phone], flowCard);
    card("more", [tab, tab === "activity" && [filter.kind, filter.entries, Object.keys(filter.open)], tab === "schedule" && [state.schedule, state.search?.state, minute], tab === "trash" && [trash, state.trashDays]], moreCard);
  }

  function start() {
    root = document.getElementById("df-storage");
    if (!root) return false;
    build();
    load();
    document.addEventListener("visibilitychange", () => { if (document.hidden) clearTimeout(timer); else load(); });
    document.addEventListener("click", (event) => root.querySelectorAll("details.df-menu[open]").forEach((menu) => { if (!menu.contains(event.target)) menu.open = false; }));
    root.addEventListener("keydown", (event) => { if (event.key === "Escape") root.querySelectorAll("details.df-menu[open]").forEach((menu) => { menu.open = false; menu.querySelector("summary").focus(); }); });
    return true;
  }
  // Glance puts the page in after the deferred scripts have run.
  if (!start()) {
    const observer = new MutationObserver(() => { if (start()) observer.disconnect(); });
    observer.observe(document.body, { childList: true, subtree: true });
  }
})();
