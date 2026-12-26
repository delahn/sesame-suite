/* Hermes Studio — frontend */
const $ = (s, r = document) => r.querySelector(s);
const $$ = (s, r = document) => [...r.querySelectorAll(s)];

const state = {
  sessions: [],
  sid: null,
  messages: [],
  pending: [],
  streaming: false,
  controller: null,
  files: [],
  scope: "all",
};

const ICONS = {
  model: '<svg viewBox="0 0 24 24"><path d="m12 3 8 4.5v9L12 21l-8-4.5v-9z"/><path d="M12 12 4 7.5M12 12l8-4.5M12 12v9"/></svg>',
  image: '<svg viewBox="0 0 24 24"><rect x="3" y="5" width="18" height="14" rx="2"/><circle cx="8.5" cy="10" r="1.5"/><path d="m21 16-5-5-9 8"/></svg>',
  video: '<svg viewBox="0 0 24 24"><rect x="3" y="6" width="12" height="12" rx="2"/><path d="m15 10 6-3v10l-6-3z"/></svg>',
  text: '<svg viewBox="0 0 24 24"><path d="M7 3h7l5 5v13H7z"/><path d="M14 3v5h5M10 13h6M10 17h6"/></svg>',
  archive: '<svg viewBox="0 0 24 24"><rect x="3" y="4" width="18" height="5" rx="1"/><path d="M5 9v10a1 1 0 0 0 1 1h12a1 1 0 0 0 1-1V9M10 13h4"/></svg>',
  file: '<svg viewBox="0 0 24 24"><path d="M7 3h7l5 5v13H7z"/><path d="M14 3v5h5"/></svg>',
};

/* Modelle schreiben Optionen gern in eine Zeile ("- [x] A - [ ] B"). Ohne Zeilenumbruch
   macht markdown daraus einen Absatz und der Chat zeigt keine Kaestchen. Deshalb hier
   deterministisch reparieren, statt auf die Prompt-Disziplin zu hoffen. */
function normalizeTasks(text) {
  return String(text || "").split("\n").map((line) => {
    const marks = line.match(/\[\s*[xX ]\s*\]/g) || [];
    if (marks.length < 2) return line;
    // Nur an " - " trennen: das ist die Form, die Modelle tatsaechlich schreiben.
    // Ein Split an beliebigem Leerraum wuerde Texte wie "gross - Szene" zerreissen.
    return line.replace(/\s+-\s+(?=\[\s*[xX ]\s*\])/g, "\n- ");
  }).join("\n");
}

function md(text) {
  const raw = marked.parse(normalizeTasks(text), { gfm: true, breaks: true, mangle: false, headerIds: false });
  return DOMPurify.sanitize(raw, { ADD_ATTR: ["target"] });
}
/* Rückfragen: Markdown-Checkboxen werden anklickbar, darunter ein "Los gehts"-Knopf.
   Knopf und Senden-Pfeil sind gekoppelt: beides startet die Aufgabe mit der
   angekreuzten Auswahl. Mitgetippte Anweisungen haben dabei Vorrang — sie stehen
   vor der Auswahl und gelten als verbindlich. */
function collectSelection(root) {
  return [...root.querySelectorAll("li")]
    .filter((li) => li.querySelector('input[type="checkbox"]'))
    .map((li) => {
      const cb = li.querySelector('input[type="checkbox"]');
      return (cb && cb.checked ? "[x] " : "[ ] ") + li.textContent.trim();
    });
}

/* Solange die letzte Assistenten-Antwort eine Rückfrage mit Checkboxen ist,
   gilt der Senden-Knopf als "Los gehts". Sobald geantwortet wurde, erlischt die
   Kopplung von selbst — die Runde davor zählt dann nicht mehr. */
function questionRound() {
  const msgs = [...document.querySelectorAll("#messages .msg")];
  for (let i = msgs.length - 1; i >= 0; i--) {
    if (msgs[i].classList.contains("user")) continue;
    return msgs[i].querySelector('li > input[type="checkbox"]') ? msgs[i].querySelector(".md") : null;
  }
  return null;
}

function startRound(root, extra) {
  if (!root) return;
  const input = $("#input");
  if (!input) return;
  const lines = collectSelection(root);
  input.value = extra
    ? extra + "\n\nMeine Auswahl aus der Rückfrage:\n" + lines.join("\n") +
      "\n\nGilt als Startfreigabe für die Aufgabe — außer meine obigen Anweisungen verlangen etwas anderes, dann gelten die."
    : "Los gehts. Meine Auswahl:\n" + lines.join("\n");
  input.dispatchEvent(new Event("input", { bubbles: true }));
  send();
}

function enhanceQuestions(root) {
  if (!root) return;
  const boxes = [...root.querySelectorAll('li > input[type="checkbox"]')];
  if (!boxes.length) return;
  boxes.forEach((b) => { b.disabled = false; b.removeAttribute("disabled"); });
  if (root.querySelector(":scope > .go-btn")) return;
  const btn = document.createElement("button");
  btn.type = "button";
  btn.className = "go-btn";
  btn.textContent = "Los gehts";
  btn.onclick = () => startRound(root, ($("#input").value || "").trim());
  root.appendChild(btn);
}

const esc = (s) => String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
const fmtTime = (t) => {
  const d = new Date((t || 0) * 1000);
  const now = new Date();
  const sameDay = d.toDateString() === now.toDateString();
  return sameDay ? d.toLocaleTimeString("de-DE", { hour: "2-digit", minute: "2-digit" })
                 : d.toLocaleDateString("de-DE", { day: "2-digit", month: "2-digit" });
};

