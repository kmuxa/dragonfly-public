// The gateway checks the Glance session. Only replace the two
// Home snapshot interiors, keeping the page, search and native tabs alive.
(() => {
  const slug = location.pathname.split("/").filter(Boolean)[0] || "home";
  if (slug !== "home") return;
  const interval = 300_000;
  let lastRefresh = Date.now(), refreshing = false;

  function setupLists(root, expanded = false) {
    root.querySelectorAll(".collapsible-container[data-collapse-after]").forEach((list) => {
      const after = Number(list.dataset.collapseAfter);
      if (after < 0 || list.children.length <= after) return;
      [...list.children].slice(after).forEach((item) => item.classList.add("collapsible-item"));
      const button = document.createElement("button");
      button.type = "button";
      button.className = "expand-toggle-button";
      const update = () => {
        const open = list.classList.contains("container-expanded");
        button.textContent = open ? "Show less" : "Show more";
        button.setAttribute("aria-expanded", String(open));
        button.classList.toggle("container-expanded", open);
      };
      list.classList.toggle("container-expanded", expanded);
      button.addEventListener("click", () => { list.classList.toggle("container-expanded"); update(); });
      update();
      list.after(button);
    });
  }

  function element(tag, className, text) {
    const node = document.createElement(tag);
    node.className = className;
    if (text !== undefined) node.textContent = text;
    return node;
  }

  function renderSnapshot(root, snapshot, key) {
    if (snapshot.notice) root.append(element("p", "color-subdue", snapshot.notice));
    if (snapshot.stale) root.append(element("p", "color-subdue", key === "todo" ? "Stale · showing the last complete task list." : "Stale · showing previous quotes."));
    if (snapshot.stale && snapshot.measuredAt) root.append(element("p", "size-h6 color-subdue", `Snapshot ${new Date(snapshot.measuredAt).toLocaleString()}`));
    const list = element("ul", key === "todo" ? "list list-gap-10 collapsible-container" : "list list-gap-10");
    if (key === "todo") {
      list.dataset.collapseAfter = "6";
      if (snapshot.state === "ready" && !snapshot.items.length) root.append(element("p", "color-subdue", "No incomplete tasks."));
      snapshot.items.forEach((task) => {
        const li = element("li", `df-task df-task-p${Number(task.priority)}`);
        li.dataset.dfKey = task.id;
        const link = element("a", "color-highlight", task.content);
        link.href = `https://app.todoist.com/app/task/${encodeURIComponent(task.id)}`;
        link.target = "_blank"; link.rel = "noreferrer";
        li.append(link);
        if (task.description) li.append(element("p", "size-h6 color-subdue", task.description));
        if (task.due?.date) li.append(element("p", "size-h6 color-subdue", `Due ${task.due.date}${task.due.string ? " · " + task.due.string : ""}`));
        list.append(li);
      });
    } else {
      const symbols = (root.dataset.dfSymbols || "").split(",").map((symbol) => symbol.trim());
      snapshot.items.filter((quote) => symbols.includes(quote.name)).forEach((quote) => {
        const li = element("li", "df-quote");
        const link = element("a", "color-highlight size-h4", quote.name);
        link.href = `https://dev.kwayisi.org/apis/gse/equities/${encodeURIComponent(quote.name)}`;
        link.target = "_blank"; link.rel = "noreferrer";
        const previous = quote.price - quote.change;
        const percent = previous > 0 ? quote.change / previous * 100 : 0;
        li.append(link,
          element("span", "df-quote-vol size-h6 color-subdue", `vol ${Number(quote.volume).toLocaleString()}`),
          element("span", "df-quote-price", `GH₵ ${Number(quote.price).toFixed(2)}`),
          element("span", `df-quote-chg ${quote.change > 0 ? "color-positive" : quote.change < 0 ? "color-negative" : "color-subdue"}`, `${quote.change > 0 ? "+" : ""}${percent.toFixed(2)}%`));
        list.append(li);
      });
    }
    root.append(list);
    if (key === "gse") root.append(element("p", "size-h6 color-subdue margin-top-10", "Delayed · source kwayisi.org"));
    const status = element("p", "df-home-refresh-status size-h6 color-subdue");
    status.setAttribute("role", "status");
    root.append(status);
  }

  async function refresh(force = false) {
    if (document.hidden || refreshing || (!force && Date.now() - lastRefresh < interval)) return;
    if (document.querySelectorAll("[data-df-snapshot]").length !== 2) return;
    refreshing = true;
    lastRefresh = Date.now();
    const scroll = { x: scrollX, y: scrollY };
    const focusID = document.activeElement?.id;
    try {
      const response = await fetch("/api/home/snapshots", {
        credentials: "same-origin", signal: AbortSignal.timeout(15_000),
      });
      if (!response.ok || response.redirected) throw new Error("Refresh unavailable");
      const snapshots = await response.json();
      const pairs = ["todo", "gse"].map((key) => [document.querySelector(`[data-df-snapshot="${key}"]`), snapshots[key], key]);
      if (pairs.some(([node, snapshot]) => !node || !snapshot || !Array.isArray(snapshot.items) || !snapshot.state)) throw new Error("Incomplete refresh");
      const replacements = pairs.map(([current, snapshot, key]) => {
        const replacement = current.cloneNode(false);
        renderSnapshot(replacement, snapshot, key);
        setupLists(replacement, !!current.querySelector(".container-expanded"));
        return [current, replacement];
      });
      replacements.forEach(([current, replacement]) => current.replaceWith(replacement));
      const hero = document.querySelector("[data-df-hero]");
      const next = snapshots.hero && new DOMParser().parseFromString(snapshots.hero, "text/html").querySelector("[data-df-hero]");
      if (hero && next) { hero.replaceWith(next); tick(); }
      document.dispatchEvent(new Event("df:home-refreshed"));
      if (focusID) document.getElementById(focusID)?.focus({ preventScroll: true });
      window.scrollTo(scroll.x, scroll.y);
    } catch {
      document.querySelectorAll(".df-home-refresh-status").forEach((node) => {
        node.textContent = "Refresh unavailable · showing previous snapshot. Reload to retry or sign in.";
      });
    } finally { refreshing = false; }
  }

  // The gateway shows Home's last copy at once (data-df-copy) while Glance makes a
  // new one. Fetch that one, and replace only the widgets whose content changed.
  const drawnByGlance = ["calendar", "to-do", "clock", "search", "group", "split-column", "bookmarks", "html"];
  const kind = (widget) => [...widget.classList].find((name) => name.startsWith("widget-type-"))?.slice(12) || "";
  const leaves = (root) => [...root.querySelectorAll(".widget")].filter((widget) => !drawnByGlance.includes(kind(widget)));

  function said(widget) {
    const copy = widget.cloneNode(true);
    copy.querySelectorAll("[data-dynamic-relative-time], .expand-toggle-button, .df-home-refresh-status").forEach((node) => node.remove());
    return copy.textContent.replace(/\s+/g, "") + [...copy.querySelectorAll("a[href]")].map((a) => a.getAttribute("href")).join(" ");
  }

  function relativeTimes(root) {
    root.querySelectorAll("[data-dynamic-relative-time]").forEach((node) => {
      const seconds = Math.max(60, Math.abs(Date.now() / 1000 - Number(node.dataset.dynamicRelativeTime)));
      const [size, unit] = [[31_536_000, "y"], [2_626_560, "mo"], [86_400, "d"], [3_600, "h"], [60, "m"]].find(([size]) => seconds >= size);
      node.textContent = `${Number(node.dataset.dynamicRelativeTime) * 1000 > Date.now() ? "in " : ""}${Math.floor(seconds / size)}${unit}`;
    });
  }

  function carousels(root) {
    root.querySelectorAll(".carousel-container").forEach((carousel) => {
      const items = carousel.querySelector(".carousel-items-container");
      const edges = () => {
        carousel.classList.toggle("show-left-cutoff", items.scrollLeft > 0);
        carousel.classList.toggle("show-right-cutoff", Math.ceil(items.scrollLeft) + items.clientWidth < items.scrollWidth);
      };
      items.addEventListener("scroll", edges, { passive: true });
      edges();
    });
  }

  async function replaceCopy() {
    const mark = document.querySelector("[data-df-copy]");
    if (!mark) return;
    const note = element("span", "df-updating", " · updating…");
    note.setAttribute("role", "status");
    document.querySelector("[data-df-hero] .df-hello p")?.append(note);
    try {
      const response = await fetch("/api/pages/home/content/?fresh", { credentials: "same-origin", signal: AbortSignal.timeout(95_000) });
      if (!response.ok || response.redirected) throw new Error("Update unavailable");
      const content = new DOMParser().parseFromString(await response.text(), "text/html");
      const current = leaves(document), next = leaves(content);
      if (!next.length || next.length !== current.length || next.some((widget, i) => kind(widget) !== kind(current[i]))) throw new Error("Incomplete update");
      const above = document.elementFromPoint(innerWidth / 2, innerHeight / 3), before = above?.getBoundingClientRect().top;
      note.remove();
      current.forEach((widget, i) => {
        if (said(widget) === said(next[i])) return;
        // One you are in the middle of keeps its content until the next visit.
        if (widget.contains(document.activeElement) && document.activeElement !== document.body) return;
        const expanded = !!widget.querySelector(".container-expanded");
        next[i].querySelectorAll("img[loading=lazy]").forEach((image) => image.classList.add("loaded", "finished-transition"));
        relativeTimes(next[i]);
        widget.replaceChildren(...next[i].childNodes);
        setupLists(widget, expanded);
        carousels(widget);
      });
      mark.remove();
      // Content above what you are reading may have grown: keep your place.
      if (scrollY > 0 && above?.isConnected) scrollBy(0, above.getBoundingClientRect().top - before);
      tick();
      document.dispatchEvent(new Event("df:home-refreshed"));
    } catch {
      note.textContent = ` · couldn't update, this is from ${new Date(mark.dataset.dfCopy).toLocaleTimeString("en-GB", { hour: "2-digit", minute: "2-digit" })}`;
      if (!note.isConnected) document.querySelector("[data-df-hero] .df-hello p")?.append(note);
    }
  }
  setInterval(() => relativeTimes(document), 60_000);

  // The greeting and the clocks follow the time where you are, without a request.
  function tick() {
    const now = new Date(), hour = now.getHours();
    const set = (node, text) => { if (node && node.textContent !== text) node.textContent = text; };
    set(document.querySelector("[data-df-greeting]"), hour < 5 ? "Good night" : hour < 12 ? "Good morning" : hour < 18 ? "Good afternoon" : "Good evening");
    set(document.querySelector("[data-df-date]"), `${now.toLocaleDateString("en-GB", { weekday: "long" })} ${now.toLocaleDateString("en-GB", { day: "numeric", month: "long" })}`);
    document.querySelectorAll("[data-df-zone]").forEach((node) => {
      try { set(node, now.toLocaleTimeString("en-GB", { hour: "2-digit", minute: "2-digit", timeZone: node.dataset.dfZone })); } catch { /* a zone this browser lacks keeps the server's time */ }
    });
  }
  setInterval(tick, 10_000);

  setInterval(refresh, interval);
  document.addEventListener("visibilitychange", () => refresh());
  // A first asynchronous snapshot can be loading. Re-render just these widgets
  // once after the 30s upstream deadline; normal refreshes remain five-minute.
  const ready = new MutationObserver(() => {
    if (!document.body.classList.contains("page-columns-transitioned")) return;
    ready.disconnect();
    tick();
    replaceCopy();
    if ([...document.querySelectorAll("[data-df-snapshot]")].some((node) => node.textContent.includes("Loading snapshot"))) {
      setTimeout(() => refresh(true), 35_000);
    }
  });
  ready.observe(document.body, { attributes: true, attributeFilter: ["class"] });
})();
