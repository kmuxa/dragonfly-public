// Glance's cache controls requests, not updates to an already-open page.
// Refresh monitoring content, preserving navigation, theme and scroll position.
(() => {
  const page = location.pathname.replace(/\/$/, "");
  if (!["/muxaase", "/services"].includes(page)) return;
  const interval = page === "/services" ? 300_000 : 60_000;
  const selector = page === "/services" ? ".df-provider-section" : ".df-environment";
  // Muxaase has Live, Staging and Others tabs; replacing only their interiors keeps the selected tab.
  const expected = page === "/services" ? 2 : 3;
  let lastRefresh = Date.now();
  let refreshing = false;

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

  async function refresh() {
    if (document.hidden || refreshing || Date.now() - lastRefresh < interval) return;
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
      current.forEach((element, index) => element.replaceWith(next[index]));
      if (status) status.textContent = "";
      document.dispatchEvent(new Event("df:monitoring-refreshed"));
    } catch {
      if (status) status.textContent = "Refresh unavailable · showing previous measurements. Reload to retry or sign in.";
    } finally {
      updateTimes();
      refreshing = false;
    }
  }

  setInterval(refresh, interval);
  document.addEventListener("visibilitychange", refresh);
})();