async function api(path, opts = {}) {
  const res = await fetch(path, opts);
  if (!res.ok) {
    let msg = res.statusText;
    try { const j = await res.json(); msg = j.detail || msg; } catch {}
    throw new Error(msg);
  }
  return res.status === 204 ? null : res.json();
}

/* ------------------------------------------------------------------ sessions */
async function refreshSessions() {
  const { sessions } = await api("/api/sessions");
  state.sessions = sessions;
  renderSessions();
}

function renderSessions() {
  const list = $("#sessionList");
  list.innerHTML = "";
  if (!state.sessions.length) {
    list.innerHTML = '<div class="empty-note" style="padding:10px 8px">Noch keine Chats</div>';
    return;
  }
  for (const s of state.sessions) {
    const el = document.createElement("div");
    el.className = "session-item" + (s.id === state.sid ? " active" : "");
    el.innerHTML = `<span class="t">${esc(s.title || "Chat")}</span><span class="d">${fmtTime(s.updated)}</span>
      <button class="del" title="Löschen"><svg viewBox="0 0 24 24"><path d="M4 7h16M9 7V5h6v2M7 7l1 13h8l1-13"/></svg></button>`;
    el.onclick = (e) => {
      if (e.target.closest(".del")) return;
      openSession(s.id);
      closeSidebar();
    };
    el.querySelector(".del").onclick = async (e) => {
      e.stopPropagation();
      if (!confirm(`Chat „${s.title}“ löschen?`)) return;
      await api(`/api/sessions/${s.id}`, { method: "DELETE" });
      if (s.id === state.sid) { state.sid = null; state.messages = []; }
      await refreshSessions();
      if (!state.sid) await ensureSession();
    };
    list.appendChild(el);
  }
}

async function ensureSession() {
  if (state.sid) return state.sid;
  const empty = (state.sessions || []).find((x) => x.count === 0);
  if (empty) {
    const full = await api(`/api/sessions/${empty.id}`);
    state.sid = full.id;
    state.messages = full.messages || [];
    renderMessages();
    return state.sid;
  }
  const s = await api("/api/sessions", { method: "POST", headers: { "Content-Type": "application/json" }, body: "{}" });
  state.sid = s.id;
  state.messages = [];
  renderMessages();
  await refreshSessions();
  return s.id;
}

async function openSession(id) {
  if (state.streaming) { toast("Bitte warte, bis die Antwort fertig ist."); return; }
  closeLightbox();
  const s = await api(`/api/sessions/${id}`);
  state.sid = s.id;
  state.messages = s.messages || [];
  state.pending = [];
  renderAttachments();
  renderMessages();
  $("#chatTitle").textContent = s.title || "Chat";
  refreshSessions();
}

/* ------------------------------------------------------------------ messages */
function renderMessages() {
  const box = $("#messages");
  box.innerHTML = "";
  if (!state.messages.length) {
    box.appendChild(buildEmpty());
  } else {
    const thread = document.createElement("div");
    thread.className = "thread";
    thread.id = "thread";
    for (const m of state.messages) thread.appendChild(buildMessage(m));
    box.appendChild(thread);
    scrollBottom(true);
  }
}

function buildEmpty() {
  const tpl = document.createElement("div");
  tpl.innerHTML = `<div class="empty">
    <div class="orb big"></div>
    <h2>Was sollen wir bauen?</h2>
    <p>Bilder mit ComfyUI, 3D-Modelle mit Blender — oder beides kombiniert. Dateien einfach reinziehen.</p>
    <div class="suggests">
      <button class="suggest" data-p="Erzeuge ein Bild: ein neonschimmernder Kolibri aus Glas, Studio-Licht, 4k"><b>Bild erzeugen</b><span>ComfyUI · fotorealistisch</span></button>
      <button class="suggest" data-p="Baue in Blender eine Low-Poly-Insel mit Palme, Wasser und Sonnenuntergang und rendere sie als PNG"><b>3D-Szene bauen</b><span>Blender · Low Poly</span></button>
      <button class="suggest" data-p="Nimm mein hochgeladenes Bild und erstelle daraus ein 3D-Modell (GLB), optimiert für Web"><b>Bild → 3D</b><span>ComfyUI · Mesh-Export</span></button>
      <button class="suggest" data-p="Öffne die letzte .blend-Datei, ändere das Material auf gebürstetes Metall und rendere eine Vorschau"><b>Modell bearbeiten</b><span>Blender · Material</span></button>
      <button class="suggest" data-p="Nimm mein hochgeladenes Video und erstelle daraus per Motion Capture eine Animation als FBX und importiere sie in Blender"><b>Motion Capture</b><span>RGB MoCap · Video → FBX</span></button>
    </div></div>`;
  tpl.querySelectorAll(".suggest").forEach((b) => (b.onclick = () => { $("#input").value = b.dataset.p; autoGrow(); $("#input").focus(); }));
  return tpl.firstElementChild;
}

function buildMessage(m) {
  const wrap = document.createElement("div");
  wrap.className = "msg " + m.role;
  if (m.role === "user") {
    wrap.innerHTML = `<div class="bubble">${esc(m.text)}</div>`;
    if (m.files && m.files.length) {
      const arts = artifacts(m.files, true);
      wrap.querySelector(".bubble").appendChild(arts);
    }
    return wrap;
  }
  const body = document.createElement("div");
  body.className = "body";
  body.innerHTML = `<div class="avatar">H</div>`;

  const inner = document.createElement("div");
  inner.className = "inner";
  if (m.tools && m.tools.length) inner.appendChild(toolsBlock(m.tools));
  const textEl = document.createElement("div");
  textEl.className = "md";
  textEl.innerHTML = md(m.text || "");
  enhanceQuestions(textEl);
  inner.appendChild(textEl);
  if (m.files && m.files.length) inner.appendChild(artifacts(m.files));
  body.appendChild(inner);
  wrap.appendChild(body);
  return wrap;
}

