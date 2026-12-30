// Search only content supplied to this authenticated dashboard session.
(() => {
  const pages = new Map([
    ["home", { label: "Home", selector: ".widget" }],
    ["apps", { label: "Apps", selector: ".df-environment", count: 3 }],
    ["platforms", { label: "Platforms", selector: ".df-provider-section", count: 1 }],
  ]);
  const currentPage = location.pathname.split("/").filter(Boolean)[0] || "home";
  let input, panel, list, status, retry;
  let matches = [], active = -1, open = false;

  const clean = (value) => (value || "").replace(/\s+/g, " ").trim();
  const hash = (value) => {
    // A deterministic anchor based on content identity, independent of tab state.
    let result = 2166136261;
    for (const char of value) result = Math.imul(result ^ char.charCodeAt(0), 16777619);
    return (result >>> 0).toString(36);
  };

  function indexContent(root, slug) {
    const page = pages.get(slug);
    const items = [];
    const add = (card, name, context, type, text = "") => {
      card.dataset.dfSearch = "";
      items.push({ id: card.id, name, context, type, text, slug });
    };
    // Keep existing service/dependency deep links intact.
    root.querySelectorAll("[data-df-search]:not([data-df-generated])").forEach((card) => {
      add(card, card.dataset.name, `${card.dataset.context} · Service`, "Service");
    });
    const counts = new Map();
    root.querySelectorAll(".widget:not(.widget-type-group)").forEach((widget) => {
      if (widget.querySelector(".df-search, [data-df-hero]")) return;
      const header = widget.querySelector(":scope > .widget-header h2");
      const tab = widget.closest("[role=tabpanel]");
      const tabTitle = tab && root.getElementById(tab.getAttribute("aria-labelledby"));
      const kind = [...widget.classList].find((name) => name.startsWith("widget-type-"))?.slice(12) || "widget";
      const name = clean(header?.textContent || tabTitle?.textContent || kind.replaceAll("-", " "));
      const identity = `${kind}:${name}`;
      const occurrence = counts.get(identity) || 0;
      counts.set(identity, occurrence + 1);
      widget.id = `df-widget-${slug}-${hash(identity)}-${occurrence}`;
      widget.dataset.dfGenerated = "widget";
      add(widget, name, `${page.label} · ${name} · Widget`, "Widget");
      const candidates = [...widget.querySelectorAll(".widget-content a[href], .df-event, .df-task")]
        .filter((node) => !node.closest("[data-df-search]:not([data-df-generated])"))
        .map((node) => node.closest(".card, .df-event, .df-task, li") || node);
      const unique = [...new Set(candidates)].filter((node, _, all) =>
        !all.some((parent) => parent !== node && parent.contains(node)));
      const duplicates = new Map();
      unique.forEach((card) => {
        const link = card.matches("a") ? card : card.querySelector("a[href]");
        const title = clean(link?.textContent || card.querySelector(".color-highlight")?.textContent || card.textContent);
        if (!title) return;
        let type = kind === "rss" ? (name === "Jobs" ? "Job" : "Article") : kind === "videos" ? "Video" : "Link";
        if (card.matches(".df-event")) type = "Event";
        else if (card.matches(".df-task")) type = "Task";
        else if (name === "Remote jobs") type = "Job";
        else if (name.startsWith("Social")) type = "Article";
        const key = card.dataset.dfKey || link?.getAttribute("href") || (card.matches(".df-event") ? clean(card.textContent) : title);
        const number = duplicates.get(key) || 0;
        duplicates.set(key, number + 1);
        card.id = kind === "bookmarks" && slug === "platforms"
          ? `df-media-${encodeURIComponent(title.toLowerCase())}`
          : `df-content-${slug}-${hash(identity + ":" + occurrence + ":" + key)}-${number}`;
        card.dataset.dfGenerated = "content";
        add(card, title, `${page.label} · ${name} · ${type}`, type,
          clean(card.textContent) + " " + (link?.getAttribute("href") || "") + " " + [...card.querySelectorAll("a[href]")].map((a) => a.getAttribute("href")).join(" "));
      });
    });
    page.error = slug === "home"
      ? !!root.querySelector(".widget-error-header")
      : root.querySelectorAll(page.selector).length !== page.count;
    // Preserve previously supplied entries when only part of a page recovered.
    const merged = new Map((page.error ? page.items || [] : []).map((item) => [item.id, item]));
    items.forEach((item) => merged.set(item.id, item));
    page.items = [...merged.values()];
    page.loaded = true;
  }

  async function loadPage(slug, page) {
    if (page.loading) return;
    page.loading = true;
    render();
    try {
      const response = await fetch(`/api/pages/${slug}/content/`, {
        credentials: "same-origin", signal: AbortSignal.timeout(15_000),
      });
      if (!response.ok || response.redirected) throw new Error("Page unavailable");
      const content = new DOMParser().parseFromString(await response.text(), "text/html");
      // Keep previous cards if a login response or a full widget failure arrives.
      if (!content.querySelector(".widget")) throw new Error("No dashboard content");
      indexContent(content, slug);
      // Still being measured: read it again shortly, a few times.
      if (content.querySelector("[data-df-refreshing]") && (page.again = (page.again || 0) + 1) <= 5) {
        setTimeout(() => void loadPage(slug, page), 3_000 * page.again);
      } else page.again = 0;
    } catch {
      page.error = true;
      page.loaded = true;
    } finally {
      page.loading = false;
      render();
    }
  }

  function ensureIndex(retryFailed = false) {
    for (const [slug, page] of pages) {
      if (!page.loaded || (retryFailed && page.error)) void loadPage(slug, page);
    }
  }

  function setActive(index) {
    active = index;
    [...list.children].forEach((option, i) => {
      option.setAttribute("aria-selected", String(i === active));
    });
    if (active < 0) input.removeAttribute("aria-activedescendant");
    else {
      input.setAttribute("aria-activedescendant", list.children[active].id);
      list.children[active].scrollIntoView({ block: "nearest" });
    }
  }

  function render() {
    if (!input) return;
    const words = input.value.trim().toLowerCase().split(/\s+/).filter(Boolean);
    panel.hidden = !open || !words.length;
    input.setAttribute("aria-expanded", String(!panel.hidden));
    const previous = matches[active];
    matches = words.length ? [...pages.values()].flatMap((page) => page.items || [])
      .filter((item) => words.every((word) => `${item.name} ${item.context} ${item.text}`.toLowerCase().includes(word)))
      .sort((a, b) => {
        const score = (item) => (item.slug === currentPage ? 1 : 0) + 10 * words.filter((word) => item.name.toLowerCase().includes(word)).length;
        return score(b) - score(a) || a.name.localeCompare(b.name) || a.context.localeCompare(b.context);
      }) : [];
    list.replaceChildren();
    matches.forEach((item, index) => {
      const option = document.createElement("li");
      option.id = `df-search-option-${index}`;
      option.setAttribute("role", "option");
      const name = document.createElement("strong");
      name.textContent = item.name;
      const context = document.createElement("span");
      context.className = "size-h6 color-subdue";
      context.textContent = item.context;
      option.append(name, context);
      option.addEventListener("mousedown", (event) => event.preventDefault());
      option.addEventListener("click", () => select(item));
      list.append(option);
    });
    setActive(previous ? matches.findIndex((item) => item.id === previous.id && item.slug === previous.slug) : -1);
    const loading = [...pages.values()].some((page) => page.loading);
    const unavailable = [...pages.values()].filter((page) => page.error).map((page) => page.label);
    status.textContent = [
      loading ? "Loading dashboard content…" : matches.length ? `${matches.length} matches` : "No matching dashboard content.",
      unavailable.length ? `Unavailable: ${unavailable.join(", ")}. Available content is still searchable.` : "",
    ].filter(Boolean).join(" ");
    retry.hidden = !unavailable.length || loading;
    list.setAttribute("aria-busy", String(loading));
  }

  function select(item) {
    open = false;
    render();
    const hash = `#${encodeURIComponent(item.id)}`;
    if (item.slug === currentPage) {
      if (!document.getElementById(item.id)) {
        // A retry can supply content missing from the current rendered page.
        location.hash = hash;
        location.reload();
        return;
      }
      if (location.hash === hash) highlightTarget();
      else location.hash = hash;
    } else location.assign(`/${item.slug}${hash}`);
  }

  function highlightTarget(scroll = true) {
    if (scroll && !document.body.classList.contains("page-columns-transitioned")) return;
    let id;
    try { id = decodeURIComponent(location.hash.slice(1)); } catch { return; }
    if (!id.startsWith("df-")) return;
    const card = document.getElementById(id);
    if (!card?.matches("[data-df-search]")) return;
    if (scroll) {
      const column = card.closest(".page-column");
      if (column) {
        const index = [...column.parentElement.children].indexOf(column);
        const choice = document.querySelector(`.mobile-navigation-input[value="${index}"]`);
        if (choice && !choice.checked) choice.click();
      }
      // Use native tab/toggle handlers so their internal state stays in sync.
      const tabs = [];
      for (let ancestor = card.parentElement; ancestor; ancestor = ancestor.parentElement) {
        if (ancestor.matches("[role=tabpanel]")) tabs.unshift(ancestor);
        if (ancestor.matches("details")) ancestor.open = true;
      }
      tabs.forEach((tab) => {
        if (tab.getAttribute("aria-hidden") === "true") document.getElementById(tab.getAttribute("aria-labelledby"))?.click();
      });
      for (let ancestor = card.parentElement; ancestor; ancestor = ancestor.parentElement) {
        if (!ancestor.matches(".collapsible-container") || ancestor.classList.contains("container-expanded")) continue;
        const toggle = ancestor.nextElementSibling;
        if (toggle?.matches(".expand-toggle-button")) toggle.click();
        else ancestor.classList.add("container-expanded");
      }
    }
    document.querySelectorAll(".df-search-target").forEach((element) => element.classList.remove("df-search-target"));
    card.classList.add("df-search-target");
    card.tabIndex = -1;
    if (scroll) {
      card.scrollIntoView({
        block: card.getBoundingClientRect().height > innerHeight - 48 ? "start" : "center",
        behavior: "instant",
      });
      card.focus({ preventScroll: true });
    }
  }

  function initialize() {
    input = document.getElementById("df-service-query");
    if (!input) return false;
    panel = document.querySelector(".df-search-panel");
    list = document.getElementById("df-service-results");
    status = document.getElementById("df-service-search-status");
    retry = document.querySelector(".df-search-retry");
    if (pages.has(currentPage)) indexContent(document, currentPage);
    // Glance finishes its layout transition after inserting the content.
    if (document.body.classList.contains("page-columns-transitioned")) highlightTarget();
    else {
      const ready = new MutationObserver(() => {
        if (!document.body.classList.contains("page-columns-transitioned")) return;
        ready.disconnect();
        highlightTarget();
      });
      ready.observe(document.body, { attributes: true, attributeFilter: ["class"] });
    }
    input.addEventListener("input", () => { open = true; render(); if (input.value.trim()) ensureIndex(); });
    input.addEventListener("focus", () => { open = true; render(); if (input.value.trim()) ensureIndex(); });
    input.addEventListener("keydown", (event) => {
      if (event.key === "Escape") { open = false; render(); return; }
      if (["ArrowDown", "ArrowUp"].includes(event.key)) {
        event.preventDefault();
        open = true;
        render();
        if (input.value.trim()) ensureIndex();
        if (matches.length) setActive((active + (event.key === "ArrowDown" ? 1 : active < 0 ? 0 : -1) + matches.length) % matches.length);
      } else if (event.key === "Enter" && !panel.hidden && matches.length) {
        event.preventDefault();
        select(matches[active < 0 ? 0 : active]);
      }
    });
    retry.addEventListener("click", () => ensureIndex(true));
    document.addEventListener("click", (event) => {
      if (!event.target.closest(".df-search")) { open = false; render(); }
    });
    document.addEventListener("focusin", (event) => {
      if (!event.target.closest(".df-search")) { open = false; render(); }
    });
    const rebuilt = () => {
      indexContent(document, currentPage);
      highlightTarget(false);
      render();
    };
    document.addEventListener("df:monitoring-refreshed", rebuilt);
    document.addEventListener("df:home-refreshed", rebuilt);
    window.addEventListener("hashchange", () => highlightTarget());
    return true;
  }

  // Glance inserts the full page asynchronously, after deferred scripts execute.
  if (!initialize()) {
    const observer = new MutationObserver(() => { if (initialize()) observer.disconnect(); });
    observer.observe(document.body, { childList: true, subtree: true });
  }
})();
