// The Files page: what is syncing, from where to where, when the next sync is,
// and the buttons to control it. Everything comes from the gateway's
// /api/files/ routes, which never contact a provider just to show the page.
(() => {
  if (location.pathname.replace(/\/$/, "") !== "/storage") return;
  let root, state = null, error = "", timer = 0, loading = false, flash = null, busy = false;
  const parts = new Map(); // each card, and what it last showed
  const filter = { kind: "", entries: null, open: {} };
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
    node.append(...children.flat(3).filter((child) => child !== null && child !== undefined && child !== false && child !== ""));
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
  const pill = (kind, text) => h("span", { class: `df-pill df-pill-${kind}` }, text);
  const bar = (percent, label) => h("span", { class: "df-meter", role: "progressbar", "aria-label": label, "aria-valuemin": 0, "aria-valuemax": 100, "aria-valuenow": Math.round(percent) },
    h("span", { style: `width: ${Math.max(0, Math.min(100, percent))}%` }));
  const button = (label, does, body, kind = "") => h("button", { type: "button", class: `df-btn ${kind}`, onclick: (event) => act(does, body, event.currentTarget) }, label);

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
  const heading = (text, ...more) => h("div", { class: "df-card-head" }, h("h2", { class: "size-h3 color-highlight" }, text), more);
  const steps = { starting: "Getting ready", checking: "Comparing both sides", moving: "Moving files inside the mirror", copying: "Copying", confirming: "Making sure they arrived", removing: "Moving deleted files to the trash", restoring: "Taking files out of the trash" };
  const deeds = { copy: "Copied", adopt: "Brought in", move: "Moved", trash: "To trash", restore: "Restored", sort: "Sorted" };

  function route(from, to) {
    return h("span", { class: "df-route" }, from || "?", from && to && from !== to ? [h("span", { "aria-label": "to" }, " → "), to] : "");
  }

  const asking = () => state.needs.some((n) => n.actions?.some((a) => a.do === "decide"));

  function pauseMenu() {
    const hour = String(state.nightlyHour).padStart(2, "0");
    return h("details", { class: "df-menu", "data-keep": "pause" }, h("summary", { class: "df-btn" }, "Pause ▾"),
      h("div", { class: "df-menu-list" },
        button("For 1 hour", "pause", { for: "1h" }), button(`Until tonight's sync (${hour}:00)`, "pause", { for: "tonight" }),
        button("Until tomorrow 08:00", "pause", { for: "tomorrow" }), button("Until I resume", "pause", {})));
  }

  function nowCard() {
    const { run, running, starting, hold, status, next } = state;
    const mirror = status.mirror || {};
    const node = h("section", { class: "df-card df-now", "aria-label": "Syncing now" });
    if (running) {
      const total = run.totalFiles, percent = run.totalBytes ? run.bytes / run.totalBytes * 100 : total ? run.files / total * 100 : 0;
      node.append(heading(run.mode === "check" ? "Checking" : run.mode === "restore" ? "Restoring" : run.pausing ? "Pausing" : "Syncing", pill("ok", steps[run.step] || run.step),
        h("div", { class: "df-ct-actions" }, run.mode === "sync" && !run.pausing && pauseMenu(), button("Stop", "stop", {}, "df-btn-stop"))));
      const facts = [total ? `${run.files.toLocaleString()} of ${files(total)}` : run.detail, run.totalBytes ? `${size(run.bytes)} of ${size(run.totalBytes)}` : "",
        run.speed ? `${size(run.speed)}/s` : "", run.eta ? `about ${span(run.eta * 1000)} left` : "", run.pausing ? "finishing the files in progress" : ""].filter(Boolean);
      node.append(h("p", {}, facts.join(" · ") || "Starting…"));
      if (total) node.append(h("div", { class: "df-progress" }, bar(percent, "Progress of this sync")));
      node.append(h("ul", { class: "df-transfers list" },
        run.active.map((f) => h("li", {}, h("span", { class: "color-highlight df-file", title: f.path }, base(f.path)), route(f.from, f.to), bar(f.percent, f.path), h("span", {}, `${f.percent}% of ${size(f.size)}`))),
        [...run.recent].reverse().slice(0, 5).map((f) => h("li", { class: "color-subdue" }, h("span", { class: "df-file", title: f.path }, base(f.path)), route(f.from, f.to), h("span", { class: f.error ? "color-negative" : "" }, f.error || deeds[f.do] || f.do), h("span", {}, size(f.size))))));
      node.append(h("p", { class: "size-h6 color-subdue" }, "Started ", time(run.startedAt), run.why ? ` · ${run.why}` : ""));
      return node;
    }
    const blocked = state.protected;
    const waiting = state.changedSincePlan || ["copies", "moves", "adopt", "trash"].some((k) => state.plan[k]?.count);
    const calm = !mirror.lastRun ? "Not synced yet" : mirror.halted ? "Stopped partway" : !mirror.ok ? "The last sync didn't finish" : waiting ? "Changes to sync" : asking() ? "Waiting for your answer" : "Up to date";
    node.append(heading(starting ? "Starting" : hold ? "Paused" : blocked ? "Paused to protect your accounts" : calm,
      hold ? pill("warn", hold.until ? `until ${at(hold.until).replace(/^today /, "")}` : "until you resume") : blocked ? pill("bad", "Needs you") : starting ? pill("warn", "In a moment") : mirror.ok ? (waiting || asking() ? "" : pill("ok", "OK")) : mirror.lastRun && !mirror.halted ? pill("warn", "Attention") : "",
      h("div", { class: "df-ct-actions" }, !starting && !blocked && (hold ? button("Resume", "resume", {}, "df-btn-start") : [button("Sync now", "sync", {}, "df-btn-start"), pauseMenu()]))));
    if (hold) node.append(h("p", {}, "Nothing is synced, sorted or taken from the phone meanwhile. The file manager keeps working, so rearrange as you like."));
    else if (next.at) node.append(h("p", {}, "Next sync: ", h("strong", { class: "color-highlight" }, new Date(next.at) - Date.now() < 60_000 ? "in a moment" : [time(next.at), ` (in ${span(new Date(next.at) - Date.now())})`]), ` · ${next.why}`));
    if (mirror.lastRun) {
      const did = [["copied", "copied"], ["moved", "moved"], ["adopted", "brought into the library"], ["deleted", "to the trash"]].filter(([k]) => mirror[k]).map(([k, w]) => `${mirror[k]} ${w}`);
      node.append(h("p", { class: "color-subdue" }, "Last sync: ", time(mirror.lastRun), ` · ${did.join(", ") || "nothing to do"}`, mirror.seconds > 90 ? ` · took ${span(mirror.seconds * 1000)}` : ""));
      if (mirror.message && !(hold && mirror.halted)) node.append(h("p", { class: mirror.halted ? "color-subdue" : "color-negative" }, mirror.message));
      if (mirror.note) node.append(h("p", { class: "color-subdue" }, mirror.note));
    }
    if (run.mode === "restore" && run.message && run.state !== "done") node.append(h("p", { class: "color-negative" }, `Restore: ${run.message}`));
    if (run.mode === "check" && run.state === "failed") node.append(h("p", { class: "color-negative" }, `Check: ${run.message}`));
    return node;
  }

  function sample(items, keep, label = "See files") {
    if (!items?.length) return "";
    return h("details", { class: "size-h6", "data-keep": keep }, h("summary", {}, label), h("ul", { class: "df-list list" },
      items.map((i) => typeof i === "string" ? h("li", {}, i) : h("li", {}, i.newPath ? `${i.path} → ${i.newPath}` : i.path, " ", i.from || i.to || i.account ? h("span", { class: "color-subdue" }, route(i.from || i.account, i.to)) : "", i.error ? h("span", { class: "color-negative" }, ` ${i.error}`) : ""))));
  }

  function needsCard() {
    const node = h("section", { class: "df-card", "aria-label": "Needs you" }, heading("Needs you", state.needs.length ? pill("warn", String(state.needs.length)) : pill("ok", "Nothing")));
    if (!state.needs.length) node.append(h("p", { class: "color-subdue" }, "Everything is in order."));
    else node.append(h("ul", { class: "df-needs list" }, state.needs.map((n, i) => h("li", {}, h("p", { class: "color-highlight" }, n.text), n.step ? h("p", { class: "size-h6" }, `Next: ${n.step}`) : "", sample(n.sample, `need-${i}`),
      n.actions?.length ? h("div", { class: "df-ct-actions" }, n.actions.map((a) => button(a.label, a.do, a.body, a.danger ? "df-btn-stop" : ""))) : ""))));
    return node;
  }

  function planCard() {
    const { plan, running, starting, changedSincePlan } = state;
    const node = h("section", { class: "df-card", "aria-label": "What the next sync will do" }, heading(running && state.run.mode === "sync" ? "This sync will…" : "The next sync will…", h("div", { class: "df-ct-actions" }, !running && !starting && !state.protected && button("Check now", "check", {}))));
    if (!plan.at) {
      node.append(h("p", { class: "color-subdue" }, "Not checked yet. A check compares both sides and changes nothing."));
      return node;
    }
    const rows = [["copies", "copy to the mirror"], ["moves", "move inside the mirror (nothing is copied again)"], ["adopt", "bring into the library (they were added to a mirror)"], ["trash", "move to the mirror's trash (you deleted them)"], ["nofit", "wait: there is no room for them"], ["bad", "leave out after an error; Sync now tries them again"]]
      .filter(([k]) => plan[k]?.count);
    node.append(rows.length ? h("ul", { class: "df-list list" }, rows.map(([k, words]) => h("li", {}, h("strong", { class: "color-highlight" }, files(plan[k].count)), ` ${words}`, plan[k].bytes && k !== "moves" ? ` · ${size(plan[k].bytes)}` : "", sample(plan[k].sample, `plan-${k}`)))) : h("p", {}, asking() ? "Nothing more until you answer under Needs you." : "Nothing to do: both sides hold the same."));
    node.append(h("p", { class: "size-h6 color-subdue" }, "As of ", time(plan.at), ` · ${files(plan.libraryFiles)} in the library, ${files(plan.mirrorFiles)} in the mirror`, changedSincePlan ? " · something changed since" : ""));
    return node;
  }

  function flowCard() {
    const list = state.status.accounts?.list || [], phone = state.status.phone || {};
    const label = { ok: "", full: "full", nospace: "no storage", signin: "sign in", paused: "paused", held: "not used", down: "no answer" };
    const side = (group, title, note) => {
      const rows = list.filter((a) => a.group === group);
      const known = rows.filter((a) => a.total && ["ok", "full"].includes(a.state));
      return rows.length ? h("div", { class: "df-side" }, h("h3", { class: "size-h4 color-highlight" }, title), h("p", { class: "size-h6 color-subdue" }, note, known.length ? ` · ${size(known.reduce((n, a) => n + (a.free || 0), 0))} free` : ""),
        h("ul", { class: "list" }, rows.map((a) => {
          const good = ["ok", "full"].includes(a.state);
          return h("li", { class: "df-account" }, h("span", { class: "color-highlight" }, a.name), a.state === "ok" ? "" : pill(a.state === "full" ? "warn" : a.state === "held" || a.state === "nospace" ? "idle" : "bad", label[a.state] ?? a.state),
            good && a.total ? [bar(a.used / a.total * 100, `${a.name}: space used`), h("span", { class: "size-h6 color-subdue" }, `${size(a.used)} of ${size(a.total)}`)] : "");
        }))) : "";
    };
    const words = phone.updatedAt ? [`${phone.device || "Phone"} · last backup `, time(phone.updatedAt), ` · ${phone.uploaded || 0} uploaded`, phone.deleteOn === false ? "" : ` · ${phone.waitingToDelete || 0} waiting to be removed`] : ["Not set up yet: run ./install.sh --files-phone on the server"];
    return h("section", { class: "df-card df-wide", "aria-label": "Where your files are" }, heading("Where your files are"), h("div", { class: "df-flow" },
      h("div", { class: "df-side" }, h("h3", { class: "size-h4 color-highlight" }, "Phone"), h("p", { class: "size-h6 color-subdue" }, words), phone.error ? h("p", { class: "color-negative size-h6" }, phone.error) : ""),
      h("span", { class: "df-arrow", "aria-hidden": "true" }, "→"), side("library", "Library", "What you arrange"),
      h("span", { class: "df-arrow", "aria-hidden": "true" }, "⇄"), side("mirror", "Mirror", "The second copy"), side("browse", "Browse only", "Never synced")));
  }

  const kinds = [["", "All"], ["sync", "Syncs"], ["you", "You"], ["phone", "Phone"], ["telegram", "Telegram"], ["inbox", "Inbox"], ["pause", "Pauses"]];
  function activityCard() {
    const more = async (id) => {
      try { filter.open[id] = (await api(`activity?id=${id}`)).entries[0]?.files || []; } catch { filter.open[id] = []; }
      render();
    };
    const node = h("section", { class: "df-card", "aria-label": "Activity" }, heading("Activity", h("div", { class: "df-ct-actions", role: "group", "aria-label": "Show" }, kinds.map(([kind, text]) =>
      h("button", { type: "button", class: "df-btn df-tab", "aria-pressed": String(filter.kind === kind), onclick: () => { filter.kind = kind; filter.entries = null; load(true); } }, text)))));
    if (!filter.entries) node.append(h("p", { class: "color-subdue" }, "Loading…"));
    else if (!filter.entries.length) node.append(h("p", { class: "color-subdue" }, "Nothing here yet."));
    else node.append(h("ul", { class: "df-activity list" }, filter.entries.map((e) => {
      const list = filter.open[e.id] || e.files || [];
      return h("li", {}, h("span", { class: "size-h6 color-subdue" }, time(e.at)), h("div", {}, h("p", { class: e.ok === false ? "color-negative" : "color-highlight" }, e.text, e.by && !["schedule", "you", "phone"].includes(e.by) ? h("span", { class: "color-subdue" }, ` · by ${e.by}`) : ""),
        list.length ? h("details", { class: "size-h6", "data-keep": `act-${e.id}` }, h("summary", {}, files(e.fileCount)), h("ul", { class: "df-list list" }, list.map((f) => h("li", {}, `${deeds[f.do] || f.do} `, h("span", { class: "color-highlight" }, f.old ? `${f.old} → ${f.path}` : f.path), " ", h("span", { class: "color-subdue" }, f.do === "sort" ? "" : route(f.from, f.to)), f.error ? h("span", { class: "color-negative" }, ` ${f.error}`) : ""))),
          e.fileCount > list.length && !filter.open[e.id] ? h("button", { type: "button", class: "df-ct-link", onclick: () => more(e.id) }, `Show all ${e.fileCount}`) : "") : ""));
    })));
    return node;
  }

  function scheduleCard() {
    return h("section", { class: "df-card", "aria-label": "Schedule" }, heading("Schedule"), h("ul", { class: "df-schedule list" }, state.schedule.map((s) => h("li", {}, h("p", { class: "color-highlight" }, s.name), h("p", { class: "size-h6" }, s.next ? ["Next ", new Date(s.next) - Date.now() < 60_000 ? "in a moment" : time(s.next), s.why ? ` · ${s.why}` : ""] : s.why || "", s.next || s.why ? " · " : "", "last ", time(s.last)), h("p", { class: "size-h6 color-subdue" }, s.rule)))));
  }

  async function showTrash() {
    trash = "loading"; render();
    try { trash = await api("trash"); } catch (problem) { trash = { error: problem.message, files: [] }; }
    render();
  }
  function trashCard() {
    const node = h("section", { class: "df-card", "aria-label": "Trash" }, heading("Trash"), h("p", { class: "size-h6 color-subdue" }, `What you deleted from the library stays in the mirror's trash for ${state.trashDays} days.`));
    if (!trash) node.append(h("div", { class: "df-ct-actions" }, h("button", { type: "button", class: "df-btn", onclick: showTrash }, "Show the trash")));
    else if (trash === "loading") node.append(h("p", { class: "color-subdue" }, "Looking in each mirror account…"));
    else if (trash.error) node.append(h("p", { class: "color-negative" }, trash.error));
    else if (!trash.files.length) node.append(h("p", {}, "The trash is empty."));
    else {
      const id = (f) => `${f.account}:${f.path}`;
      const restore = h("button", { type: "button", class: "df-btn df-btn-start", disabled: !picked.size, onclick: (event) => act("restore", { files: trash.files.filter((f) => picked.has(id(f))).map(({ account, path, size: bytes }) => ({ account, path, size: bytes })) }, event.currentTarget) }, picked.size ? `Restore ${files(picked.size)}` : "Restore");
      const toggle = (f, on) => { on ? picked.add(id(f)) : picked.delete(id(f)); restore.disabled = !picked.size; restore.textContent = picked.size ? `Restore ${files(picked.size)}` : "Restore"; };
      node.append(h("ul", { class: "df-list df-trash list" }, trash.files.map((f) => {
        const box = h("input", { type: "checkbox", onchange: (event) => toggle(f, event.target.checked) });
        box.checked = picked.has(id(f));
        return h("li", {}, h("label", {}, box, h("span", { class: "color-highlight" }, f.name), h("span", { class: "size-h6 color-subdue" }, ` ${size(f.size)} · deleted ${f.deleted} · ${f.daysLeft} days left`)));
      })), trash.total > trash.files.length ? h("p", { class: "size-h6 color-subdue" }, `The latest ${trash.files.length} of ${trash.total}.`) : "", h("div", { class: "df-ct-actions" }, restore));
    }
    return node;
  }

  function searchState() {
    const s = state?.search || {};
    if (s.state === "ok") return [`Searches the names of ${Number(s.items).toLocaleString()} files and folders · index from `, time(new Date(s.builtAt * 1000).toISOString())];
    if (s.state === "building") return [`The search index is being built (${Number(s.items || 0).toLocaleString()} so far). Results are incomplete until then.`];
    if (s.state === "failed") return [`The search index couldn't be built: ${s.message}.`];
    return ["The search index is built once your accounts are connected."];
  }
  function indexCard() {
    return h("p", { class: "size-h6 color-subdue df-index" }, searchState(), " ", state.search?.state !== "building" ? h("button", { type: "button", class: "df-ct-link", onclick: (event) => act("index", {}, event.currentTarget) }, "Rebuild") : "");
  }

  function helpCard() {
    const rows = [["Add, change, move or rename in Library", "The mirror follows. Moved files are moved there too, not copied again"], ["Delete in Library", "The mirror's copy goes to the trash first"], ["Add a file to a mirror's Dragonfly folder", "It's brought into the library, so it ends up in both"], ["Delete, move or edit in a mirror", "The mirror is repaired from the library"], ["Put files elsewhere in an account", "They are never touched or mirrored"]];
    return h("details", { class: "df-card df-wide", "data-keep": "help" }, h("summary", { class: "color-highlight" }, "How syncing works"), h("p", {}, "The Library is the truth, and new files are welcome from either side."),
      h("dl", { class: "df-rules" }, rows.map(([you, then]) => [h("dt", {}, you), h("dd", {}, then)])),
      h("p", { class: "size-h6 color-subdue" }, "Pause lets the files in progress finish and holds everything automatic. Stop ends this sync at once and leaves the schedule on. Stopping files-sync under Apps › Dev is different: it also takes the file manager offline."));
  }

  // ── finding a file ───────────────────────────────────────────────
  function finder() {
    const results = h("div", { class: "df-find-results", role: "status", "aria-live": "polite" });
    let wait = 0, latest = 0;
    async function find(words, page = 1) {
      const mine = ++latest;
      if (words.length < 2) { results.replaceChildren(); return; }
      try {
        const response = await fetch("/files/api/fs/search", { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ parent: "/", keywords: words, scope: 0, page, per_page: 25, password: "" }), signal: AbortSignal.timeout(20_000) });
        const reply = await response.json();
        if (mine !== latest) return;
        if (reply.code !== 200) throw new Error(reply.message);
        const found = reply.data.content || [];
        const list = page > 1 ? results.querySelector("ul") : h("ul", { class: "df-list list" });
        list.append(...found.map((f) => { const full = `${f.parent.replace(/\/$/, "")}/${f.name}`; return h("li", {}, h("a", { class: "color-highlight", href: inManager(full), target: "_blank", rel: "noreferrer" }, `${f.is_dir ? "📁 " : ""}${f.name}`), h("span", { class: "size-h6 color-subdue" }, ` ${folder(full) || "/"}${f.is_dir ? "" : ` · ${size(f.size)}`}`)); }));
        results.replaceChildren(h("p", { class: "size-h6 color-subdue" }, reply.data.total ? `${reply.data.total.toLocaleString()} found` : "No file or folder has that in its name."), list,
          list.children.length < reply.data.total ? h("button", { type: "button", class: "df-btn", onclick: () => find(words, page + 1) }, "Show more") : "");
      } catch {
        if (mine === latest) results.replaceChildren(h("p", { class: "color-negative" }, "Search isn't available right now. Is the file manager running?"));
      }
    }
    const input = h("input", { type: "search", id: "df-find", autocomplete: "off", placeholder: "Part of a name: receipt 2026", oninput: () => { clearTimeout(wait); wait = setTimeout(() => find(input.value.trim()), 300); } });
    return h("section", { class: "df-card df-wide df-find df-search" }, h("div", { class: "df-card-head" }, h("label", { class: "color-highlight", for: "df-find" }, "Find a file in every account"), h("a", { class: "df-action", href: "/files/", target: "_blank", rel: "noreferrer" }, "Open file manager ↗")), input, results, slots.index);
  }

  const slots = {};
  function build() {
    for (const name of ["index", "now", "needs", "plan", "flow", "activity", "schedule", "trash", "help"]) slots[name] = h("div", { hidden: true });
    slots.flash = h("p", { role: "status", hidden: true });
    root.replaceChildren(slots.flash, finder(), slots.now, slots.needs, slots.plan, slots.flow, slots.activity, h("div", { class: "df-stack" }, slots.schedule, slots.trash), slots.help);
  }

  function render() {
    const text = error || flash?.text || "";
    slots.flash.hidden = !text;
    slots.flash.className = `df-flash df-wide ${error || !flash?.ok ? "df-flash-error" : "df-flash-ok"}`;
    if (slots.flash.textContent !== text) slots.flash.textContent = text;
    if (!state) return;
    const { run, running, starting, hold, status, next, needs, plan } = state;
    const minute = Math.floor(Date.now() / 60_000); // "in 5 min" moves on
    card("index", state.search, indexCard);
    card("now", [running ? run : [run.mode, run.state, run.message], starting, hold, status.mirror, next, state.protected, plan, needs, state.changedSincePlan, running || minute], nowCard);
    card("needs", needs, needsCard);
    card("plan", [plan, needs, running, starting, state.changedSincePlan, state.protected], planCard);
    card("flow", [status.accounts?.list, status.phone], flowCard);
    card("activity", [filter.kind, filter.entries, Object.keys(filter.open)], activityCard);
    card("schedule", [state.schedule.map((s) => [s.name, s.why, s.last, s.next && s.next.slice(0, 16)])], scheduleCard);
    card("trash", [trash, state.trashDays], trashCard);
    card("help", 1, helpCard);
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