function toolsBlock(tools) {
  const row = document.createElement("div");
  row.className = "tools";
  tools.forEach((t) => {
    const chip = document.createElement("div");
    chip.className = "tool" + (t.ok === true ? " ok" : t.ok === false ? " err" : "");
    chip.innerHTML = `<span class="tdot"></span><span class="tname">${esc(t.label || t.name)}</span>`;
    const detail = document.createElement("div");
    detail.className = "tool-detail";
    detail.hidden = true;
    detail.textContent = fmtTool(t);
    chip.onclick = () => (detail.hidden = !detail.hidden);
    row.appendChild(chip);
    row.appendChild(detail);
  });
  return row;
}

function fmtTool(t) {
  let s = "";
  try {
    const inp = t.input || {};
    const key = inp.command || inp.path || inp.query || inp.url || inp.prompt || inp.name;
    if (key) s += String(key).slice(0, 400) + "\n";
  } catch {}
  if (t.output != null) s += "\n" + String(t.output).slice(0, 3000);
  return s.trim() || t.name;
}

function artifacts(files, compact = false) {
  const grid = document.createElement("div");
  grid.className = "artifacts";
  for (const f of files) {
    const a = document.createElement("div");
    a.className = "artifact";
    const thumb = f.kind === "image"
      ? `<div class="thumb"><img src="${f.url}" alt="${esc(f.name)}" data-name="${esc(f.name)}" loading="lazy"></div>`
      : f.kind === "video"
        ? `<div class="thumb"><video src="${f.url}" muted preload="metadata" style="width:100%;height:100%;object-fit:cover"></video></div>`
        : `<div class="thumb kindicon">${ICONS[f.kind] || ICONS.file}</div>`;
    a.innerHTML = `${thumb}
      <div class="fname" title="${esc(f.name)}">${esc(f.name)}</div>
      <div class="meta-row">
        <span class="ext">${esc((f.name.split(".").pop() || "").slice(0, 5))}</span>
        <span class="fsize">${esc(f.size_h || "")}</span>
        <span style="flex:1"></span>
        <a class="dl" href="${f.download || f.url}" download title="Herunterladen">
          <svg viewBox="0 0 24 24"><path d="M12 4v11m0 0 4-4m-4 4-4-4M5 19h14"/></svg>
        </a>
      </div>`;
    if (f.kind === "image") {
      const im = a.querySelector(".thumb img");
      if (im) im.dataset.name = f.name;
    }
    grid.appendChild(a);
  }
  return grid;
}

function scrollBottom(force = false) {
  const box = $("#messages");
  const near = box.scrollHeight - box.scrollTop - box.clientHeight < 220;
  if (force || near) box.scrollTop = box.scrollHeight;
}

