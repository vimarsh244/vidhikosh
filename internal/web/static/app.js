"use strict";
// Every page is a sheet. A link opens its page as the next sheet to the right,
// and the address is always that of the last one. Without this script each
// page still works on its own.
(() => {
  const $ = (q, r = document) => r.querySelector(q), $$ = (q, r = document) => [...r.querySelectorAll(q)];
  const root = document.documentElement, desk = $("#s");
  const narrow = () => innerWidth <= 760;
  const typing = () => /^(INPUT|TEXTAREA|SELECT)$/.test(document.activeElement?.tagName || "");
  const path = (u) => new URL(u, location.href).pathname;
  const rel = (u) => { const x = new URL(u, location.href); return x.pathname + x.search; };

  // Theme, kept in a cookie so the server sends the right one first time.
  const isDark = () => { const t = root.dataset.theme; return t === "dark" || t === "oled" || (t === "system" && matchMedia("(prefers-color-scheme:dark)").matches); };
  const marks = (r) => $$("[data-th]", r).forEach(b => b.setAttribute("aria-pressed", b.dataset.th === root.dataset.theme));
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

  // Small helps that a page gets when it arrives.
  const written = (i) => {
    const l = i.closest("label");
    if (!l || l.closest(".set")) return;
    let e = $("em", l);
    if (!e) { e = document.createElement("em"); i.before(e); }
    e.textContent = i.value ? new Date(i.value + "T00:00").toLocaleDateString("en-GB", { day: "numeric", month: "short", year: "numeric" }) : "";
  };
  const rows = (r) => $$("select[data-kind]", r).forEach(k => { const d = $("[data-rows]", k.form); if (d) d.hidden = k.value !== "listing"; });
  const grows = CSS.supports("field-sizing", "content");
  const measure = document.createElement("canvas").getContext("2d");
  const fitSelect = (x) => { if (grows) return; const c = getComputedStyle(x); measure.font = `${c.fontWeight} ${c.fontSize} ${c.fontFamily}`; x.style.width = Math.ceil(measure.measureText(x.selectedOptions[0]?.text || "").width * 1.02 + 4) + "px"; };
  // The words that were searched for, marked in a page of plain text.
  const markWords = (box) => {
    const words = box.dataset.q.replace(/\b\w+:\S+/g, " ").match(/[\p{L}\p{M}\p{N}]{2,}/gu);
    if (!words || box._marked) return;
    box._marked = true;
    const re = new RegExp(`(${[...new Set(words)].sort((a, b) => b.length - a.length).join("|")})`, "giu"), walk = document.createTreeWalker(box, NodeFilter.SHOW_TEXT), all = [];
    while (walk.nextNode()) all.push(walk.currentNode);
    all.forEach(n => {
      const parts = n.data.split(re);
      if (parts.length > 1) n.replaceWith(...parts.map((t, i) => { if (!(i % 2)) return t; const m = document.createElement("mark"); m.textContent = t; return m; }));
    });
  };
  const ready = (el) => {
    $$(".law[data-q]", el).forEach(markWords);
    marks(el); rows(el);
    $$("input[type=date]", el).forEach(written);
    $$(".say select", el).forEach(fitSelect);
    $$("h1", el).forEach(h => h.tabIndex = -1);
    const doc = $(".doc[data-viewer]", el);
    if (doc && !el._viewer) el._viewer = import(doc.dataset.viewer).then(m => m.mount(doc, { toast, part, narrow })).catch(e => { console.warn(e); $(".pages", doc).textContent = "This PDF cannot be shown here. Use Download instead."; });
  };
  const drop = (el) => el._viewer?.then(v => v?.destroy());

  // What was read lately stays in this browser. Client notices never go in.
  const remember = (x) => {
    if (!/^\/(d\/\d+\/[^/]*|acts\/[^/]+\/[^/]+|compare)$/.test(path(x.url)) || $(".vh+.look", x.el) || !$("h1", x.el)) return;
    const paper = [...x.el.classList].find(c => /^(white|cream|yellow|pink|green)$/.test(c)) || "white";
    const one = { u: x.url.replace(/[?&](q|page)=[^&]*/g, "").replace(/^([^?]*)&/, "$1?"), t: $(".nm span", x.el).textContent.trim(), n: $(".nm i", x.el).textContent.trim(), p: paper };
    if (path(one.u) === "/compare" && !one.u.includes("?")) return;
    store("vk-read", [one, ...(store("vk-read") || []).filter(o => path(o.u) !== path(one.u) || path(o.u) === "/compare" && o.u !== one.u)].slice(0, 12));
  };
  const recall = (el) => {
    const box = $("[data-recent]", el), list = (store("vk-read") || []).slice(0, 4);
    if (!box || !list.length) return;
    $("ul", box).replaceChildren(...list.map(o => {
      const li = document.createElement("li"); li.className = "r pg";
      li.innerHTML = `<i class="sw"></i><div><a></a></div><span class="f"></span>`;
      li.firstChild.classList.add(o.p); $("a", li).textContent = o.t; $("a", li).href = o.u; $("span", li).textContent = o.n;
      return li;
    }));
    box.hidden = false;
  };

  const say = (el) => $$(".b>.slip[role]", el).map(m => [m.textContent, m.classList.contains("bad")])[0];

  document.addEventListener("click", async (e) => {
    const at = (q) => e.target.closest(q);
    const t = at("[data-th]");
    if (t) return setTheme(t.dataset.th);
    if (at("[data-toggle-theme]")) return setTheme(isDark() ? "light" : "dark");
    const c = at("[data-copy]");
    if (c) {
      try { await navigator.clipboard.writeText(c.dataset.copy.trim()); toast("Copied"); }
      catch { prompt("Copy this:", c.dataset.copy.trim()); }
      return;
    }
    const cl = at("[data-clear]");
    if (cl) { const q = $("input", cl.form); q.value = ""; q.focus(); return; }
    const ask = at("[data-confirm]");
    if (ask && !confirm(ask.dataset.confirm)) e.preventDefault();
  });
  document.addEventListener("change", (e) => {
    const x = e.target;
    if (x.type === "date") written(x);
    if (x.matches("select[data-kind]")) rows(x.form);
    if (x.matches(".say select")) fitSelect(x);
    if (x.type === "file") {
      const d = x.closest(".drop"), f = [...x.files].map(f => f.name).join(", ");
      if (d) { d.classList.toggle("got", !!f); const s = $("[data-file]", d); s.dataset.was ??= s.textContent; s.textContent = f || s.dataset.was; }
    }
    if (x.matches("[data-submit]")) x.form.requestSubmit();
  });
  for (const [ev, on] of [["dragover", 1], ["dragleave", 0], ["drop", 0]]) document.addEventListener(ev, e => e.target.closest?.(".drop")?.classList.toggle("over", !!on));

  // Forms that change one part of a page, such as Save and your notes.
  async function part(url, body, holder) {
    const r = await fetch(url, { method: "POST", body, headers: { "X-Part": "1" } });
    if (r.redirected && path(r.url) === "/login") return void (location.href = "/login?next=" + encodeURIComponent(location.pathname + location.search));
    if (!r.ok) throw new Error(r.status);
    const box = document.createElement("template");
    box.innerHTML = await r.text();
    const el = box.content.firstElementChild;
    holder.replaceWith(el);
    cache.clear(); early.clear();
    el.dispatchEvent(new CustomEvent("vk:part", { bubbles: true }));
    return el;
  }
  const cache = new Map(), early = new Map();

  if (!desk) { ready(document.body); document.addEventListener("submit", e => { if (e.target.closest("[data-full]")) return; }); return; }

  // ---- the desk
  let stack = [], turn = 0;
  history.scrollRestoration = "manual";

  const take = (doc) => {
    const el = doc.querySelector("#s>.sheet");
    if (!el) return null;
    el.removeAttribute("id");
    return document.adoptNode(el);
  };
  // A page is fetched while the pointer rests on its link, so by the click most
  // of the wait is over. Only pages that stay the same however often they are
  // read, and only for a moment. Searches are left out: the server remembers those.
  const calm = /^\/(|calendar|hsn|index|laws|laws\/[^/]+|sources|acts\/.+|d\/\d+\/(?!edit$)[^/]+)$/;
  const came = async (url) => { const r = early.get(url); early.delete(url); return r && await r; };
  const ahead = (a) => {
    const u = rel(a.href);
    if (a.origin !== location.origin || !calm.test(a.pathname) || early.has(u) || cache.has(u) || stack.some(x => x.url === u) || navigator.connection?.saveData) return;
    early.set(u, fetch(u, { headers: { Purpose: "prefetch" } }).then(r => r.ok ? r : null, () => null));
    setTimeout(() => early.delete(u), 15000);
  };
  let rest;
  for (const ev of ["pointerover", "pointerdown", "pointercancel"]) document.addEventListener(ev, (e) => {
    const a = e.target.closest?.("a[href]"), press = ev === "pointerdown";
    if (press && e.pointerType !== "mouse") return; // it may be the start of a scroll
    clearTimeout(rest);
    if (a && ev !== "pointercancel" && e.button < 1) rest = setTimeout(ahead, press ? 0 : 70, a);
  });

  // get fetches a page and takes its sheet. Anything that is not a sheet, such
  // as the sign-in page, is opened the plain way.
  async function get(url, init) {
    clearTimeout(rest);
    const r = (!init && await came(url)) || await fetch(url, init);
    const final = rel(r.url || url);
    if (path(final) === "/login") { location.href = init ? "/login?next=" + encodeURIComponent(location.pathname + location.search) : final; return new Promise(() => { }); }
    if (!(r.headers.get("content-type") || "").includes("text/html")) { if (init) throw new Error("not a page"); location.href = url; return new Promise(() => { }); }
    const doc = new DOMParser().parseFromString(await r.text(), "text/html"), el = take(doc);
    if (!el) { location.href = final; return new Promise(() => { }); }
    return { url: final, el, title: doc.title };
  }
  const busy = (on) => { clearTimeout(busy.t); if (on) busy.t = setTimeout(() => root.classList.add("busy"), 160); else root.classList.remove("busy"); };
  async function run(f) {
    const me = ++turn;
    busy(true);
    try { await f(() => me === turn); }
    catch (e) { console.warn(e); toast("That did not work. Check the connection and try again.", true); }
    finally { if (me === turn) busy(false); }
  }

  const put = (x) => {   // keep a closed sheet for going back
    x.top = $(".b", x.el)?.scrollTop || 0;
    x.el.remove(); x.el.classList.remove("new");
    cache.delete(x.url); cache.set(x.url, x);
    if (cache.size > 12) { const [k, old] = cache.entries().next().value; cache.delete(k); if (!stack.includes(old)) drop(old.el); }
  };
  const reuse = (url) => { const x = cache.get(url); if (x) cache.delete(url); return x; };

  // draw makes the page match the stack.
  function draw(next, { quiet, fresh, focus = true } = {}) {
    const old = stack;
    stack = next;
    old.filter(x => !next.includes(x)).forEach(put);
    next.forEach((x, i) => {
      if (desk.children[i] !== x.el) {
        desk.insertBefore(x.el, desk.children[i] || null);
        x.el.classList.toggle("new", !quiet && x === fresh);
        ready(x.el);
        if (x.top) $(".b", x.el).scrollTop = x.top;
        if (path(x.url) === "/") recall(x.el);
      }
      x.el.style.setProperty("--n", i);
      const bk = $(".bk", x.el);
      if (bk && i) bk.textContent = "‹ " + $(".nm span", next[i - 1].el).textContent.trim();
    });
    desk.style.setProperty("--sp", Math.min(52, Math.max(14, innerWidth * .36 / Math.max(1, next.length - 1))) + "px");
    next.forEach((x, i) => {
      const to = next[i + 1]?.url, via = x.via?.isConnected && to && rel(x.via.href) === to ? x.via : null;
      $$(".b a.open", x.el).forEach(a => { a.classList.remove("open"); a.removeAttribute("aria-expanded"); });
      const a = to && (via || $$(".b a[href]", x.el).find(a => a.origin === location.origin && (rel(a.href) === to || a.pathname === path(to))));
      if (a) { a.classList.add("open"); a.setAttribute("aria-expanded", "true"); }
    });
    const last = next.at(-1);
    document.title = last.title;
    $$("#bar a:not(.logo)").forEach(a => a.classList.toggle("on", next.slice(0, 2).some(x => (path(x.url) + "/").startsWith(a.pathname + "/"))));
    slide(quiet);
    if (!quiet && focus) $("h1", last.el)?.focus({ preventScroll: true });
    remember(last); watch();
  }
  const slide = (quiet) => desk.scrollTo({ left: desk.scrollWidth, behavior: quiet ? "instant" : "smooth" });
  const note = (push) => history[push ? "pushState" : "replaceState"]({ stack: stack.map(x => x.url) }, "", stack.at(-1).url + (stack.at(-1).hash || ""));
  const to = (i) => {
    const x = stack[i];
    if (!x) return;
    const before = stack.slice(0, i).reduce((a, x) => a + x.el.offsetWidth, 0);
    desk.scrollTo({ left: narrow() ? before : Math.max(0, before - i * parseFloat(getComputedStyle(desk).getPropertyValue("--sp"))), behavior: "smooth" });
    $("h1", x.el)?.focus({ preventScroll: true });
  };
  const hashTo = (x, h) => {
    const t = h && x.el.querySelector("#" + CSS.escape(decodeURIComponent(h.slice(1))));
    if (!t) return;
    for (let d = t.closest("details"); d; d = d.parentElement.closest("details")) d.open = true;
    if (t.matches(".day")) { $$(".day.at", x.el).forEach(d => d.classList.remove("at")); t.classList.add("at"); }
    t.scrollIntoView({ block: t.matches(".day") ? "center" : "start", behavior: "smooth" });
    desk.scrollTo({ left: desk.scrollWidth });
  };

  // open shows a page beside sheet i, or in place of it when it is the same
  // page asked another way.
  const open = (href, i, via) => run(async (mine) => {
    const u = new URL(href, location.href), want = u.pathname + u.search;
    if (stack[i]) stack[i].via = via;
    if (stack[i + 1]?.url === want) { hashTo(stack[i + 1], u.hash); return to(i + 1); }
    const keep = i >= 0 && path(want) === path(stack[i].url);
    const x = (!keep && reuse(want)) || await get(want);
    if (!mine()) return;
    const same = i >= 0 && path(x.url) === path(stack[i].url);
    const held = same && document.activeElement?.closest(".sheet") === stack[i].el ? document.activeElement.name : "";
    x.hash = u.hash;
    draw([...stack.slice(0, same ? i : i + 1), x], { fresh: same ? null : x, focus: !held });
    if (held) { const f = $(`.b [name="${CSS.escape(held)}"]:not([type=hidden])`, x.el); f?.focus({ preventScroll: true }); if (f?.matches("input:not([type=checkbox],[type=date])")) f.setSelectionRange(f.value.length, f.value.length); }
    note(true);
    if (u.hash) hashTo(x, u.hash);
  });
  // The bar starts again from Today.
  const start = (href) => run(async (mine) => {
    const want = rel(href), home = stack[0].url === "/" ? stack[0] : null;
    if (home && stack[1]?.url === want) { if (stack.length > 2) { draw(stack.slice(0, 2)); note(true); } return to(1); }
    const [a, b] = await Promise.all([home || reuse("/") || get("/"), want === "/" ? null : get(want)]);
    if (!mine()) return;
    draw(b ? [a, b] : [a], { fresh: b });
    note(true);
    if (b && !narrow()) $("[data-suggest]", b.el)?.focus();
  });
  const close = (i) => {
    if (i > 0) { draw(stack.slice(0, i), {}); note(true); return; }
    const up = $(".x", stack[0].el)?.getAttribute("href");
    if (up) run(async (mine) => { const x = reuse(up) || await get(up); if (mine()) { draw([x], { quiet: true }); note(true); $("h1", x.el)?.focus({ preventScroll: true }); } });
  };

  addEventListener("popstate", (e) => run(async (mine) => {
    const urls = e.state?.stack || [location.pathname + location.search];
    const list = await Promise.all(urls.map((u, i) => (stack[i]?.url === u ? stack[i] : reuse(u) || get(u))));
    if (mine()) draw(list, { fresh: null });
  }));

  const plain = /^\/(files|api|auth|static|feeds|metrics|login|logout|oauth|manifest|notices\/f)\b/;
  document.addEventListener("click", (e) => {
    if (e.defaultPrevented) return;
    const x = e.target.closest(".sheet"), i = stack.findIndex(s => s.el === x);
    if (i >= 0 && e.target.closest(".nm")) return to(i);
    const a = e.target.closest("a[href]");
    if (!a || e.button || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || a.target || a.origin !== location.origin || a.closest("[data-full]") || plain.test(a.pathname)) return;
    if (a.matches(".skip")) { e.preventDefault(); $("h1", stack.at(-1).el)?.focus(); return; }
    e.preventDefault();
    if (i < 0) return start(a.href);
    if (a.matches(".x")) return close(i);
    if (a.matches(".bk")) return i ? to(i - 1) : close(0);
    const h = a.getAttribute("href");
    if (h.startsWith("#")) return a.dataset.goto ? stack[i].el._viewer?.then(v => v?.go(+a.dataset.goto)) : hashTo(stack[i], h);
    if (a.pathname === "/" && !a.search) return start("/");
    if (a.hash && a.pathname + a.search === stack[i].url) return hashTo(stack[i], a.hash);
    open(a.href, i, a);
  });

  document.addEventListener("submit", (e) => {
    const f = e.target, i = stack.findIndex(s => s.el.contains(f));
    if (f.getAttribute("action") === "/logout") { try { localStorage.removeItem("vk-read"); } catch { } }
    if (e.defaultPrevented || f.closest("[data-full]") || i < 0) return;
    e.preventDefault();
    shut();
    const url = new URL(f.getAttribute("action") || stack[i].url, location.href), by = e.submitter?.name ? e.submitter : null;
    const data = new FormData(f, by);
    if ((f.getAttribute("method") || "get").toLowerCase() === "get") {
      url.search = "";
      for (const [k, v] of data) if (v !== "") url.searchParams.append(k, v);
      return void open(url.href, i, null);
    }
    const holder = f.closest("[data-part]"), body = f.enctype === "multipart/form-data" ? data : new URLSearchParams(data);
    if (holder) return void part(url.pathname, body, holder).catch(() => toast("That was not saved. Try again.", true));
    run(async (mine) => {
      if (f.dataset.sent) return;
      f.dataset.sent = 1;
      try {
        const from = stack[i], x = await get(url.href, { method: "POST", body });
        cache.forEach(c => drop(c.el)); cache.clear(); early.clear();
        if (!mine()) return;
        const back = stack.findIndex((s, k) => k <= i && path(s.url) === path(x.url));
        const at = back >= 0 ? back : i, msg = say(x.el), top = back === i ? $(".b", from.el).scrollTop : 0;
        const gone = stack.slice(at);
        x.top = top;
        draw([...stack.slice(0, at), x], { fresh: null, focus: !top });
        cache.clear(); gone.forEach(g => drop(g.el));
        note(x.url !== gone[0].url);
        if (top) $(".b", x.el).scrollTop = top;
        if (msg && top > 60) toast(...msg);
        // The sheets to the left may show what has just changed.
        for (const s of stack.slice(0, at)) if (!s.dirty && !$(".doc", s.el)) get(s.url).then(n => {
          if (!stack.includes(s) || s.dirty) return;
          $(".b", s.el).innerHTML = $(".b", n.el).innerHTML; ready(s.el); if (path(s.url) === "/") recall(s.el);
        }).catch(() => { });
      } finally { delete f.dataset.sent; }
    });
  });
  document.addEventListener("input", (e) => {
    const x = stack.find(s => s.el.contains(e.target));
    if (x && e.target.form && !e.target.matches("[data-suggest],[data-filter]")) x.dirty = true;
    if (e.target.matches("[data-filter]")) {
      const q = e.target.value.trim().toLowerCase();
      $$("section", x.el).forEach(s => { let n = 0; $$(".toc>li", s).forEach(li => { const num = $("span", li).textContent.toLowerCase(); n += !(li.hidden = !!q && !(/^\d/.test(q) ? num.startsWith(q) : li.textContent.toLowerCase().includes(q))); }); s.hidden = !n; });
    }
    if (e.target.matches("[data-suggest]")) suggest(e.target);
  });

  // Suggestions under the search line.
  let sugT, sugC;
  const shut = () => { clearTimeout(sugT); sugC?.abort(); $$(".sug").forEach(s => { s.hidden = true; s.replaceChildren(); s.parentElement.querySelector("[data-suggest]")?.setAttribute("aria-expanded", "false"); }); };
  const suggest = (q) => {
    clearTimeout(sugT); sugC?.abort();
    const box = $(".sug", q.form), v = q.value.trim();
    if (v.length < 2) return shut();
    sugT = setTimeout(async () => {
      sugC = new AbortController();
      try {
        const r = await fetch("/api/suggest?q=" + encodeURIComponent(v), { signal: sugC.signal });
        if (!r.ok || document.activeElement !== q) return;
        box.innerHTML = await r.text(); box.hidden = !box.children.length; q.setAttribute("aria-expanded", String(!box.hidden));
      } catch { }
    }, 130);
  };
  document.addEventListener("focusout", (e) => { if (e.target.matches?.("[data-suggest]") && !e.relatedTarget?.closest?.(".sug")) setTimeout(shut, 160); });

  const lastSearch = () => $("[data-suggest]", stack.at(-1).el);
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
      if (e.key === "Enter" && at >= 0) { e.preventDefault(); const a = list[at]; a.click(); shut(); return; }
      if (e.key === "Escape") { e.preventDefault(); return shut(); }
    }
    if ((e.metaKey || e.ctrlKey) && !e.shiftKey && !e.altKey && e.key.toLowerCase() === "k") { e.preventDefault(); const s = lastSearch(); return s ? s.select() : start("/search"); }
    if (e.metaKey || e.ctrlKey || e.altKey || e.defaultPrevented) return;
    if (e.key === "Escape") { if (typing()) return document.activeElement.blur(); if ($(".selbar")) return; if (stack.length > 1) close(stack.length - 1); return; }
    if (typing()) return;
    if (e.key === "/") { e.preventDefault(); const s = lastSearch(); return s ? s.select() : start("/search"); }
    if (e.key === "ArrowLeft" || e.key === "ArrowRight") {
      const i = stack.findIndex(s => s.el.contains(document.activeElement)), n = (i < 0 ? stack.length - 1 : i) + (e.key === "ArrowLeft" ? -1 : 1);
      if (stack[n]) { e.preventDefault(); to(n); }
    }
    if (e.key === "j" || e.key === "k") {
      const el = (stack.find(s => s.el.contains(document.activeElement)) || stack.at(-1)).el, a = $$(":is(.hit,.r.pg) a:first-of-type", el), n = a.indexOf(document.activeElement) + (e.key === "j" ? 1 : -1);
      a[Math.max(0, Math.min(a.length - 1, n))]?.focus();
    }
  });

  // A page that is still working asks for itself again.
  let again;
  const watch = () => {
    clearTimeout(again);
    const x = stack.at(-1), s = +x.el.dataset.refresh;
    if (s) again = setTimeout(async () => {
      if (document.hidden || x.dirty) return watch();
      const n = await get(x.url).catch(() => null);
      if (stack.at(-1) !== x) return;
      if (n) { $(".b", x.el).innerHTML = $(".b", n.el).innerHTML; if (n.el.dataset.refresh) x.el.dataset.refresh = n.el.dataset.refresh; else delete x.el.dataset.refresh; ready(x.el); }
      watch();
    }, s * 1000);
  };
  let rs;
  addEventListener("resize", () => { clearTimeout(rs); rs = setTimeout(() => { desk.style.setProperty("--sp", Math.min(52, Math.max(14, innerWidth * .36 / Math.max(1, stack.length - 1))) + "px"); slide(true); }, 120); });
  document.addEventListener("vk:fit", () => slide());

  // The page as it came is the last sheet; a reload brings back the ones before it.
  const first = $("#s>.sheet");
  first.removeAttribute("id");
  const here = { url: location.pathname + location.search, el: first, title: document.title, hash: location.hash };
  const kept = history.state?.stack, before = kept?.at(-1) === here.url ? kept.slice(0, -1) : [];
  ready(first);
  draw([here], { quiet: true });
  if (here.url === "/") recall(first);
  history.replaceState({ stack: [...before, here.url] }, "");
  if (here.hash) hashTo(here, here.hash);
  if (before.length) Promise.all(before.map(u => get(u))).then(l => { if (stack.length === 1 && stack[0] === here) { draw([...l, here], { quiet: true }); note(false); } }).catch(() => { });
})();
