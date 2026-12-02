// Document viewer: PDF.js pages drawn as they come into view, a text layer for
// selecting, word boxes for scans, find, highlights, and reading a scanned page
// on this device while the server's own reading is on its way.
const el = document.getElementById("viewer");
const lib = await import(el.dataset.lib);
lib.GlobalWorkerOptions.workerSrc = el.dataset.worker;
const $ = (s) => document.querySelector(s);
const base = el.dataset.worker.replace(/pdf\.worker.*$/, "");
const sha = el.dataset.sha;

let pdf, scale = 0, info = [], pages = [], current = 1, query = el.dataset.q || "", matches = [], at = -1;
let view = localStorage.getItem("vk-view") || "pdf";
if (innerWidth < 900 && view === "both") view = "pdf";

const jsonText = fetch(`/api/text/${sha}`).then(r => r.ok ? r.json() : { pages: [] }).catch(() => ({ pages: [] }));
try {
  pdf = await lib.getDocument({ url: el.dataset.src, wasmUrl: base + "wasm/", standardFontDataUrl: base + "fonts/", isEvalSupported: false, enableXfa: false }).promise;
} catch (e) {
  el.innerHTML = "";
  const p = document.createElement("p");
  p.className = "empty";
  p.textContent = "This PDF cannot be shown here. Use Download, or read the text below.";
  el.append(p);
}
info = (await jsonText).pages;
const count = pdf ? pdf.numPages : info.length;
$("#pagecount").textContent = count;

const first = pdf && await pdf.getPage(1);
const size = first ? first.getViewport({ scale: 1 }) : { width: 595, height: 842 };
const fit = () => Math.min(2.2, Math.max(.35, ((view === "both" ? el.clientWidth / 2 - 8 : el.clientWidth) - 2) / size.width));
const fitted = () => view === "both" ? fit() : Math.min(fit(), 1000 / size.width);

for (let n = 1; n <= count; n++) {
  const row = document.createElement("div");
  row.className = "vpage"; row.id = "p" + n; row.dataset.n = n;
  row.innerHTML = `<div class="sheetwrap"><div class="sheet"></div></div><div class="vtext" lang="${info[n - 1]?.lang === "hi" ? "hi" : "en"}"><header></header><div class="body"></div></div>`;
  el.append(row);
  pages.push({ n, row, sheet: row.querySelector(".sheet"), body: row.querySelector(".body"), head: row.querySelector("header"), drawn: 0, ratio: size.height / size.width, w: size.width });
  text(n);
}

function esc(s) { return s.replace(/[&<>"]/g, c => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" }[c])); }
function terms() { return query.replace(/(^|\s)-\S+|\b(law|kind|type|court|bench|section|source|lang|language|authority|outcome|year|from|to|after|before):\S+/gi, " ").match(/"[^"]+"|\S+/g)?.map(t => t.replace(/["*]/g, "").toLowerCase()).filter(t => t.length > 1) || []; }
function pattern() {
  const t = terms();
  if (!t.length) return null;
  return new RegExp(t.sort((a, b) => b.length - a.length).map(x => x.replace(/[.*+?^${}()|[\]\\]/g, "\\$&").replace(/\s+/g, "\\s+")).join("|"), "giu");
}
function text(n) {
  const p = pages[n - 1], i = info[n - 1];
  if (!i) { p.body.textContent = ""; return; }
  const how = i.method === "ocr" ? `read from the scan, ${Math.round(i.conf * 100)}% sure` : i.method === "text" ? (i.needs_ocr ? "text in the PDF, part still to be read" : "text in the PDF") : i.needs_ocr ? "still to be read" : "no text on this page";
  p.head.innerHTML = `<b>Page ${n}</b><span></span>`;
  p.head.lastChild.textContent = i.local ? "read on this device, not yet checked" : how;
  const re = pattern();
  const s = i.text || "";
  p.body.innerHTML = re ? s.split(/(\r?\n)/).map(x => x).join("").replace(/[\s\S]+/, m => { let out = "", last = 0; for (const k of m.matchAll(re)) { out += esc(m.slice(last, k.index)) + "<mark>" + esc(k[0]) + "</mark>"; last = k.index + k[0].length; } return out + esc(m.slice(last)); }) : esc(s);
}