/* ------------------------------------------------------------------ streaming */
async function send() {
  if (state.streaming) return;
  const text = $("#input").value.trim();
  if (!text && !state.pending.length) return;
  await ensureSession();

  const attachments = state.pending.map((p) => ({ ...p }));
  state.pending = [];
  renderAttachments();

  const userMsg = { role: "user", text: text || "(Datei gesendet)", ts: Date.now() / 1000, files: attachments };
  state.messages.push(userMsg);
  $("#input").value = "";
  autoGrow();
  renderMessages();
  scrollBottom(true);

  const thread = $("#thread") || (() => { renderMessages(); return $("#thread"); })();
  const assistant = { role: "assistant", text: "", tools: [], files: [], ts: Date.now() / 1000 };
  const node = buildMessage(assistant);
  thread.appendChild(node);
  const textEl = node.querySelector(".md");
  const inner = textEl.parentElement;
  let toolRow = null;
  let buffer = "";
  let assistantSaved = false;
  let recoverScheduled = false;
  let renderQueued = false;

  const paint = () => {
    textEl.innerHTML = md(buffer) || '<span style="color:#6b7484">…</span>';
    renderQueued = false;
    scrollBottom();
  };
  const queuePaint = () => { if (!renderQueued) { renderQueued = true; requestAnimationFrame(paint); } };

  setStreaming(true);
  state.controller = new AbortController();

  try {
    const res = await fetch("/api/chat", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ session: state.sid, text, attachments }),
      signal: state.controller.signal,
    });
    if (!res.ok) {
      const j = await res.json().catch(() => ({}));
      throw new Error(j.detail || res.statusText);
    }
    const reader = res.body.getReader();
    const dec = new TextDecoder();
    let buf = "";
    while (true) {
      const { value, done } = await reader.read();
      if (done) break;
      buf += dec.decode(value, { stream: true });
      let idx;
      while ((idx = buf.indexOf("\n\n")) !== -1) {
        const raw = buf.slice(0, idx);
        buf = buf.slice(idx + 2);
        const line = raw.split("\n").find((l) => l.startsWith("data: "));
        if (!line) continue;
        let ev;
        try { ev = JSON.parse(line.slice(6)); } catch { continue; }

        if (ev.type === "queued") {
          if (!buffer) {
            textEl.innerHTML = '<span style="color:#6b7484">⏳ Wartet auf freien Platz ('
              + ev.position + (ev.length > 1 ? " von " + ev.length : "") + ") …</span>";
          }
        } else if (ev.type === "text") {
          buffer += ev.text;
          queuePaint();
        } else if (ev.type === "status") {
          addStatusLine(textEl.parentElement, ev.text);
        } else if (ev.type === "tool") {
          if (!toolRow) { toolRow = document.createElement("div"); toolRow.className = "tools"; inner.insertBefore(toolRow, textEl); }
          const chip = document.createElement("div");
          chip.className = "tool";
          chip.dataset.id = ev.tool.id || "";
          chip.innerHTML = `<span class="tdot"></span><span class="tname">${esc(ev.tool.label || ev.tool.name)}</span>`;
          const detail = document.createElement("div");
          detail.className = "tool-detail"; detail.hidden = true; detail.textContent = fmtTool(ev.tool);
          chip.onclick = () => (detail.hidden = !detail.hidden);
          toolRow.appendChild(chip); toolRow.appendChild(detail);
          scrollBottom();
        } else if (ev.type === "tool_result") {
          const chip = toolRow && toolRow.querySelector(`.tool[data-id="${CSS.escape(ev.tool.id || "")}"]`);
          if (chip) {
            chip.classList.add(ev.tool.ok === false ? "err" : "ok");
            const det = chip.nextElementSibling;
            if (det) det.textContent = fmtTool(ev.tool);
          }
        } else if (ev.type === "error") {
          buffer += `\n\n> ⚠️ ${ev.text}`;
          queuePaint();
        } else if (ev.type === "done") {
          const m = ev.message;
          assistant.text = m.text; assistant.tools = m.tools; assistant.files = m.files;
          assistant.ts = m.ts || assistant.ts;
          textEl.innerHTML = md(m.text || "");
          enhanceQuestions(textEl);
  enhanceQuestions(textEl);
          if (inner.querySelector(".artifacts")) inner.querySelector(".artifacts").remove();
          if (m.files && m.files.length) inner.appendChild(artifacts(m.files));
          state.messages.push(assistant);
          assistantSaved = true;
          $("#chatTitle").textContent = ev.title || $("#chatTitle").textContent;
        }
      }
    }
  } catch (err) {
    if (err.name !== "AbortError") {
      buffer += "\n\n> ⚠️ Verbindung unterbrochen — die Antwort läuft auf dem Server weiter und wird gleich nachgeladen.";
      textEl.innerHTML = md(buffer);
      enhanceQuestions(textEl);
      const known = state.messages.length;
      recoverScheduled = true;
      setTimeout(() => waitForAnswer(state.sid, known), 4000);
    }
  } finally {
    setStreaming(false);
    state.controller = null;
    if (!assistantSaved) {
      state.messages.push({ ...assistant, text: buffer || assistant.text });
      if (!recoverScheduled) {
        const known = state.messages.length - 1;
        setTimeout(() => waitForAnswer(state.sid, known), 8000);
      }
    }
    scrollBottom();
    refreshSessions();
  }
}

function setStreaming(on) {
  state.streaming = on;
  $("#sendBtn").hidden = on;
  $("#stopBtn").hidden = !on;
  $("#input").disabled = false;
}

/* Nach einem Verbindungsabbruch: Sitzung pollen, bis die Antwort auf dem Server steht */
async function waitForAnswer(sid, knownCount) {
  for (let i = 0; i < 45; i++) {
    await new Promise((r) => setTimeout(r, 8000));
    try {
      const s = await api(`/api/sessions/${sid}`);
      if ((s.messages || []).length > knownCount) {
        if (sid === state.sid && !state.streaming) {
          state.messages = s.messages;
          renderMessages();
          scrollBottom(true);
          refreshSessions();
        }
        return;
      }
    } catch { /* Server kurz weg - weiter probieren */ }
  }
}

/* ------------------------------------------------------------------ uploads */
async function uploadFiles(files) {
  if (!files || !files.length) return;
  await ensureSession();
  for (const f of files) {
    const fd = new FormData();
    fd.append("session", state.sid);
    fd.append("file", f, f.name);
    const chip = document.createElement("div");
    chip.className = "att";
    chip.innerHTML = `<span class="an">${esc(f.name)}</span><span class="ax">…</span>`;
    $("#attachments").appendChild(chip);
    try {
      const rec = await api("/api/upload", { method: "POST", body: fd });
      state.pending.push(rec);
      chip.remove();
      renderAttachments();
    } catch (e) {
      chip.querySelector(".ax").textContent = "✕";
      toast("Upload fehlgeschlagen: " + e.message);
    }
  }
}

function renderAttachments() {
  const box = $("#attachments");
  box.innerHTML = "";
  for (const a of state.pending) {
    const el = document.createElement("div");
    el.className = "att";
    el.innerHTML = `${a.kind === "image" ? `<img src="${a.url}" alt="">` : ""}
      <span class="an" title="${esc(a.name)}">${esc(a.name)}</span>
      <button class="ax" title="Entfernen">✕</button>`;
    el.querySelector(".ax").onclick = () => { state.pending = state.pending.filter((x) => x !== a); renderAttachments(); };
    box.appendChild(el);
  }
}

/* ------------------------------------------------------------------ files modal */
async function openFiles() {
  $("#filesModal").hidden = false;
  const { files } = await api("/api/files");
  state.files = files;
  renderFileGrid();
}

