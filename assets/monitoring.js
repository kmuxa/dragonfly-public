// Glance's cache controls requests, not updates to an already-open page.
// Refresh monitoring content, preserving navigation, theme and scroll position.
(() => {
  const page = location.pathname.replace(/\/$/, "");
  if (!["/apps", "/platforms"].includes(page)) return;
  const interval = page === "/platforms" ? 300_000 : 60_000;
  const selector = page === "/platforms" ? ".df-provider-section" : ".df-environment";
  // Apps has Live, Staging and Dev tabs; replacing only their interiors keeps the selected tab.
  const expected = page === "/platforms" ? 1 : 3;
  let armed = 0;
  let lastRefresh = Date.now();
  let refreshing = false;
  // The page came with the last measurements while newer ones are on their way:
  // ask again soon, a few times, then leave it to the regular refresh.
  const soon = [2_000, 3_000, 5_000, 10_000, 15_000];
  let asked = 0;
  function followUp() {
    if (!document.querySelector("[data-df-refreshing]")) { asked = 0; return; }
    if (asked < soon.length) setTimeout(() => refresh(true), soon[asked++]);
  }

  function updateTimes() {
    document.querySelectorAll(".df-measurement-time").forEach((element) => {
      const measuredAt = Date.parse(element.title);
      if (!Number.isFinite(measuredAt)) return;
      const minutes = Math.max(1, Math.floor((Date.now() - measuredAt) / 60_000));
      element.textContent = minutes < 60 ? `${minutes}m` : `${Math.floor(minutes / 60)}h`;
      if (Date.now() - measuredAt > 5 * 60_000 && !element.parentElement.querySelector("strong")) {
        const stale = document.createElement("strong");
        stale.textContent = "Stale";
        element.parentElement.append(" · ", stale);
      }
    });
  }

  async function refresh(now = false) {
    if (document.hidden || refreshing || (now !== true && Date.now() - lastRefresh < interval)) return;
    refreshing = true;
    lastRefresh = Date.now();
    const status = document.querySelector(".df-refresh-status");
    try {
      const response = await fetch(`/api/pages${page}/content/`, {
        credentials: "same-origin",
        signal: AbortSignal.timeout(15_000),
      });
      if (!response.ok) throw new Error("Refresh unavailable");
      const content = new DOMParser().parseFromString(await response.text(), "text/html");
      const current = [...document.querySelectorAll(selector)];
      const next = [...content.querySelectorAll(selector)];
      // A login response or widget failure must not silently erase measurements.
      if (current.length !== expected || next.length !== current.length) throw new Error("Incomplete refresh");
      // What you unfolded stays unfolded, and a click you are about to confirm isn't lost.
      if (document.querySelector("[data-df-armed]")) { lastRefresh = 0; return; }
      current.forEach((element, index) => {
        const open = new Map([...element.querySelectorAll("details[data-keep]")].map((d) => [d.dataset.keep, d.open]));
        next[index].querySelectorAll("details[data-keep]").forEach((d) => { if (open.has(d.dataset.keep)) d.open = open.get(d.dataset.keep); });
        element.replaceWith(next[index]);
      });
      if (status) status.textContent = "";
      document.dispatchEvent(new Event("df:monitoring-refreshed"));
    } catch {
      if (status) status.textContent = "Refresh unavailable · showing previous measurements. Reload to retry or sign in.";
    } finally {
      updateTimes();
      refreshing = false;
      followUp();
    }
  }

  // Stopping several parts at once asks first: the button itself becomes the question.
  document.addEventListener("submit", (event) => {
    const form = event.target.closest("[data-df-confirm]");
    if (!form || form.dataset.dfArmed) return;
    event.preventDefault();
    const label = form.querySelector("span");
    const before = label.textContent;
    form.dataset.dfArmed = "1";
    label.textContent = form.dataset.dfConfirm;
    clearTimeout(armed);
    armed = setTimeout(() => { delete form.dataset.dfArmed; label.textContent = before; }, 4_000);
  });

  setInterval(refresh, interval);
  document.addEventListener("visibilitychange", () => refresh());
  const ready = new MutationObserver(() => {
    if (!document.body.classList.contains("page-columns-transitioned")) return;
    ready.disconnect();
    followUp();
  });
  ready.observe(document.body, { attributes: true, attributeFilter: ["class"] });
})();