function lay() {
  const s = scale || fitted();
  for (const p of pages) {
    p.sheet.style.width = Math.round(p.w * s) + "px";
    p.sheet.style.height = Math.round(p.w * s * p.ratio) + "px";
  }
}
async function draw(p) {
  if (!pdf || view === "text") return;
  const s = scale || fitted(), key = s.toFixed(3);
  if (p.drawn === key || p.busy) return;
  p.busy = true;
  try {
    const page = await pdf.getPage(p.n);
    const v1 = page.getViewport({ scale: 1 });
    p.w = v1.width; p.ratio = v1.height / v1.width;
    const vp = page.getViewport({ scale: s });
    p.sheet.style.width = Math.round(vp.width) + "px"; p.sheet.style.height = Math.round(vp.height) + "px";
    const dpr = Math.min(devicePixelRatio || 1, 2);
    const c = document.createElement("canvas");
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
  } catch (e) { console.warn("page", p.n, e); }
  finally { p.busy = false; }
}
function wordLayer(p, ws) {
  p.sheet.querySelector(".ocrLayer")?.remove();
  const layer = document.createElement("div");
  layer.className = "ocrLayer";
  const W = p.sheet.clientWidth, H = p.sheet.clientHeight;
  for (const w of ws) {
    const s = document.createElement("span");
    s.textContent = w.t + " ";
    s.style.cssText = `left:${w.b[0] * W}px;top:${w.b[1] * H}px;font-size:${Math.max(4, w.b[3] * H * .86)}px;width:${w.b[2] * W}px;height:${w.b[3] * H}px`;
    layer.append(s);
  }
  p.sheet.append(layer);
}
async function words(p) {
  if (!p.words) {
    const r = await fetch(`/api/page/${sha}/${p.n}`);
    p.words = r.ok ? (await r.json()).words || [] : [];
  }
  wordLayer(p, p.words);
}