function renderFileGrid() {
  const grid = $("#fileGrid");
  grid.innerHTML = "";
  const list = state.scope === "all" ? state.files : state.files.filter((f) => f.kind === state.scope);
  if (!list.length) { grid.innerHTML = '<div class="empty-note">Noch keine Dateien</div>'; return; }
  for (const f of list) {
    const a = document.createElement("div");
    a.className = "artifact";
    const thumb = f.kind === "image"
      ? `<div class="thumb"><img src="${f.url}" loading="lazy" alt="" data-name="${esc(f.name)}"></div>`
      : `<div class="thumb kindicon">${ICONS[f.kind] || ICONS.file}</div>`;
    a.innerHTML = `${thumb}
      <div class="fbar">
        <div class="fname" title="${esc(f.name)}">${esc(f.name)}</div>
        <div class="meta-row"><span class="ext">${esc((f.name.split(".").pop() || "").slice(0, 5))}</span>
        <span class="fsize">${esc(f.size_h)}</span><span style="flex:1"></span>
        <a class="dl" href="${f.download}" download><svg viewBox="0 0 24 24"><path d="M12 4v11m0 0 4-4m-4 4-4-4M5 19h14"/></svg></a></div>
      </div>`;
    grid.appendChild(a);
  }
}

/* ------------------------------------------------------------------ lightbox */
function openLightbox(url, name) {
  if (!url) return;
  const box = $("#lightbox");
  const img = $("#lightboxImg");
  img.src = url;
  img.alt = name || "";
  $("#lightboxName").textContent = name || "";
  box.hidden = false;
  box.scrollTop = 0;
}

function closeLightbox() {
  const box = $("#lightbox");
  if (!box || box.hidden) return;
  box.hidden = true;
  $("#lightboxImg").removeAttribute("src");
  $("#lightboxName").textContent = "";
}

/* Klick auf ein Bild im Chat, in den Dateien oder in den Anhängen -> Overlay */
document.addEventListener("click", (e) => {
  const img = e.target.closest("img");
  if (!img || img.id === "lightboxImg") return;
  if (!img.closest(".md, .artifacts, #fileGrid, #attachments, #newsBody")) return;
  e.preventDefault();
  openLightbox(img.currentSrc || img.src, img.dataset.name || img.alt || "");
});

/* ------------------------------------------------------------------ progress */
const fmtClock = (s) => {
  s = Math.max(0, Math.round(Number(s) || 0));
  return Math.floor(s / 60) + ":" + String(s % 60).padStart(2, "0");
};

const fmtAgo = (ts) => {
  const d = Math.max(0, Date.now() / 1000 - (ts || 0));
  if (d < 60) return "gerade eben";
  if (d < 3600) return "vor " + Math.round(d / 60) + " Min";
  if (d < 86400) return "vor " + Math.round(d / 3600) + " Std";
  return "vor " + Math.round(d / 86400) + " Tagen";
};

function lastActivity() {
  for (let i = state.messages.length - 1; i >= 0; i--) {
    const m = state.messages[i];
    if (m.role !== "assistant") continue;
    const n = (m.files || []).length;
    const label = n ? n + (n === 1 ? " Datei erzeugt" : " Dateien erzeugt") : "Antwort geschrieben";
    return label + " · " + fmtAgo(m.ts);
  }
  return "keine Aufgabe aktiv";
}

/* Ruhezustand: Kästchen bleibt sichtbar, damit man den Bereich überhaupt findet */
function progressIdle(box) {
  box.hidden = false;
  box.classList.remove("done");
  box.classList.add("idle");
  box.dataset.session = "";
  box.querySelector(".p-label").textContent = "Bereit";
  box.querySelector(".p-pct").textContent = "";
  const sub = box.querySelector(".p-sub");
  sub.textContent = lastActivity();
  sub.title = "";
  box.querySelector(".p-bar i").style.width = "0";
  const eta = box.querySelector(".p-eta");
  eta.className = "p-eta";
  eta.textContent = "";
  box.querySelector(".p-steps").textContent = "";
  box.title = "Kein Auftrag läuft.";
}

/* Eigener Auftrag wartet in der Schlange */
function progressQueued(box, p, mine) {
  box.hidden = false;
  box.classList.remove("done");
  box.classList.add("queued");
  box.classList.remove("idle");
  box.dataset.session = mine.sid || "";
  box.querySelector(".p-label").textContent = "Wartet";
  box.querySelector(".p-pct").textContent = "Platz " + mine.position;
  const sub = box.querySelector(".p-sub");
  sub.textContent = mine.goal || mine.title || "";
  sub.title = sub.textContent;
  box.querySelector(".p-bar i").style.width = "0";
  const eta = box.querySelector(".p-eta");
  eta.className = "p-eta";
  eta.textContent = (mine.position > 1)
    ? "vor dir: " + (mine.position - 1)
    : (p.running ? "gleich dran" : "startet gleich");
  box.querySelector(".p-steps").textContent = mine.kind_label || "";
  const others = (p.queue || []).length - 1;
  box.title = "Warteschlange: du bist Platz " + mine.position
    + (others > 0 ? ", " + others + " weitere warten" : "");
}

function queueSummary(p) {
  const q = p && p.queue ? p.queue : [];
  if (!q.length) return "";
  return q.length + (q.length === 1 ? " wartet" : " warten");
}

/* Statuszeilen im Chat (alle paar Minuten ein kurzes "läuft noch …") */
function addStatusLine(inner, text) {
  if (!inner || !text) return;
  let box = inner.querySelector(".status-log");
  if (!box) {
    box = document.createElement("div");
    box.className = "status-log";
    const mdEl = inner.querySelector(".md");
    if (mdEl) inner.insertBefore(box, mdEl); else inner.appendChild(box);
  }
  const row = document.createElement("div");
  row.className = "status-line";
  const t = new Date().toLocaleTimeString("de-DE", { hour: "2-digit", minute: "2-digit" });
  row.textContent = t + " · " + text;
  box.appendChild(row);
  while (box.children.length > 4) box.removeChild(box.firstChild);
  scrollBottom();
}

