// Pointing at a small chart shows its value then, one sample a minute.
(() => {
  let shown = null;
  const units = { cpu: "%", heat: " °C" };
  function size(bytes) {
    let n = bytes, unit = 0;
    while (n >= 1024 && unit < 4) { n /= 1024; unit++; }
    return [n >= 10 ? n.toFixed(0) : n.toFixed(1), ` ${["B", "KiB", "MiB", "GiB", "TiB"][unit]}`];
  }
  function clear() {
    if (shown) shown.value.innerHTML = shown.before;
    shown = null;
  }
  document.addEventListener("pointermove", (event) => {
    const chart = event.target.closest?.("svg.df-spark");
    if (!chart) { clear(); return; }
    const value = chart.closest("[data-df-chart]")?.querySelector("[data-df-value]");
    if (!value) return;
    if (shown?.value !== value) { clear(); shown = { value, before: value.innerHTML }; }
    const values = chart.dataset.values.split(",").map(Number);
    const box = chart.getBoundingClientRect();
    const index = Math.max(0, Math.min(values.length - 1, Math.round((event.clientX - box.left) / box.width * (values.length - 1))));
    const kind = value.dataset.kind;
    const [number, unit] = kind === "ram" ? size(values[index]) : [values[index].toFixed(kind === "cpu" ? 1 : 0), units[kind] || ""];
    const minutes = values.length - 1 - index;
    const note = document.createElement("small");
    note.textContent = `${unit}${minutes ? ` · ${minutes} min ago` : ""}`;
    value.replaceChildren(number, note);
  });
  document.addEventListener("pointerleave", clear);
})();