// Marks for find and saved highlights, placed over whichever layer is there.
function ranges(p, re) {
  const layer = p.sheet.querySelector(".textLayer,.ocrLayer");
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
  return [...r.getClientRects()].filter(b => b.width > 1).map(b => {
    const d = document.createElement("div");
    d.className = "hl " + cls;
    d.style.cssText = `left:${b.left - o.left}px;top:${b.top - o.top}px;width:${b.width}px;height:${b.height}px`;
    p.sheet.append(d);
    return d;
  });
}
function paint(p) {
  p.sheet.querySelectorAll(".hl").forEach(x => x.remove());
  const re = pattern();
  if (re) ranges(p, re).forEach(r => box(p, r, "find"));
  for (const n of document.querySelectorAll(".note[data-quote]")) {
    if (+n.dataset.page !== p.n || !n.dataset.quote) continue;
    const re = new RegExp(n.dataset.quote.trim().split(/\s+/).map(x => x.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")).join("\\s*"), "iu");
    const [r] = ranges(p, new RegExp(re.source, "giu"));
    if (r) box(p, r, ["yellow", "green", "blue", "pink"].find(c => n.classList.contains(c)) || "yellow");
  }
}

// Find: page numbers come from the server's text, so it works before pages
// are drawn.
function search(q, jump) {
  query = q;
  matches = [];
  const re = pattern();
  if (re) info.forEach((i, k) => { const c = ((i.text || "").match(re) || []).length; if (c) matches.push({ n: k + 1, c }); });
  const total = matches.reduce((a, m) => a + m.c, 0);
  $("#found").textContent = q.trim() ? (total ? `${total} on ${matches.length} ${matches.length === 1 ? "page" : "pages"}` : "none") : "";
  pages.forEach(p => { text(p.n); if (p.drawn) paint(p); });
  at = -1;
  if (jump && matches.length) next(1);
}
function next(d) {
  if (!matches.length) return;
  at = (at + d + matches.length) % matches.length;
  go(matches[at].n);
}
function go(n) {
  n = Math.max(1, Math.min(count, n));
  const p = pages[n - 1];
  p.row.scrollIntoView();
  draw(p).then(() => p.sheet.querySelector(".hl.find")?.scrollIntoView({ block: "center" }));
}

// Reading on this device. The result stays in this tab.
let engine, reading = false;
async function device(p) {
  const i = info[p.n - 1];
  if (!i || !i.needs_ocr || i.local || (i.text && i.method === "text") || reading || !p.canvas || p.n !== current) return;
  reading = true;
  const badge = document.createElement("span");
  badge.className = "badge"; badge.textContent = "Reading this page on your device";
  p.sheet.append(badge);
  try {
    if (!window.Tesseract) await new Promise((ok, no) => { const s = document.createElement("script"); s.src = "/static/vendor/tesseract/tesseract.min.js"; s.onload = ok; s.onerror = no; document.head.append(s); });
    const langs = i.lang === "hi" || i.lang === "mixed" ? ["eng", "hin"] : ["eng"];
    if (!engine || engine.langs !== langs.join()) {
      await engine?.w.terminate();
      engine = { langs: langs.join(), w: await Tesseract.createWorker(langs, 1, { workerPath: "/static/vendor/tesseract/worker.min.js", corePath: "/static/vendor/tesseract/tesseract-core-simd-lstm.wasm.js", langPath: "/static/vendor/tesseract", workerBlobURL: false, cacheMethod: "write" }) };
    }
    const page = await pdf.getPage(p.n), vp = page.getViewport({ scale: 300 / 72 });
    const k = Math.min(1, 4200 / Math.max(vp.width, vp.height));
    const c = document.createElement("canvas"), v2 = page.getViewport({ scale: 300 / 72 * k });
    c.width = v2.width; c.height = v2.height;
    await page.render({ canvas: c, viewport: v2 }).promise;
    const { data } = await engine.w.recognize(c, {}, { text: true, blocks: true });
    if (info[p.n - 1].needs_ocr) {
      info[p.n - 1] = { ...i, text: data.text, local: true };
      p.words = [];
      for (const b of data.blocks || []) for (const q of b.paragraphs) for (const l of q.lines) for (const w of l.words) p.words.push({ t: w.text, b: [w.bbox.x0 / c.width, w.bbox.y0 / c.height, (w.bbox.x1 - w.bbox.x0) / c.width, (w.bbox.y1 - w.bbox.y0) / c.height] });
      p.sheet.querySelector(".textLayer")?.remove();
      wordLayer(p, p.words);
      text(p.n); paint(p);
    }
    badge.textContent = "Read on this device";
    setTimeout(() => badge.remove(), 2500);
  } catch (e) { console.warn("device OCR", e); badge.remove(); }
  finally { reading = false; device(pages[current - 1]); }
}

// The server's reading replaces the device's as soon as it is ready.
async function poll() {
  const left = info.filter(i => i.needs_ocr);
  if (!left.length) return;
  fetch(`/api/hurry/${sha}?page=${current}`, { method: "POST" }).catch(() => { });
  const r = await fetch(`/api/text/${sha}`).then(r => r.ok ? r.json() : null).catch(() => null);
  if (r) {
    r.pages.forEach((x, k) => {
      const old = info[k];
      if (old && old.needs_ocr && !x.needs_ocr) {
        info[k] = x;
        const p = pages[k];
        p.words = null; text(k + 1);
        if (p.drawn) { p.drawn = 0; draw(p); }
      }
    });
    const n = info.filter(i => i.needs_ocr).length, note = document.getElementById("ocrnote");
    if (note) { if (!n) note.remove(); else note.textContent = `${n} ${n === 1 ? "page is" : "pages are"} still to be read from the image.`; }
  }
  setTimeout(poll, document.hidden ? 60000 : 10000);
}
if (info.some(i => i.needs_ocr)) setTimeout(poll, 8000);

// What is on screen decides what is drawn.
const seen = new Map();
const io = new IntersectionObserver(es => {
  for (const e of es) {
    const n = +e.target.dataset.n;
    seen.set(n, e.intersectionRatio * e.boundingClientRect.height);
    if (e.isIntersecting) draw(pages[n - 1]);
  }
}, { rootMargin: "700px 0px", threshold: [0, .01] });
pages.forEach(p => io.observe(p.row));
function where() {
  const y = innerHeight * .35;
  for (const p of pages) { const b = p.row.getBoundingClientRect(); if (b.bottom > y) { if (p.n !== current) { current = p.n; if (document.activeElement !== $("#pageno")) $("#pageno").value = p.n; device(p); } break; } }
}
let tick;
addEventListener("scroll", () => { if (!tick) tick = requestAnimationFrame(() => { tick = 0; where(); }); }, { passive: true });

function setView(v, stay) {
  const keep = current;
  view = v; el.dataset.view = v; localStorage.setItem("vk-view", v);
  document.querySelectorAll("[data-view]").forEach(b => b.tagName === "BUTTON" && b.setAttribute("aria-pressed", b.dataset.view === v));
  lay();
  pages.forEach(p => p.drawn = 0);
  if (!stay) pages[keep - 1]?.row.scrollIntoView();
  pages.slice(Math.max(0, keep - 2), keep + 2).forEach(draw);
}
document.querySelectorAll(".bar [data-view]").forEach(b => b.onclick = () => setView(b.dataset.view));
const zoom = (f) => { scale = f ? Math.max(.3, Math.min(5, (scale || fitted()) * f)) : 0; const keep = current; lay(); pages.forEach(p => p.drawn = 0); pages[keep - 1].row.scrollIntoView(); pages.slice(Math.max(0, keep - 2), keep + 2).forEach(draw); };
$("[data-in]").onclick = () => zoom(1.2); $("[data-out]").onclick = () => zoom(1 / 1.2); $("[data-fit]").onclick = () => zoom(0);
$("[data-prev]").onclick = () => go(current - 1); $("[data-next]").onclick = () => go(current + 1);
$("#pageno").onchange = (e) => go(parseInt(e.target.value) || 1);
let ft;
$("#infind").addEventListener("input", e => { clearTimeout(ft); ft = setTimeout(() => search(e.target.value, true), 200); });
document.querySelector(".infind").onsubmit = (e) => { e.preventDefault(); next(1); };
$("#infind").addEventListener("keydown", e => { if (e.key === "Enter" && e.shiftKey) { e.preventDefault(); next(-1); } });
let rs, lastW = el.clientWidth;
addEventListener("resize", () => { clearTimeout(rs); rs = setTimeout(() => { if (Math.abs(el.clientWidth - lastW) > 8 && !scale) { lastW = el.clientWidth; zoom(0); } }, 200); });
document.addEventListener("click", e => { const a = e.target.closest("#notes a[data-page]"); if (a) { e.preventDefault(); go(+a.dataset.page); } });
document.addEventListener("htmx:afterSwap", e => { if (e.detail.target.id === "notes" || e.target.id === "notes") pages.forEach(p => p.drawn && paint(p)); });

// Selecting text offers highlight colours.
if (el.dataset.user === "true") {
  let bar;
  const drop = () => { bar?.remove(); bar = null; };
  document.addEventListener("selectionchange", () => { if (bar && getSelection().isCollapsed) drop(); });
  document.addEventListener("pointerup", (e) => {
    if (e.target.closest(".selbar")) return;
    setTimeout(() => {
      drop();
      const s = getSelection(), t = s.toString().replace(/\s+/g, " ").trim();
      if (!t || t.length < 3 || s.isCollapsed) return;
      const row = (s.anchorNode.nodeType === 1 ? s.anchorNode : s.anchorNode.parentElement)?.closest(".vpage");
      if (!row) return;
      const b = s.getRangeAt(0).getBoundingClientRect();
      bar = document.createElement("div");
      bar.className = "selbar";
      for (const c of ["yellow", "green", "blue", "pink"]) {
        const x = document.createElement("button");
        x.className = "c hl-" + c; x.title = "Highlight " + c; x.setAttribute("aria-label", "Highlight " + c);
        x.style.background = { yellow: "#fff0a0", green: "#c9f0c0", blue: "#c6e2ff", pink: "#ffd0e2" }[c];
        x.onclick = () => { htmx.ajax("POST", `/d/${el.dataset.doc}/notes`, { target: "#notes", swap: "outerHTML", values: { quote: t, page: row.dataset.n, colour: c, body: "" } }); s.removeAllRanges(); drop(); };
        bar.append(x);
      }
      const cp = document.createElement("button");
      cp.textContent = "Copy with page";
      cp.onclick = async () => { await navigator.clipboard.writeText(`“${t}” (${document.title.split(" | ")[0]}, p. ${row.dataset.n})`); toast("Copied"); drop(); };
      bar.append(cp);
      document.body.append(bar);
      bar.style.left = Math.max(8, Math.min(innerWidth - bar.offsetWidth - 8, b.left + b.width / 2 - bar.offsetWidth / 2)) + scrollX + "px";
      bar.style.top = b.bottom + scrollY + 8 + "px";
    }, 10);
  });
}

setView(view, true);
if (query) { search(query, false); if (!+el.dataset.page && matches[0]?.n > 1) next(1); }
if (+el.dataset.page > 1) go(+el.dataset.page);
else if (/^#p\d+$/.test(location.hash)) go(+location.hash.slice(2));
else where();
device(pages[current - 1] || pages[0]);