function applyProgress(p) {
  const box = $("#progress");
  if (!box) return;
  if (!p || (!p.active && !p.done)) {
    const q = p && p.queue ? p.queue : [];
    const mine = q.find((j) => j.sid === state.sid);
    if (mine) { progressQueued(box, p, mine); return; }
    progressIdle(box);
    return;
  }
  box.hidden = false;
  box.classList.remove("idle");
  box.classList.remove("queued");
  box.classList.toggle("done", !!p.done);
  box.dataset.session = p.session || "";
  box.querySelector(".p-label").textContent = p.label || "Arbeitet";
  box.querySelector(".p-pct").textContent = Math.round(p.percent || 0) + " %";
  const sub = box.querySelector(".p-sub");
  sub.textContent = p.done ? "in " + fmtClock(p.elapsed) + " abgeschlossen" : (p.detail || p.goal || "");
  sub.title = [p.goal ? "Auftrag: " + p.goal : "", p.detail ? "Jetzt: " + p.detail : ""].filter(Boolean).join("\n");
  box.querySelector(".p-bar i").style.width = Math.min(100, Math.max(2, p.percent || 0)) + "%";
  const eta = box.querySelector(".p-eta");
  if (p.done) { eta.className = "p-eta"; eta.textContent = ""; }
  else if (p.late) { eta.textContent = "dauert länger als üblich"; eta.className = "p-eta warn"; }
  else { eta.className = "p-eta"; eta.textContent = (p.eta || 0) <= 1 ? "gleich fertig" : "noch ca. " + fmtClock(p.eta); }
  const n = p.steps_done || 0;
  const stepsTxt = n ? n + (n === 1 ? " Schritt" : " Schritte") : (p.done ? "" : "seit " + fmtClock(p.elapsed));
  const qs = queueSummary(p);
  const myQ = (p.queue || []).find((j) => j.sid === state.sid);
  const mineTxt = myQ ? "du: Platz " + myQ.position : "";
  const tail = [qs, mineTxt].filter(Boolean).join(" · ");
  box.querySelector(".p-steps").textContent = tail ? (stepsTxt ? stepsTxt + " · " : "") + tail : stepsTxt;
  box.title = (p.title ? p.title + "\n" : "") + (p.done ? "abgeschlossen" : "läuft seit " + fmtClock(p.elapsed))
    + (qs ? "\n" + p.queue.map((j) => `${j.position}. ${j.kind_label} · ${j.title}`).join("\n") : "");
}

async function refreshProgress() {
  try { applyProgress(await api("/api/progress")); }
  catch { applyProgress(null); }
}

/* ------------------------------------------------------------------ chrome */
function autoGrow() {
  const t = $("#input");
  t.style.height = "auto";
  t.style.height = Math.min(t.scrollHeight, 200) + "px";
}

function toast(msg) {
  const t = document.createElement("div");
  t.textContent = msg;
  t.style.cssText = "position:fixed;left:50%;bottom:24px;transform:translateX(-50%);background:#1b2130;border:1px solid rgba(255,255,255,.14);color:#e9ecf2;padding:10px 16px;border-radius:10px;z-index:99;font-size:13px;box-shadow:0 10px 30px rgba(0,0,0,.5)";
  document.body.appendChild(t);
  setTimeout(() => t.remove(), 3200);
}

function openSidebar() { $("#sidebar").classList.add("open"); $("#scrim").classList.add("show"); }
function closeSidebar() { $("#sidebar").classList.remove("open"); $("#scrim").classList.remove("show"); }

