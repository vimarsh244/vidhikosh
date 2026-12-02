"use strict";
(() => {
  const $ = (s, r = document) => r.querySelector(s), $$ = (s, r = document) => [...r.querySelectorAll(s)];
  const typing = () => /^(INPUT|TEXTAREA|SELECT)$/.test(document.activeElement?.tagName || "") || document.activeElement?.isContentEditable;

  // Theme, kept in a cookie so the server sends the right one first time.
  const marks = () => $$("[data-set-theme]").forEach(b => b.setAttribute("aria-pressed", b.dataset.setTheme === document.documentElement.dataset.theme));
  const isDark = () => { const t = document.documentElement.dataset.theme; return t === "dark" || t === "oled" || (t === "system" && matchMedia("(prefers-color-scheme:dark)").matches); };
  const setTheme = (t) => {
    document.documentElement.dataset.theme = t;
    document.cookie = `vk_theme=${t};path=/;max-age=31536000;samesite=lax`;
    marks();
  };
  marks();

  let toastTimer;
  window.toast = (t) => {
    $(".toast")?.remove();
    const d = document.createElement("div");
    d.className = "toast"; d.role = "status"; d.textContent = t;
    document.body.append(d);
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => d.remove(), 2200);
  };

  document.addEventListener("click", async (e) => {
    const t = e.target.closest("[data-set-theme]");
    if (t) return setTheme(t.dataset.setTheme);
    if (e.target.closest("[data-toggle-theme]")) return setTheme(isDark() ? "light" : "dark");
    const c = e.target.closest("[data-copy]");
    if (c) {
      try { await navigator.clipboard.writeText(c.dataset.copy); toast("Copied"); }
      catch { prompt("Copy this:", c.dataset.copy); }
      return;
    }
    const q = e.target.closest("[data-confirm]");
    if (q && !confirm(q.dataset.confirm)) e.preventDefault();
    if (!e.target.closest(".menu")) $$(".menu[open]").forEach(m => m.open = false);
  });
  document.addEventListener("change", (e) => { if (e.target.matches("[data-submit]")) e.target.form.requestSubmit(); });

  // Search box: arrow keys move through suggestions.
  const q = $("#q"), sug = $("#suggest");
  q?.addEventListener("keydown", (e) => {
    const items = $$("a", sug);
    const at = items.findIndex(a => a.classList.contains("on"));
    if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      if (!items.length) return;
      e.preventDefault();
      const n = (at + (e.key === "ArrowDown" ? 1 : -1) + items.length + 1) % (items.length + 1);
      items.forEach((a, i) => a.classList.toggle("on", i === n));
      items[n]?.scrollIntoView({ block: "nearest" });
    } else if (e.key === "Enter" && at >= 0) {
      e.preventDefault(); location.href = items[at].href;
    } else if (e.key === "Escape") { sug.replaceChildren(); q.blur(); }
  });

  // Filters start closed on phones.
  if (innerWidth <= 860) $$(".facets .fold").forEach(d => d.open = false);

  // Results: j and k move, the pane previews.
  const pane = $("#pane");
  let cur = -1, ctl;
  const hits = () => $$(".hit, .rows .row");
  async function show(el) {
    if (!pane || !el?.matches(".hit") || getComputedStyle(pane).display === "none") return;
    ctl?.abort(); ctl = new AbortController();
    const u = new URL("/preview/" + el.dataset.doc, location.href);
    const qv = new URLSearchParams(location.search).get("q");
    if (qv) u.searchParams.set("q", qv);
    if (el.dataset.page > 0) u.searchParams.set("page", el.dataset.page);
    if (el.dataset.file) u.searchParams.set("file", el.dataset.file);
    try {
      const r = await fetch(u, { signal: ctl.signal });
      if (r.ok) { pane.innerHTML = await r.text(); pane.scrollTop = 0; }
    } catch { }
  }
  function move(n) {
    const h = hits();
    if (!h.length) return;
    cur = Math.max(0, Math.min(h.length - 1, n));
    h.forEach((x, i) => x.classList.toggle("on", i === cur));
    h[cur].scrollIntoView({ block: "nearest" });
    show(h[cur]);
  }
  let hov;
  document.addEventListener("mouseover", (e) => {
    const h = e.target.closest(".hit");
    if (!h || !pane) return;
    clearTimeout(hov);
    hov = setTimeout(() => move(hits().indexOf(h)), 180);
  });
  if (pane && hits().length) move(0);

  document.addEventListener("keydown", (e) => {
    if (e.ctrlKey || e.metaKey || e.altKey) {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k" && q) { e.preventDefault(); q.focus(); q.select(); }
      return;
    }
    if (typing()) return;
    if (e.key === "/" && q) { e.preventDefault(); q.focus(); q.select(); }
    else if (e.key === "j") move(cur + 1);
    else if (e.key === "k") move(cur - 1);
    else if ((e.key === "Enter" || e.key === "o") && cur >= 0 && (document.activeElement === document.body || document.activeElement?.id === "main")) hits()[cur]?.querySelector("a")?.click();
    else if (e.key === "g") { const on = (x) => { document.removeEventListener("keydown", on, true); if (x.key === "h") location.href = "/"; if (x.key === "s") location.href = "/search"; }; document.addEventListener("keydown", on, true); }
  });

  document.addEventListener("htmx:responseError", () => toast("That did not work. Try again."));
})();
