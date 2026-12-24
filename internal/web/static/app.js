"use strict";
// Every page works without this script. It adds search suggestions, saving
// without leaving the page, the PDF viewer and keyboard shortcuts.
(() => {
  const $ = (q, r = document) => r.querySelector(q), $$ = (q, r = document) => [...r.querySelectorAll(q)];
  const root = document.documentElement, main = $("main");
  const narrow = () => innerWidth <= 760;
  const typing = () => /^(INPUT|TEXTAREA|SELECT)$/.test(document.activeElement?.tagName || "");
  const path = (u) => new URL(u, location.href).pathname;

  // Theme, kept in a cookie so the server sends the right one first time.
  const isDark = () => { const t = root.dataset.theme; return t === "dark" || t === "oled" || (t === "system" && matchMedia("(prefers-color-scheme:dark)").matches); };
  const marks = () => $$("[data-th]").forEach(b => b.setAttribute("aria-pressed", b.dataset.th === root.dataset.theme));
  const setTheme = (t) => { root.dataset.theme = t; document.cookie = `vk_theme=${t};path=/;max-age=31536000;samesite=lax`; marks(); };

  let toastTimer;
  const toast = (t, bad) => {
    $(".toast")?.remove();
    const d = document.createElement("div");
    d.className = "toast" + (bad ? " bad" : ""); d.role = bad ? "alert" : "status"; d.textContent = t;
    document.body.append(d);
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => d.remove(), bad ? 6000 : 2400);
  };
  const store = (k, v) => { try { return v === undefined ? JSON.parse(localStorage.getItem(k)) : localStorage.setItem(k, JSON.stringify(v)); } catch { return null; } };

  // The browser writes a date its own way, so the label says it in words.
  const written = (i) => {
    const l = i.closest("label");
    if (!l || l.closest(".set")) return;
    let e = $("em", l);
    if (!e) { e = document.createElement("em"); i.before(e); }
    e.textContent = i.value ? new Date(i.value + "T00:00").toLocaleDateString("en-GB", { day: "numeric", month: "short", year: "numeric" }) : "";
  };
  const rows = (r) => $$("select[data-kind]", r).forEach(k => { const d = $("[data-rows]", k.form); if (d) d.hidden = k.value !== "listing"; });
  // The words that were searched for, marked in a page of plain text.
  const markWords = (box) => {
    const words = box.dataset.q.replace(/\b\w+:\S+/g, " ").match(/[\p{L}\p{M}\p{N}]{2,}/gu);
    if (!words) return;
    const re = new RegExp(`(${[...new Set(words)].sort((a, b) => b.length - a.length).join("|")})`, "giu"), walk = document.createTreeWalker(box, NodeFilter.SHOW_TEXT), all = [];
    while (walk.nextNode()) all.push(walk.currentNode);
    all.forEach(n => {
      const parts = n.data.split(re);
      if (parts.length > 1) n.replaceWith(...parts.map((t, i) => { if (!(i % 2)) return t; const m = document.createElement("mark"); m.textContent = t; return m; }));
    });
  };

  // What was read lately stays in this browser. Client notices never go in.
  const remember = () => {
    const t = main?.dataset.read;
    if (!t) return;
    const u = location.pathname + location.search.replace(/[?&](q|page)=[^&]*/g, "").replace(/^&/, "?");
    store("vk-read", [{ u, t, n: main.dataset.kind || "" }, ...(store("vk-read") || []).filter(o => path(o.u) !== location.pathname)].slice(0, 12));
  };
  const recall = () => {
    const box = $("[data-recent]"), list = (store("vk-read") || []).slice(0, 5);
    if (!box || !list.length) return;
    const s = document.createElement("span"); s.textContent = "You were reading";
    box.replaceChildren(s, ...list.map(o => { const a = document.createElement("a"); a.textContent = a.title = o.t; a.href = o.u; return a; }));
  };

  // Forms that change one part of a page, such as Save and your notes.
  async function part(url, body, holder) {
    const r = await fetch(url, { method: "POST", body, headers: { "X-Part": "1" } });
    if (r.redirected && path(r.url) === "/login") return void (location.href = "/login?next=" + encodeURIComponent(location.pathname + location.search));
    if (!r.ok) throw new Error(r.status);
    const box = document.createElement("template");
    box.innerHTML = await r.text();
    const el = box.content.firstElementChild;
    holder.replaceWith(el);
    el.dispatchEvent(new CustomEvent("vk:part", { bubbles: true }));
    return el;
  }

  let viewer;
  const hashTo = () => {
    const t = location.hash.length > 1 && document.getElementById(decodeURIComponent(location.hash.slice(1)));
    if (!t) return;
    let hid = false;
    for (let d = t.closest("details"); d; d = d.parentElement.closest("details")) if (!d.open) hid = d.open = true;
    if (t.matches("details")) t.open = true;
    if (hid) t.scrollIntoView({ block: "center" });
  };

  document.addEventListener("click", async (e) => {
    const at = (q) => e.target.closest(q);
    $$(".menu[open],.drop-m[open]").forEach(m => m.contains(e.target) || (m.open = false));
    const t = at("[data-th]");
    if (t) return setTheme(t.dataset.th);
    if (at("[data-toggle-theme]")) return setTheme(isDark() ? "light" : "dark");
    if (at("[data-cmd-open]") && !e.ctrlKey && !e.metaKey && !e.shiftKey) { e.preventDefault(); return openCmd(); }
    const c = at("[data-copy]");
    if (c) {
      try { await navigator.clipboard.writeText(c.dataset.copy.trim()); toast("Copied"); }
      catch { prompt("Copy this:", c.dataset.copy.trim()); }
      return;
    }
    const cl = at("[data-clear]");
    if (cl) { const q = $("input", cl.form); q.value = ""; q.focus(); return; }
    const ask = at("[data-confirm]");
    if (ask && !confirm(ask.dataset.confirm)) return e.preventDefault();
    const go = at("[data-goto]");
    if (go && viewer) { e.preventDefault(); (await viewer)?.go(+go.dataset.goto); }
  });
  document.addEventListener("change", (e) => {
    const x = e.target;
    if (x.type === "date") written(x);
    if (x.matches("select[data-kind]")) rows(x.form);
    if (x.type === "file") {
      const d = x.closest(".drop"), f = [...x.files].map(f => f.name).join(", ");
      if (d) { d.classList.toggle("got", !!f); const s = $("[data-file]", d); s.dataset.was ??= s.textContent; s.textContent = f || s.dataset.was; }
    }
    if (x.matches("[data-submit]")) x.form.requestSubmit();
  });
  for (const [ev, on] of [["dragover", 1], ["dragleave", 0], ["drop", 0]]) document.addEventListener(ev, e => e.target.closest?.(".drop")?.classList.toggle("over", !!on));

  document.addEventListener("submit", (e) => {
    const f = e.target;
    if (f.getAttribute("action") === "/logout") { try { localStorage.removeItem("vk-read"); } catch { } }
    if (e.defaultPrevented) return;
    const by = e.submitter?.name ? e.submitter : null, holder = f.closest("[data-part]");
    if (holder) {
      e.preventDefault();
      return void part(f.getAttribute("action"), new URLSearchParams(new FormData(f, by)), holder).catch(() => toast("That was not saved. Try again.", true));
    }
    if (f.method === "get") {   // leave out what was not filled in, so addresses stay short
      const off = [...f.elements].filter(x => x.name && x.value === "" && !x.disabled);
      off.forEach(x => x.disabled = true);
      setTimeout(() => off.forEach(x => x.disabled = false));
      return;
    }
    if (f.dataset.sent) return e.preventDefault();   // pressed twice
    f.dataset.sent = 1;
    try { sessionStorage.setItem("vk-at", JSON.stringify([location.pathname, scrollY])); } catch { }
  });
  addEventListener("pageshow", () => $$("form[data-sent]").forEach(f => delete f.dataset.sent));

  let dirty = false;
  document.addEventListener("input", (e) => {
    const x = e.target;
    if (x.form && !x.matches("[data-suggest],[data-filter]")) dirty = true;
    if (x.matches("[data-filter]")) {
      const q = x.value.trim().toLowerCase();
      $$("section", main).forEach(s => { let n = 0; $$(".toc>li", s).forEach(li => { const num = $(".no", li).textContent.toLowerCase(); n += !(li.hidden = !!q && !(/^\d/.test(q) ? num.startsWith(q) : li.textContent.toLowerCase().includes(q))); }); s.hidden = !n; });
    }
    if (x.matches("[data-suggest]")) suggest(x);
  });

  // Suggestions under the search field.
  let sugT, sugC;
  const shut = () => { clearTimeout(sugT); sugC?.abort(); $$(".sug").forEach(s => { s.hidden = true; s.replaceChildren(); $("[data-suggest]", s.parentElement)?.setAttribute("aria-expanded", "false"); }); };
  const suggest = (q) => {
    clearTimeout(sugT); sugC?.abort();
    const box = $(".sug", q.form), v = q.value.trim();
    if (v.length < 2) return shut();
    sugT = setTimeout(async () => {
      sugC = new AbortController();
      try {
        const r = await fetch("/api/suggest?q=" + encodeURIComponent(v), { signal: sugC.signal });
        if (!r.ok || r.redirected || document.activeElement !== q) return;
        box.innerHTML = await r.text(); box.hidden = !box.children.length; q.setAttribute("aria-expanded", String(!box.hidden));
      } catch { }
    }, 130);
  };
  document.addEventListener("focusout", (e) => { if (e.target.matches?.("[data-suggest]") && !e.relatedTarget?.closest?.(".sug")) setTimeout(shut, 160); });

  // The command menu: any page here, what was read lately, and every document.
  const cmd = $("#cmd"), cmdIn = cmd && $("input", cmd), cmdList = cmd && $("#cmd-list");
  const goes = cmd ? $$("#rail a").map(a => ({ t: [...a.childNodes].filter(n => n.nodeName !== "B").map(n => n.textContent).join("").trim(), u: a.getAttribute("href"), i: $(".i", a)?.outerHTML || "" })).filter((x, i, l) => l.findIndex(y => y.u === x.u) === i) : [];
  goes.push({ t: "Switch between light and dark", f: () => setTheme(isDark() ? "light" : "dark"), i: $("[data-toggle-theme] .i")?.outerHTML || "" });
  const [homeI, readI] = cmd ? [...$("template", cmd).content.children].map(x => x.outerHTML) : [];
  goes.forEach(x => { x.i ||= homeI; });
  let cmdC, cmdT;
  const pick = (n) => { const l = $$("a", cmdList); l.forEach((a, k) => { a.classList.toggle("at", k === n); a.setAttribute("aria-selected", k === n); }); l[n]?.scrollIntoView({ block: "nearest" }); };
  const line = (x) => { const a = document.createElement("a"); a.role = "option"; a.href = x.u || "#"; a.innerHTML = (x.i || "") + "<span></span>" + (x.s ? "<small></small>" : ""); $("span", a).textContent = x.t; if (x.s) $("small", a).textContent = x.s; if (x.f) a.onclick = (e) => { e.preventDefault(); x.f(); cmd.close(); }; return a; };
  const heading = (t) => { const h = document.createElement("h2"); h.textContent = t; return h; };
  const fill = () => {
    clearTimeout(cmdT); cmdC?.abort();
    const v = cmdIn.value.trim(), low = v.toLowerCase();
    const found = goes.filter(x => !low || x.t.toLowerCase().split(/\s+/).some(w => w.startsWith(low)) || x.t.toLowerCase().startsWith(low));
    const read = v ? [] : (store("vk-read") || []).slice(0, 4).map(o => ({ t: o.t, u: o.u, s: o.n, i: readI }));
    const draw = (docs) => {
      const out = [];
      if (docs?.length) out.push(heading("Documents"), ...docs);
      if (read.length) out.push(heading("You were reading"), ...read.map(line));
      if (found.length) out.push(heading("Go to"), ...found.map(line));
      cmdList.replaceChildren(...out); pick(0);
    };
    if (v.length < 2) return draw();
    const all = line({ t: `Search everything for ${v}`, u: "/search?q=" + encodeURIComponent(v), i: $("form .i", cmd).outerHTML });
    if (!$("a", cmdList) || !cmdList.dataset.v) draw([all]);
    cmdT = setTimeout(async () => {
      cmdC = new AbortController();
      try {
        const r = await fetch("/api/suggest?q=" + encodeURIComponent(v), { signal: cmdC.signal });
        const box = document.createElement("template");
        if (r.ok && !r.redirected) box.innerHTML = await r.text();
        cmdList.dataset.v = v;
        draw([...$$("a:not(.all)", box.content), all]);
      } catch (e) { if (e.name !== "AbortError") draw([all]); }
    }, 110);
  };
  const openCmd = () => {
    if (!cmd?.showModal) return void (location.href = "/search");
    if (cmd.open) return cmd.close();
    $("#rail")?.matches(":popover-open") && $("#rail").hidePopover();
    cmdIn.value = ""; delete cmdList.dataset.v; fill(); cmd.showModal(); cmdIn.focus();
  };
  if (cmd) {
    cmdIn.addEventListener("input", fill);
    cmd.addEventListener("click", e => { if (e.target === cmd) cmd.close(); });
    cmdList.addEventListener("pointermove", e => { const a = e.target.closest("a"); if (a && !a.matches(".at")) pick($$("a", cmdList).indexOf(a)); });
    cmd.addEventListener("keydown", e => {
      const l = $$("a", cmdList), n = l.findIndex(a => a.matches(".at"));
      if (e.key === "ArrowDown" || e.key === "ArrowUp") { e.preventDefault(); pick((n + (e.key === "ArrowDown" ? 1 : -1) + l.length) % l.length); }
      if (e.key === "Enter" && l[n]) { e.preventDefault(); l[n].click(); }
    });
    if (/Mac|iPhone|iPad/.test(navigator.platform)) $$("[data-mod]").forEach(k => k.textContent = "\u2318 K");
  }
  // "/" goes to the search field of this page when it has one.
  const toSearch = () => { const s = $$("main [data-suggest]").find(x => x.offsetParent); s ? s.select() : openCmd(); };
  document.addEventListener("keydown", (e) => {
    const q = e.target.matches?.("[data-suggest]") ? e.target : null, list = q ? $$(".sug a", q.form) : [];
    if (list.length) {
      const at = list.findIndex(a => a.classList.contains("at"));
      if (e.key === "ArrowDown" || e.key === "ArrowUp") {
        e.preventDefault();
        const n = (at + (e.key === "ArrowDown" ? 1 : -1) + list.length + 1) % (list.length + 1);
        list.forEach((a, k) => { a.classList.toggle("at", k === n); a.setAttribute("aria-selected", k === n); });
        list[n]?.scrollIntoView({ block: "nearest" });
        return;
      }
      if (e.key === "Enter" && at >= 0) { e.preventDefault(); return list[at].click(); }
      if (e.key === "Escape") { e.preventDefault(); return shut(); }
    }
    if ((e.metaKey || e.ctrlKey) && !e.shiftKey && !e.altKey && e.key.toLowerCase() === "k") { e.preventDefault(); return cmd ? openCmd() : undefined; }
    if (e.metaKey || e.ctrlKey || e.altKey || e.defaultPrevented) return;
    if (e.key === "Escape") {
      if (cmd?.open) return;
      const m = $(".menu[open],.drop-m[open]");
      if (m) { m.open = false; return $("summary", m).focus(); }
      if (typing()) document.activeElement.blur();
      return;
    }
    if (typing()) return;
    if (e.key === "/" && main) { e.preventDefault(); return toSearch(); }
    if (e.key === "j" || e.key === "k") {
      const a = $$(".hit .t,.it .t a").filter(x => x.offsetParent), n = a.indexOf(document.activeElement) + (e.key === "j" ? 1 : -1);
      a[Math.max(0, Math.min(a.length - 1, n))]?.focus();
    }
  });

  // A page that is still working asks for itself again.
  const again = () => {
    const s = +main?.dataset.refresh;
    if (!s) return;
    setTimeout(async () => {
      if (!document.hidden && !dirty) try {
        const r = await fetch(location.href), next = r.ok && !r.redirected && $("main", new DOMParser().parseFromString(await r.text(), "text/html"));
        if (next) { main.replaceChildren(...next.childNodes); next.dataset.refresh ? main.dataset.refresh = next.dataset.refresh : delete main.dataset.refresh; }
      } catch { }
      again();
    }, s * 1000);
  };

  // Not every browser sizes a list to what is chosen in it.
  if (!CSS.supports("field-sizing", "content")) {
    const pen = document.createElement("canvas").getContext("2d");
    $$(".chips select").forEach(x => { const c = getComputedStyle(x); pen.font = `${c.fontWeight} ${c.fontSize} ${c.fontFamily}`; x.style.width = Math.ceil(pen.measureText(x.selectedOptions[0]?.text || "").width + 41) + "px"; });
  }
  marks(); rows(document);
  $$("input[type=date]").forEach(written);
  $$(".law[data-q]").forEach(markWords);
  remember(); recall(); hashTo(); again();
  addEventListener("hashchange", hashTo);
  // After a form is sent the page stays where it was, and says what happened there.
  try {
    const [p, y] = JSON.parse(sessionStorage.getItem("vk-at")) || [];
    sessionStorage.removeItem("vk-at");
    const m = $("[data-flash]");
    if (p === location.pathname && y > 160 && !location.hash) { scrollTo(0, y); if (m) toast(m.textContent, m.classList.contains("bad")); }
  } catch { }
  const doc = $(".doc[data-viewer]");
  if (doc) viewer = import(doc.dataset.viewer).then(m => m.mount(doc, { toast, part, narrow })).catch(e => { console.warn(e); $(".pages", doc).textContent = "This PDF cannot be shown here. Use Download instead."; });
})();