async function refreshStatus() {
  try {
    await api("/api/status");
    const box = document.getElementById("fleet");
    if (box) {
      try {
        const f = await api("/api/fleet");
        const list = (f && f.machines) || [];
        if (!list.length) {
          box.textContent = (f && f.error) ? "Rechner: Hub stumm" : "keine Rechner";
          box.title = (f && f.error) || "kein Eintrag im Hub";
        } else {
          box.innerHTML = list.map(function (m) {
            const roles = (m.roles || []).join(", ");
            const tip = m.name + (roles ? " · " + roles : "") + (m.last_seen ? " · " + m.last_seen : (m.online ? "" : " · " + (m.error || "offline")));
            return '<span class="fm" style="display:inline-flex;align-items:center;gap:5px;margin-right:11px;white-space:nowrap" title="' + tip.replace(/"/g, "&quot;") + '">'
              + '<span class="dot ' + (m.online ? "on" : "off") + '" style="display:inline-block;flex:0 0 7px"></span>'
              + "<span>" + m.name + "</span></span>";
          }).join("");
          box.title = (f.online || 0) + " von " + list.length + " online";
        }
      } catch (e) {
        box.textContent = "Rechner: ?";
      }
    }
    $("#lanInfo").textContent = `http://${s.lan_ip}:${s.port}  ·  ${s.disk.free_h} frei`;
    $("#modelChip").textContent = "Hermes Agent";
  } catch {}
}

/* ------------------------------------------------------------------ scout news */
const news = { data: null, tab: "week", report: null };

async function newsBadge() {
  try {
    const r = await fetch("/static/news/manifest.json", { cache: "no-store" });
    if (!r.ok) return;
    const m = await r.json();
    $("#newsDot").hidden = localStorage.getItem("scoutSeen") === m.date;
  } catch {}
}

async function openNews() {
  const nb = $("#newsBody");
  if (nb && !nb.dataset.bound) {
    nb.dataset.bound = "1";
    nb.addEventListener("click", (e) => {
      const btn = e.target.closest(".nbtn");
      if (!btn) return;
      const tr = btn.closest("tr");
      const row = tr && news.data ? (news.data.rows || [])[Number(tr.dataset.idx)] : null;
      if (!row) return;
      if (btn.dataset.act === "adopt") adoptNews(row, btn);
      else infoNews(row);
    });
  }
  $("#newsModal").hidden = false;
  $("#newsBody").innerHTML = '<div class="empty-note">Lade Bericht …</div>';
  try {
    const r = await fetch("/static/news/manifest.json?t=" + Date.now(), { cache: "no-store" });
    if (!r.ok) throw new Error(r.status);
    news.data = await r.json();
    news.report = null;
    localStorage.setItem("scoutSeen", news.data.date);
    $("#newsDot").hidden = true;
    renderNews();
  } catch {
    $("#newsTitle").textContent = "Studio-Scout";
    $("#newsMeta").textContent = "";
    $("#newsBody").innerHTML =
      '<div class="empty-note">Noch kein Bericht veröffentlicht.<br>' +
      'Der Scout läuft montags um 8:00 Uhr und legt den Bericht hier ab.</div>';
  }
}

function newsWeek(m) {
  const s = m.stats || {};
  const stats = [["probieren", s.probieren], ["getestet", s.tested], ["Kandidaten", s.candidates]]
    .map(([l, v]) => `<div class="nstat"><b>${esc(v ?? 0)}</b><span>${esc(l)}</span></div>`).join("");
  const heads = (m.headlines || []).map((h, i) => `
    <div class="nhead"><div class="nhead-n">${i + 1}</div>
      <div><h4>${esc(h.title)}</h4><p>${esc(h.text)}</p></div></div>`).join("");
  const imgs = (m.images || []).length ? `<div class="nsect">Ergebnisse aus der Sandbox</div>
    <div class="nimgs">${m.images.map((i) => `<figure>
      <img src="${esc(i.src)}" alt="${esc(i.name)}" data-name="${esc(i.name)}" loading="lazy">
      <figcaption>${esc(i.name)}</figcaption></figure>`).join("")}</div>` : "";
  const fails = (m.failures || []).length ? `<div class="nsect">Was gescheitert ist</div>
    <ul class="nfail">${m.failures.map((f) => `<li>${esc(f)}</li>`).join("")}</ul>` : "";
  const hist = (m.history || []).length ? `<div class="nsect">Verlauf</div>
    <ul class="nhist">${m.history.slice().reverse().map((h) => `<li>${esc(h)}</li>`).join("")}</ul>` : "";
  return `<div class="nstats">${stats}</div>${heads}${imgs}${fails}${hist}`;
}

function newsList(m) {
  const rows = (m.rows || []).map((r, i) => `<tr data-idx="${i}">
      <td class="nname">${r.url ? `<a href="${esc(r.url)}" target="_blank" rel="noopener">${esc(r.name)}</a>` : esc(r.name)}</td>
      <td>${esc(r.type)}</td><td>${esc(r.license)}</td><td>${esc(r.vram)}</td>
      <td class="ntest">${esc(r.tested ? r.test : "nicht getestet")}</td>
      <td><span class="pill ${esc(r.verdict)}">${esc(r.verdict)}</span></td>
      <td class="nactions">
        <button class="nbtn adopt" data-act="adopt">Übernehmen</button>
        <button class="nbtn info" data-act="info">Info</button>
      </td></tr>`).join("");
  if (!rows) return '<div class="empty-note">Keine Kandidaten im letzten Bericht.</div>';
  return `<table class="ntable"><thead><tr><th>Kandidat</th><th>Typ</th><th>Lizenz</th>
    <th>VRAM</th><th>Testergebnis</th><th>Urteil</th><th></th></tr></thead><tbody>${rows}</tbody></table>`;
}

/* Übernehmen: Eintrag landet in der Software-Liste des Hubs (dort weiter pflegbar).
   Info: neuer Chat, in dem der Agent den Kandidaten einordnet - so lassen sich
   Rueckfragen stellen, ohne den Bericht zu verlassen. */
async function adoptNews(row, btn) {
  const old = btn.textContent;
  btn.disabled = true; btn.textContent = "…";
  try {
    const res = await fetch("/api/adopt", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(row),
    });
    const d = await res.json();
    if (!d.ok) throw new Error(d.error || "fehlgeschlagen");
    btn.textContent = d.already ? "war schon drin" : "übernommen";
    btn.classList.add("done");
    toast(d.already ? "Steht schon in der Liste: " + d.name : "Aufgenommen: " + d.name);
  } catch (e) {
    btn.disabled = false; btn.textContent = old;
    toast("Übernehmen fehlgeschlagen: " + e.message);
  }
}

function infoNews(row) {
  $("#newsModal").hidden = true;
  $("#newChat").click();
  const typ = String(row.type || "?");
  const flow = /workflow|node/i.test(typ);
  let q = "Was ist " + row.name + " (" + typ + ")? Kurzbeschreibung in 2-3 Sätzen. ";
  if (flow) {
    q += "Prüfe dann, ob daraus eine Vorlage für unseren Hub wird: "
      + "1) GET http://<COMFY>:8189/object_info/<NodeClass> – ist der Knoten auf der Studio-Instanz vorhanden? "
      + "2) Wenn ja: baue einen minimalen Graphen im API-Format mit unseren vorhandenen Modellen und den "
      + "Platzhaltern prompt/negative/width/height/steps/seed/prefix, lege ihn per PUT "
      + "http://<HUB>:7331/workflows/scout-" + String(row.name || "").toLowerCase().replace(/[^a-z0-9._-]/g, "-") + " ab "
      + "und teste ihn mit einem kleinen Auftrag (512, 10 Steps). Fehler im Graphen korrigieren, nicht nach dem ersten Versuch aufgeben. "
      + "3) Wenn der Knoten fehlt: sage, was zur Installation nötig ist, und lege keine Vorlage an. ";
  } else {
    q += "Dann: wie würden wir es im Studio einsetzen, was kostet es an Zeit/VRAM, erster konkreter Schritt. ";
  }
  q += (row.url ? "Quelle: " + row.url : "");
  const input = $("#input");
  if (!input) return;
  input.value = q;
  input.dispatchEvent(new Event("input", { bubbles: true }));
  input.focus();
}

