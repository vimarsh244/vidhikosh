// Document viewer: PDF.js pages drawn as they come into view, a text layer for
// selecting, word boxes for scans, find, highlights, and reading a scanned page
// on this device while the server's own reading is on its way.
// It works inside one sheet, so two documents can be open side by side.
export async function mount(el, { toast, part, narrow }) {
  const $ = (s, r = el) => r.querySelector(s), $$ = (s, r = el) => [...r.querySelectorAll(s)];
  const set = el.dataset, sheet = el.closest(".sheet"), scroller = el.closest(".b"), box0 = $(".pages"), sha = set.sha;
  const off = new AbortController(), signal = off.signal;
  const lib = await import(set.lib);
  lib.GlobalWorkerOptions.workerSrc = set.worker;
  const base = set.worker.replace(/pdf\.worker.*$/, "");
  const re_ = (x) => x.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");

  let pdf, scale = 0, info = [], pages = [], current = 1, query = set.q || "", matches = [], at = -1, view, dead = false;
  const jsonText = fetch(`/api/text/${sha}`).then(r => r.ok ? r.json() : { pages: [] }).catch(() => ({ pages: [] }));
  try { pdf = await lib.getDocument({ url: set.src, wasmUrl: base + "wasm/", standardFontDataUrl: base + "fonts/", isEvalSupported: false, enableXfa: false }).promise; }
  catch (e) { console.warn(e); }
  info = (await jsonText).pages;
  const count = pdf ? pdf.numPages : info.length;
  $("[data-count]").textContent = count;
  box0.replaceChildren();

  const first = pdf && await pdf.getPage(1);
  const size = first ? first.getViewport({ scale: 1 }) : { width: 595, height: 842 };
  const room = () => { const w = box0.clientWidth; return view === "Both" && !narrow() ? (w - 28) / 2 : w; };
  const fit = () => Math.min(2.2, Math.max(.3, room() / size.width));

  for (let n = 1; n <= count; n++) {
    const row = document.createElement("div");
    row.className = "vp"; row.dataset.n = n;
    row.innerHTML = `<div class="orig"><div class="page"></div></div><div class="txt law" lang="${info[n - 1]?.lang === "hi" ? "hi" : "en"}"></div>`;
    box0.append(row);
    pages.push({ n, row, sheet: $(".page", row), body: $(".txt", row), drawn: 0, ratio: size.height / size.width, w: size.width });
    text(n);
  }

  function esc(s) { return s.replace(/[&<>"]/g, c => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" }[c])); }
  function pattern() {
    const t = query.replace(/(^|\s)-\S+|\b(law|kind|type|court|bench|section|source|lang|language|authority|outcome|year|from|to|after|before):\S+/gi, " ").match(/"[^"]+"|\S+/g)?.map(t => t.replace(/["*]/g, "").toLowerCase()).filter(t => t.length > 1) || [];
    return t.length ? new RegExp(t.sort((a, b) => b.length - a.length).map(x => re_(x).replace(/\s+/g, "\\s+")).join("|"), "giu") : null;
  }
  // A PDF breaks its lines where the paper ended. Lines that run on are joined
  // again; lines set in columns are left as they are.
  function paragraphs(s) {
    const lines = s.replace(/\r/g, "").split("\n"), long = Math.max(40, ...lines.map(l => l.trim().length)) * .62, out = [];
    let last = "", gap = true;
    for (const l of lines) {
      const t = l.trim();
      if (!t) { last = ""; gap = true; continue; }
      const tab = /\S {3,}\S/.test(t), p = out.at(-1);
      if (tab) { if (p?.tab && last) p.s += "\n" + l.trimEnd(); else out.push({ tab, s: l.trimEnd() }); }
      else if (p && !p.tab && last.length > long && !/^(\(\w{1,4}\)|\d{1,3}[.)]|[•*-])\s|^[A-Z][A-Z ]+( ?:|$)/.test(t)) p.s += " " + t;
      else out.push({ s: t, gap });
      last = t; gap = false;
    }
    return rows(out);
  }
  // A PDF gives each cell of a table as a line of its own. The cells of a
  // numbered table go back into rows: a number, then short pieces until the
  // next number.
  function rows(ps) {
    const out = [], start = (at, n) => { for (let j = at + 1; j < ps.length && j <= at + 12 && ps[j].s.length < 200; j++) if (ps[j].s === `${n}` || ps[j].s === `${n}.`) return j; return 0; };
    const cells = (from, to) => { const c = []; for (const p of ps.slice(from, to)) c.length && !p.gap && (c.length > 1 || !/^\d/.test(c[0])) ? c[c.length - 1] += " " + p.s : c.push(p.s); return { cells: c }; };
    for (let i = 0; i < ps.length;) {
      // The heading of the table: "Sl. No.", then the names of the columns.
      if (/^s[rl]?\.?( *no\.?)?$/i.test(ps[i].s)) {
        let j = i + 1;
        while (j < ps.length && j < i + 16 && ps[j].s.length < 120 && !/^1\.?$/.test(ps[j].s)) j++;
        if (/^1\.?$/.test(ps[j]?.s)) { out.push({ ...cells(i, j), head: true }); i = j; continue; }
      }
      if (!/^1\.?$/.test(ps[i].s) || start(i, 2) < i + 2) {
        // The number of a paragraph, set apart from its text.
        if (/^\d{1,3}\.$/.test(ps[i].s) && ps[i + 1]?.s.length > 12) { out.push({ cells: [ps[i].s, ps[i + 1].s] }); i += 2; }
        else out.push(ps[i++]);
        continue;
      }
      for (let n = 2, width = 0; ; n++) {
        let j = start(i, n), more = j;
        if (!j) for (j = i + 1; j < ps.length && j < i + width && ps[j].s.length < 200 && !/^TABLE/i.test(ps[j].s); j++);
        if (j === i + 1 && /\.$/.test(ps[i].s) && ps[j] && !more) j++;
        out.push(cells(i, j));
        width = Math.max(width, j - i); i = j;
        if (!more) break;
      }
    }
    return out;
  }
  // Rows with the same number of cells line up as a table.
  function shown(ps, mark) {
    let s = "";
    for (let i = 0; i < ps.length;) {
      const x = ps[i], n = x.cells?.length;
      if (!n) { s += `<p${x.tab ? ' class="tab"' : ""}>${mark(x.s)}</p>`; i++; continue; }
      let j = i + 1;
      while (n > 2 && ps[j]?.cells?.length === n && !ps[j].head) j++;
      if (j > i + 1) s += `<div class="scroll"><table>${ps.slice(i, j).map(r => `<tr>${r.cells.map(c => r.head ? `<th>${mark(c).replace(/(?<!<)\/(?=\w)/g, "/<wbr>")}</th>` : `<td>${mark(c)}</td>`).join("")}</tr>`).join("")}</table></div>`;
      else s += `<p class="row${x.head ? " head" : n < 3 ? " num" : ""}">${x.cells.map((c, k) => k ? `<span>${mark(c)}</span>` : `<b>${mark(c)}</b>`).join(" ")}</p>`;
      i = j;
    }
    return s;
  }
  function text(n) {
    const p = pages[n - 1], i = info[n - 1];
    if (!i) { p.body.textContent = ""; return; }
    const how = i.local ? "read on this device, not yet checked" : i.method === "ocr" ? `read from the scan, ${Math.round(i.conf * 100)}% sure` : i.needs_ocr ? "still to be read" : i.method === "text" ? "" : "no text on this page";
    const re = pattern();
    const mark = (s) => { if (!re) return esc(s); let out = "", last = 0; for (const k of s.matchAll(re)) { out += esc(s.slice(last, k.index)) + "<mark>" + esc(k[0]) + "</mark>"; last = k.index + k[0].length; } return out + esc(s.slice(last)); };
    p.body.innerHTML = `<p class="pgn">Page ${n}${how ? `<small>${how}</small>` : ""}</p>` + shown(paragraphs(i.text || ""), mark);
  }

  function lay() {
    const s = scale || fit();
    for (const p of pages) { p.sheet.style.width = Math.round(p.w * s) + "px"; p.sheet.style.height = Math.round(p.w * s * p.ratio) + "px"; }
  }
  async function draw(p) {
    if (!p || !pdf || dead || view === "Text" || !box0.clientWidth) return;
    const s = scale || fit(), key = s.toFixed(3);
    if (p.drawn === key || p.busy) return p.busy;
    let done; p.busy = new Promise(ok => done = ok);
    try {
      const page = await pdf.getPage(p.n), v1 = page.getViewport({ scale: 1 });
      p.w = v1.width; p.ratio = v1.height / v1.width;
      const vp = page.getViewport({ scale: s }), dpr = Math.min(devicePixelRatio || 1, 2), c = document.createElement("canvas");
      p.sheet.style.width = Math.round(vp.width) + "px"; p.sheet.style.height = Math.round(vp.height) + "px";
      c.width = Math.floor(vp.width * dpr); c.height = Math.floor(vp.height * dpr);
      await page.render({ canvas: c, viewport: page.getViewport({ scale: s * dpr }) }).promise;
      p.sheet.replaceChildren(c);
      p.canvas = c; p.drawn = key;
      if (info[p.n - 1]?.method === "ocr") await words(p);
      else {
        const layer = document.createElement("div");
        layer.className = "textLayer";
        layer.style.setProperty("--total-scale-factor", s);
        p.sheet.append(layer);
        await new lib.TextLayer({ textContentSource: page.streamTextContent(), container: layer, viewport: vp }).render();
      }
      paint(p);
      device(p);
    } catch (e) { if (!dead) console.warn("page", p.n, e); }
    finally { p.busy = null; done(); }
    if (!dead && p.drawn && p.drawn !== (scale || fit()).toFixed(3)) draw(p);
  }
  // Far pages give their pictures back, so a long document stays light.
  function tidy() { for (const p of pages) if (p.drawn && !p.busy && Math.abs(p.n - current) > 12) { p.sheet.replaceChildren(); p.canvas = null; p.drawn = 0; } }
  function wordLayer(p, ws) {
    $(".ocrLayer", p.sheet)?.remove();
    const layer = document.createElement("div"), W = p.sheet.clientWidth, H = p.sheet.clientHeight;
    layer.className = "ocrLayer";
    for (const w of ws) {
      const s = document.createElement("span");
      s.textContent = w.t + " ";
      s.style.cssText = `left:${w.b[0] * W}px;top:${w.b[1] * H}px;font-size:${Math.max(4, w.b[3] * H * .86)}px;width:${w.b[2] * W}px;height:${w.b[3] * H}px`;
      layer.append(s);
    }
    p.sheet.append(layer);
  }
  async function words(p) {
    if (!p.words) { const r = await fetch(`/api/page/${sha}/${p.n}`); p.words = r.ok ? (await r.json()).words || [] : []; }
    wordLayer(p, p.words);
  }

  // Marks for find and saved highlights, placed over whichever layer is there.
  function ranges(p, re) {
    const layer = $(".textLayer,.ocrLayer", p.sheet);
    if (!layer || !re) return [];
    const nodes = [], walk = document.createTreeWalker(layer, NodeFilter.SHOW_TEXT);
    let s = "", n;
    while ((n = walk.nextNode())) { nodes.push([s.length, n]); s += n.data; if (!/\s$/.test(n.data)) s += " "; }
    const out = [];
    const find = (o) => { let lo = 0, hi = nodes.length - 1; while (lo < hi) { const m = (lo + hi + 1) >> 1; nodes[m][0] <= o ? lo = m : hi = m - 1; } return [nodes[lo][1], Math.min(o - nodes[lo][0], nodes[lo][1].length)]; };
    for (const m of s.matchAll(re)) {
      if (!m[0].length || out.length > 400) break;
      const r = document.createRange();
      r.setStart(...find(m.index)); r.setEnd(...find(m.index + m[0].length - 1)); try { r.setEnd(r.endContainer, r.endOffset + 1); } catch { }
      out.push(r);
    }
    return out;
  }
  function box(p, r, cls) {
    const o = p.sheet.getBoundingClientRect();
    for (const b of r.getClientRects()) if (b.width > 1) {
      const d = document.createElement("div");
      d.className = "hl " + cls;
      d.style.cssText = `left:${b.left - o.left}px;top:${b.top - o.top}px;width:${b.width}px;height:${b.height}px`;
      p.sheet.append(d);
    }
  }
  function paint(p) {
    $$(".hl", p.sheet).forEach(x => x.remove());
    const re = pattern();
    if (re) ranges(p, re).forEach(r => box(p, r, "find"));
    for (const n of $$(".slip[data-quote]", sheet)) {
      if (+n.dataset.page !== p.n || !n.dataset.quote) continue;
      const [r] = ranges(p, new RegExp(n.dataset.quote.trim().split(/\s+/).map(re_).join("\\s*"), "giu"));
      if (r) box(p, r, ["yellow", "green", "blue", "pink"].find(c => n.classList.contains(c)) || "yellow");
    }
  }

  // Find: page numbers come from the server's text, so it works before pages
  // are drawn.
  function search(q, jump) {
    query = q; matches = [];
    const re = pattern();
    if (re) info.forEach((i, k) => { const c = ((i.text || "").match(re) || []).length; if (c) matches.push({ n: k + 1, c }); });
    const total = matches.reduce((a, m) => a + m.c, 0);
    $("[data-found]").textContent = q.trim() ? (total ? `${total} found` : "None") : "";
    pages.forEach(p => { text(p.n); if (p.drawn) paint(p); });
    at = -1;
    if (jump && matches.length) next(1);
  }
  function next(d) {
    if (!matches.length) return;
    at = (at + d + matches.length) % matches.length;
    go(matches[at].n, true);
  }
  const jump = (t, space) => { scroller.scrollTop += t.getBoundingClientRect().top - scroller.getBoundingClientRect().top - space; };
  const bar = () => $(".tools").offsetHeight + 14;
  function go(n, hit) {
    n = Math.max(1, Math.min(count, n));
    const p = pages[n - 1];
    if (!p) return;
    jump(p.row, bar()); current = n; show();
    const seek = () => { const m = hit && $(view === "Text" ? "mark" : ".hl.find", p.row); if (m) jump(m, scroller.clientHeight * .4); };
    if (view === "Text") seek(); else Promise.resolve(draw(p)).then(seek);
  }
  const no = $(".pn");
  const show = () => { if (document.activeElement !== no) no.value = current; };

  // Reading on this device. The result stays in this tab.
  let engine, reading = false;
  async function device(p) {
    const i = p && info[p.n - 1];
    if (!i || !i.needs_ocr || i.local || (i.text && i.method === "text") || reading || !p.canvas || p.n !== current || dead) return;
    reading = true;
    const badge = document.createElement("span");
    badge.className = "badge"; badge.textContent = "Reading this page on your device";
    $(".badge", p.row)?.remove(); p.sheet.before(badge);
    try {
      if (!window.Tesseract) await new Promise((ok, no) => { const s = document.createElement("script"); s.src = "/static/vendor/tesseract/tesseract.min.js"; s.onload = ok; s.onerror = no; document.head.append(s); });
      const langs = i.lang === "hi" || i.lang === "mixed" ? ["eng", "hin"] : ["eng"];
      if (!engine || engine.langs !== langs.join()) {
        await engine?.w.terminate();
        engine = { langs: langs.join(), w: await Tesseract.createWorker(langs, 1, { workerPath: "/static/vendor/tesseract/worker.min.js", corePath: "/static/vendor/tesseract/tesseract-core-simd-lstm.wasm.js", langPath: "/static/vendor/tesseract", workerBlobURL: false, cacheMethod: "write" }) };
      }
      const page = await pdf.getPage(p.n), vp = page.getViewport({ scale: 300 / 72 });
      const k = Math.min(1, 4200 / Math.max(vp.width, vp.height)), c = document.createElement("canvas"), v2 = page.getViewport({ scale: 300 / 72 * k });
      c.width = v2.width; c.height = v2.height;
      await page.render({ canvas: c, viewport: v2 }).promise;
      const { data } = await engine.w.recognize(c, {}, { text: true, blocks: true });
      if (info[p.n - 1].needs_ocr) {
        info[p.n - 1] = { ...i, text: data.text, local: true };
        p.words = [];
        for (const b of data.blocks || []) for (const q of b.paragraphs) for (const l of q.lines) for (const w of l.words) p.words.push({ t: w.text, b: [w.bbox.x0 / c.width, w.bbox.y0 / c.height, (w.bbox.x1 - w.bbox.x0) / c.width, (w.bbox.y1 - w.bbox.y0) / c.height] });
        $(".textLayer", p.sheet)?.remove();
        wordLayer(p, p.words); text(p.n); paint(p);
      }
      badge.textContent = "Read on this device, not yet checked";
    } catch (e) { if (!dead) console.warn("device OCR", e); badge.remove(); }
    finally { reading = false; device(pages[current - 1]); }
  }

  // The server's reading replaces the device's as soon as it is ready.
  let polling;
  async function poll() {
    if (dead || !info.some(i => i.needs_ocr)) return;
    if (el.isConnected && !document.hidden) {
      fetch(`/api/hurry/${sha}?page=${current}`, { method: "POST" }).catch(() => { });
      const r = await fetch(`/api/text/${sha}`).then(r => r.ok ? r.json() : null).catch(() => null);
      r?.pages.forEach((x, k) => {
        if (!info[k]?.needs_ocr || x.needs_ocr) return;
        info[k] = x;
        const p = pages[k];
        p.words = null; text(k + 1);
        if (p.drawn) { p.drawn = 0; draw(p); }
      });
      const n = info.filter(i => i.needs_ocr).length, note = $("[data-ocrnote]", sheet);
      if (note) { if (!n) note.remove(); else note.textContent = `This is a scan. ${n} ${n === 1 ? "page is" : "pages are"} still being read, so searching inside it may miss words.`; }
    }
    polling = setTimeout(poll, 10000);
  }
  if (info.some(i => i.needs_ocr)) polling = setTimeout(poll, 8000);

  // What is on screen decides what is drawn.
  const io = new IntersectionObserver(es => es.forEach(e => e.isIntersecting && draw(pages[e.target.dataset.n - 1])), { root: scroller, rootMargin: "700px 0px" });
  pages.forEach(p => io.observe(p.row));
  function where() {
    const y = scroller.getBoundingClientRect().top + scroller.clientHeight * .4;
    const p = pages.find(p => p.row.getBoundingClientRect().bottom > y) || pages.at(-1);
    if (p && p.n !== current) { current = p.n; show(); device(p); tidy(); }
  }
  let tick;
  scroller.addEventListener("scroll", () => { tick ||= requestAnimationFrame(() => { tick = 0; where(); }); }, { passive: true, signal });

  const redraw = (stay) => { const keep = current; lay(); pages.forEach(p => p.drawn = 0); if (!stay && scroller.scrollTop > 0 && keep > 1) go(keep); pages.slice(Math.max(0, keep - 2), keep + 2).forEach(draw); };
  function setView(v, stay) {
    view = v; set.v = v;
    $$(".tools [data-v]").forEach(b => { b.classList.toggle("on", b.dataset.v === v); b.setAttribute("aria-pressed", b.dataset.v === v); });
    sheet.classList.toggle("wide", v === "Both");
    redraw(stay);
    if (!stay) { try { localStorage.setItem("vk-view", v); } catch { } el.dispatchEvent(new CustomEvent("vk:fit", { bubbles: true })); }
  }
  // Zooming passes through the size that fits the sheet.
  const zoom = (d) => {
    const f = fit(), was = scale || f, now = Math.max(.3, Math.min(5, was * (d > 0 ? 1.25 : .8)));
    scale = (was < f - .01 && now > f) || (was > f + .01 && now < f) || Math.abs(now - f) < .04 * f ? 0 : now;
    redraw();
  };
  el.addEventListener("click", (e) => {
    const b = e.target.closest("button");
    if (b?.dataset.v) setView(b.dataset.v);
    else if (b?.dataset.zoom) zoom(+b.dataset.zoom);
  }, { signal });
  no.addEventListener("change", () => go(parseInt(no.value) || 1), { signal });
  const find = $(".fi input");
  let ft;
  find.addEventListener("input", () => { clearTimeout(ft); ft = setTimeout(() => search(find.value, true), 200); }, { signal });
  find.addEventListener("keydown", e => { if (e.key === "Enter" && e.shiftKey) { e.preventDefault(); next(-1); } }, { signal });
  $(".fi").addEventListener("submit", e => { e.preventDefault(); e.stopPropagation(); next(1); }, { signal });
  sheet.addEventListener("vk:part", () => pages.forEach(p => p.drawn && paint(p)), { signal });
  let lastW = 0, rs;
  const ro = new ResizeObserver(() => { const w = box0.clientWidth; if (!w || Math.abs(w - lastW) < 6) return; const was = lastW; lastW = w; clearTimeout(rs); rs = setTimeout(() => { if (was && !scale) redraw(); else pages.slice(Math.max(0, current - 2), current + 2).forEach(draw); }, was ? 160 : 0); });
  ro.observe(box0);

  // Selecting text offers highlight colours.
  let pick;
  const unpick = () => { pick?.remove(); pick = null; };
  document.addEventListener("selectionchange", () => { if (pick && getSelection().isCollapsed) unpick(); }, { signal });
  document.addEventListener("keydown", e => { if (e.key === "Escape" && pick) { e.preventDefault(); getSelection().removeAllRanges(); unpick(); } }, { signal, capture: true });
  scroller.addEventListener("scroll", unpick, { signal, passive: true });
  document.addEventListener("pointerup", (e) => {
    if (e.target.closest?.(".selbar")) return;
    setTimeout(() => {
      unpick();
      const s = getSelection(), t = s.toString().replace(/\s+/g, " ").trim();
      if (t.length < 3 || s.isCollapsed) return;
      const row = (s.anchorNode.nodeType === 1 ? s.anchorNode : s.anchorNode.parentElement)?.closest(".vp");
      if (!row || !el.contains(row)) return;
      const b = s.getRangeAt(0).getBoundingClientRect();
      pick = document.createElement("div");
      pick.className = "selbar";
      if (set.user === "true") for (const c of ["yellow", "green", "blue", "pink"]) {
        const x = document.createElement("button");
        x.type = "button"; x.className = "c"; x.title = "Highlight in " + c; x.setAttribute("aria-label", "Highlight in " + c);
        x.style.background = { yellow: "#ffe96b", green: "#b5e8a8", blue: "#b3d7ff", pink: "#ffbfd8" }[c];
        x.onclick = () => {
          s.removeAllRanges(); unpick();
          part(`/d/${set.doc}/notes`, new URLSearchParams({ quote: t, page: row.dataset.n, colour: c, body: "" }), $(".notes", sheet)).then(() => toast("Highlighted, and kept under Your notes"), () => toast("That was not saved. Try again.", true));
        };
        pick.append(x);
      }
      const cp = document.createElement("button");
      cp.type = "button"; cp.textContent = "Copy with page";
      cp.onclick = async () => { try { await navigator.clipboard.writeText(`“${t}” (${$("h1", sheet).textContent.trim()}, p. ${row.dataset.n})`); toast("Copied"); } catch { } unpick(); };
      pick.append(cp);
      document.body.append(pick);
      pick.style.left = Math.max(8, Math.min(innerWidth - pick.offsetWidth - 8, b.left + b.width / 2 - pick.offsetWidth / 2)) + "px";
      pick.style.top = Math.max(8, Math.min(innerHeight - pick.offsetHeight - 8, b.bottom + 8)) + "px";
    }, 10);
  }, { signal });

  // A phone starts with text that reads well at its width; a scan starts with
  // the picture, because its text may be wrong.
  let want = "";
  try { want = localStorage.getItem("vk-view") || ""; } catch { }
  const clean = info.length > 0 && info.every(i => i.method === "text" && !i.needs_ocr && (i.text || "").trim());
  setView(!pdf ? "Text" : narrow() ? (clean && want !== "Original" ? "Text" : "Original") : ["Text", "Both"].includes(want) ? want : "Original", true);
  if (query) search(query, false);
  if (+set.page > 1) go(+set.page, !!query);
  else if (query && matches[0]?.n > 1) next(1);
  device(pages[current - 1]);

  return { go, destroy() { dead = true; off.abort(); io.disconnect(); ro.disconnect(); clearTimeout(polling); clearTimeout(rs); unpick(); engine?.w.terminate(); pdf?.loadingTask?.destroy?.(); } };
}