async function newsReport(m) {
  if (news.report == null) {
    try {
      const r = await fetch(m.report + "?t=" + Date.now(), { cache: "no-store" });
      news.report = r.ok ? await r.text() : "# Bericht nicht gefunden";
    } catch { news.report = "# Bericht nicht erreichbar"; }
  }
  return `<div class="md nreport">${md(news.report)}</div>`;
}

async function renderNews() {
  const m = news.data;
  if (!m) return;
  $("#newsTitle").textContent = m.title || "Studio-Scout";
  $("#newsMeta").textContent = `Lauf ${m.date} · nächster Lauf ${m.next_run || "montags 8:00"} · ${(m.history || []).length} Berichte`;
  $$(".ntab").forEach((t) => t.classList.toggle("active", t.dataset.news === news.tab));
  const body = $("#newsBody");
  if (news.tab === "list") body.innerHTML = newsList(m);
  else if (news.tab === "report") body.innerHTML = await newsReport(m);
  else body.innerHTML = newsWeek(m);
  body.scrollTop = 0;
}

/* ------------------------------------------------------------------ init */
function init() {
  $("#newChat").onclick = async () => {
    if (state.streaming) { toast("Antwort läuft noch."); return; }
    const empty = (state.sessions || []).find((x) => x.count === 0);
    state.sid = empty ? empty.id : null;
    state.messages = []; state.pending = [];
    $("#chatTitle").textContent = "Neuer Chat";
    renderAttachments(); renderMessages();
    await ensureSession();
    closeSidebar();
  };
  // Senden-Pfeil und Enter sind mit "Los gehts" gekoppelt: solange eine
  // Rückfrage offen ist, startet ein leerer Abschick die Aufgabe; mitgetippte
  // Anweisungen gehen mit und haben Vorrang.
  const submitComposer = () => {
    const round = questionRound();
    if (round) { startRound(round, ($("#input").value || "").trim()); return; }
    send();
  };
  $("#composer").onsubmit = (e) => { e.preventDefault(); submitComposer(); };
  $("#input").addEventListener("input", autoGrow);
  $("#input").addEventListener("keydown", (e) => {
    if (e.key === "Enter" && !e.shiftKey && !e.isComposing) { e.preventDefault(); submitComposer(); }
  });
  $("#stopBtn").onclick = async () => {
    try { await api("/api/stop", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ session: state.sid }) }); } catch {}
  };
  $("#attachBtn").onclick = () => $("#fileInput").click();
  $("#fileInput").onchange = async (e) => { await uploadFiles(e.target.files); e.target.value = ""; };
  $("#filesBtn").onclick = openFiles;
  $("#newsBtn").onclick = openNews;
  $$(".ntab").forEach((t) => (t.onclick = () => { news.tab = t.dataset.news; renderNews(); }));
  $("#newsModal").addEventListener("click", (e) => { if (e.target.id === "newsModal") $("#newsModal").hidden = true; });
  $("#menuBtn").onclick = openSidebar;
  $("#scrim").onclick = closeSidebar;
  $$("[data-close]").forEach((b) => (b.onclick = () => ($("#" + b.dataset.close).hidden = true)));
  $$(".tab").forEach((t) => (t.onclick = () => {
    $$(".tab").forEach((x) => x.classList.remove("active")); t.classList.add("active");
    state.scope = t.dataset.scope; renderFileGrid();
  }));
  $("#filesModal").addEventListener("click", (e) => { if (e.target.id === "filesModal") $("#filesModal").hidden = true; });
  $("#lightbox").addEventListener("click", (e) => { if (e.target.id === "lightbox") closeLightbox(); });
  $(".lb-close").onclick = closeLightbox;
  $("#progress").onclick = () => {
    const sid = $("#progress").dataset.session;
    if (sid && sid !== state.sid && !state.streaming) openSession(sid);
  };

  let dragDepth = 0;
  window.addEventListener("dragenter", (e) => { e.preventDefault(); dragDepth++; $("#dropHint").classList.add("show"); });
  window.addEventListener("dragover", (e) => e.preventDefault());
  window.addEventListener("dragleave", (e) => { if (--dragDepth <= 0) { dragDepth = 0; $("#dropHint").classList.remove("show"); } });
  window.addEventListener("drop", async (e) => {
    e.preventDefault(); dragDepth = 0; $("#dropHint").classList.remove("show");
    if (e.dataTransfer.files.length) await uploadFiles(e.dataTransfer.files);
  });
  $("#input").addEventListener("paste", async (e) => {
    const files = [...(e.clipboardData?.files || [])];
    if (files.length) { e.preventDefault(); await uploadFiles(files); }
  });

  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape") { if (!$("#lightbox").hidden) { closeLightbox(); return; } $("#filesModal").hidden = true; $("#newsModal").hidden = true; closeSidebar(); }
  });

  (async () => {
    await refreshStatus();
    setInterval(refreshStatus, 20000);
    refreshProgress();
    setInterval(() => { if (!document.hidden) refreshProgress(); }, 1500);
    newsBadge();
    await refreshSessions();
    if (state.sessions.length) await openSession(state.sessions[0].id);
    else await ensureSession();
  })();
}

init();



