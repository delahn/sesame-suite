#!/usr/bin/env python3
"""Brücke zwischen einem Matrix-Raum und der Studio-Sitzung von Bot.

Nur Standardbibliothek — kein Krypto, keine Zusatzpakete. Gedacht für einen
unverschlüsselten Raum. Die Brücke hört auf neue Nachrichten, gibt angesprochene
Texte an POST /api/chat des Studios weiter und schreibt die Antwort zurück.

Angesprochen wird Bot, wenn die Nachricht mit "Bot:" beginnt oder @bot enthält.
Nachrichten von Bots werden ignoriert, solange sie nicht so beginnen — sonst
schreiben sich zwei Agenten gegenseitig zu.
"""

import json
import mimetypes
import os
import re
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid

HS = os.environ.get("Bot_MATRIX_HOMESERVER", "").rstrip("/")
USER = os.environ.get("Bot_MATRIX_USER", "bot")
PASS = os.environ.get("Bot_MATRIX_PASS", "")
TOKEN_ENV = os.environ.get("Bot_MATRIX_TOKEN", "")
STUDIO = os.environ.get("STUDIO_URL", "http://hermes:8899").rstrip("/")
STATE_DIR = os.environ.get("STATE_DIR", "/state")
ONLINE_MESSAGE = os.environ.get("ONLINE_MESSAGE", "")
ROOMS = [r.strip() for r in os.environ.get("MATRIX_ROOMS", "").split(",") if r.strip()]
# ANSWER_ALL=1: in den erlaubten Räumen auf jede Nachricht antworten (nicht nur auf
# "Bot:"). IGNORE_SENDERS zählt Bot-Konten auf, deren Nachrichten nur bei
# ausdrücklicher Anrede ("Bot:" / "@bot") beantwortet werden — ungebetene
# Bot-Nachrichten bleiben stumm, damit sich zwei Agenten nicht gegenseitig
# zuschreiben.
ANSWER_ALL = os.environ.get("ANSWER_ALL", "0") in ("1", "true", "ja")
IGNORE = {s.strip().lower() for s in os.environ.get("IGNORE_SENDERS", "").split(",") if s.strip()}
MAX_CHARS = 12000          # längere Antworten werden geteilt
CHUNK = 4000
ADDRESS = re.compile(r"^\s*@?bot\b[\s:,]+", re.IGNORECASE)

state_path = os.path.join(STATE_DIR, "state.json")
token = TOKEN_ENV or ""
my_id = ""
device = ""


def log(msg):
    print(time.strftime("%H:%M:%S"), msg, flush=True)


def http(method, url, body=None, headers=None, timeout=60, raw=False):
    data = None
    hdrs = {"Content-Type": "application/json"}
    if headers:
        hdrs.update(headers)
    if body is not None:
        data = body if isinstance(body, bytes) else json.dumps(body).encode()
    req = urllib.request.Request(url, data=data, headers=hdrs, method=method)
    with urllib.request.urlopen(req, timeout=timeout) as r:
        payload = r.read()
        return payload if raw else json.loads(payload.decode() or "{}")


def murl(path, **params):
    url = HS + path
    if params:
        url += "?" + urllib.parse.urlencode(params)
    return url


def login():
    global token, my_id, device
    body = {
        "type": "m.login.password",
        "identifier": {"type": "m.id.user", "user": USER},
        "password": PASS,
        "initial_device_display_name": "sesame-bruecke",
    }
    r = http("POST", murl("/_matrix/client/v3/login"), body)
    token = r["access_token"]
    my_id = r["user_id"]
    device = r.get("device_id", "")
    log(f"angemeldet als {my_id} (Gerät {device})")


def auth():
    return {"Authorization": "Bearer " + token}


def load_state():
    try:
        with open(state_path, encoding="utf-8") as f:
            return json.load(f)
    except Exception:
        return {"since": None, "sessions": {}, "seen": [], "polls": {}}


def save_state(st):
    st["seen"] = st["seen"][-500:]
    os.makedirs(STATE_DIR, exist_ok=True)
    tmp = state_path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(st, f, ensure_ascii=False)
    os.replace(tmp, state_path)


def send(room, text, extra=None):
    """Nachricht in den Raum; extra wird in das Inhalts-Dict gemischt (z.B. m.mentions)."""
    for i in range(0, len(text), CHUNK):
        part = text[i:i + CHUNK]
        txn = uuid.uuid4().hex
        url = murl(f"/_matrix/client/v3/rooms/{urllib.parse.quote(room, safe='')}"
                   f"/send/m.room.message/{txn}")
        content = {"msgtype": "m.text", "body": part}
        if extra:
            content.update(extra)
        try:
            http("PUT", url, content, headers=auth())
        except Exception as e:
            log(f"send nach {room} fehlgeschlagen: {e}")
            return
    log(f"geantwortet in {room} ({len(text)} Zeichen)")


def studio_chat(sid, text):
    """Schickt den Text an das Studio und sammelt die Antwort aus dem Ereignisstrom."""
    body = {"text": text}
    if sid:
        body["session"] = sid
    req = urllib.request.Request(
        STUDIO + "/api/chat",
        data=json.dumps(body).encode(),
        headers={"Content-Type": "application/json", "Accept": "text/event-stream"},
        method="POST",
    )
    reply, deltas, new_sid = "", [], sid
    with urllib.request.urlopen(req, timeout=900) as r:
        for raw in r:
            line = raw.decode("utf-8", "replace").strip()
            if not line.startswith("data:"):
                continue
            try:
                ev = json.loads(line[5:].strip())
            except Exception:
                continue
            t = ev.get("type")
            if t == "started" and ev.get("sid"):
                new_sid = ev["sid"]
            elif t == "done":
                msg = ev.get("message") or {}
                reply = (msg.get("text") or "").strip() or reply
            elif t in ("text", "delta", "token"):
                piece = ev.get("text") or ev.get("delta") or ""
                if piece:
                    deltas.append(piece)
    if not reply and deltas:
        reply = "".join(deltas).strip()
    return reply, new_sid


def join_invites(sync):
    for room in (sync.get("rooms", {}).get("invite") or {}):
        try:
            http("POST", murl(f"/_matrix/client/v3/rooms/{urllib.parse.quote(room, safe='')}/join"),
                 {}, headers=auth())
            log(f"Einladung angenommen: {room}")
        except Exception as e:
            log(f"beitritt zu {room} fehlgeschlagen: {e}")


# --- Abstimmungsfelder ------------------------------------------------------
# Bot schreibt Rückfragen im WebChat-Protokoll: fette Überschrift, darunter je
# Zeile "- [ ] Option" (Vorauswahl "- [x]"). Im Matrix-Raum gibt es keine
# HTML-Kästchen — aber Polls (MSC3381) sind anklickbar. Die Brücke erkennt das
# Muster, postet ein Poll-Ereignis und setzt aus dem Klick das WebChat-Rückgabe-
# format zusammen ("Los gehts. Meine Auswahl: …").

TASK_LINE = re.compile(r"-\s*\[\s*([xX ]?)\s*\]")
TASK_MARKS = re.compile(r"\[\s*[xX ]\s*\]")
BOLD_HEAD = re.compile(r"^\*\*(.+?)\*\*:?\s*$")
OPTION_ITEM = re.compile(r"- ?\[\s*([xX ]?)\s*\]\s*(.+?)(?=\s*-\s*\[\s*[xX ]\s*\]|$)")


def normalize_tasks(text):
    """WebChat-Regel: mehrere Kreuze in einer Zeile ('- [x] A - [ ] B') werden
    an ' - ' vor dem nächsten Kreuz getrennt — nur dort, niemals an anderem
    Leerraum (sonst zerbricht 'gross - Szene')."""
    out = []
    for line in text.split("\n"):
        if len(TASK_MARKS.findall(line)) >= 2:
            line = re.sub(r"\s+-\s+(?=\[\s*[xX ]\s*\])", "\n- ", line)
        out.append(line)
    return "\n".join(out)


def parse_selection(text):
    """Liefert (frage, [(text, vorausgewaehlt)]) aus Bots Antwort — oder None.

    Auch wenn das Modell alles in eine Zeile schreibt („**Frage?**- [ ] A- [ ] B",
    das echte Muster aus dem Raum): jede Fundstelle von „- [ ]" beginnt eine
    Option, ihr Text endet am naechsten Marker oder Zeilenende."""
    norm = normalize_tasks(text)
    opt, erster = [], -1
    for m in OPTION_ITEM.finditer(norm):
        if erster < 0:
            erster = m.start()
        t = " ".join(m.group(2).split())
        if t:
            opt.append((t, m.group(1).lower() == "x"))
    if len(opt) < 2:
        return None
    frage = "Auswahl"
    letzte = ""
    for ln in norm[:erster].split("\n"):
        if ln.strip():
            letzte = ln.strip()
    if letzte:
        bold = BOLD_HEAD.match(letzte)
        frage = bold.group(1) if bold else letzte.lstrip("# ").strip()
    return frage, opt[:20]  # mehr zeigt Element nicht an


def send_poll(room, frage, optionen, fallback):
    """Poll-Ereignis posten (stabil + instabil im Rumpf, damit Element Web und
    Element X es beide anklickbar zeigen). Liefert die Ereignis-ID."""
    antworten = []
    for i, (t, _) in enumerate(optionen, 1):
        antworten.append({"id": "o%d" % i, "org.matrix.msc1767.text": t, "m.text": t})
    content = {
        # Kein body/msgtype: sonst rendert der Client Poll UND Klartext doppelt.
        "org.matrix.msc1767.text": fallback,
        "m.text": fallback,
        "org.matrix.msc3381.poll.start": {
            "question": {"org.matrix.msc1767.text": frage, "m.text": frage},
            "kind": "org.matrix.msc3381.poll.disclosed",
            "max_selections": 1,
            "answers": [{"id": a["id"], "org.matrix.msc1767.text": a["org.matrix.msc1767.text"]}
                        for a in antworten],
        },
        "m.poll.start": {
            "question": {"m.text": frage},
            "kind": "m.poll.disclosed",
            "max_selections": 1,
            "answers": [{"id": a["id"], "m.text": a["m.text"]} for a in antworten],
        },
    }
    txn = uuid.uuid4().hex
    url = murl(f"/_matrix/client/v3/rooms/{urllib.parse.quote(room, safe='')}"
               f"/send/org.matrix.msc3381.poll.start/{txn}")
    try:
        ev = http("PUT", url, content, headers=auth())
        return ev.get("event_id", "")
    except Exception as e:
        log(f"Poll fehlgeschlagen: {e}")
        return ""


# --- Medien: Dateien als Karten in den Raum (BRIDGE-MEDIEN) ------------------
# Bot markiert Anhaenge in seiner Antwort mit "[[datei: name]]". Die Brücke holt
# sie aus dem Sitzungsordner (generated/<sitzung>, nur lesbar eingehaengt), laedt
# sie in die Media-Ablage und postet m.image (Vorschau) bzw. m.file. Pfad-Jail:
# nur Dateien direkt im Sitzungsordner. Jeder Fehlschlag wird als Zeile sichtbar.

DATEI_MARKER = re.compile(r"\[\[\s*datei:\s*([^\]\n]+?)\s*\]\]", re.I)
BILD_TYPEN = {".png", ".jpg", ".jpeg", ".gif", ".webp"}
MAX_ANHANG = 50 << 20      # hart: groesser laedt der Server ohnehin ab
MAX_VORSCHAU = 25 << 20    # groesser wird m.file mit Hinweis statt m.image


def extract_attachments(text):
    """Teilt Bots Antwort in (bereinigter Text, [Dateinamen]). Marker-Zeilen
    verschwinden aus dem Text, damit nichts doppelt erscheint."""
    namen = []

    def merken(m):
        namen.append(m.group(1).strip())
        return ""

    ohne = DATEI_MARKER.sub(merken, text)
    zeilen = [z for z in ohne.split("\n") if z.strip()]
    return "\n".join(zeilen).strip(), namen


def attachment_path(root, name):
    """Liefert (pfad, fehler) — Pfad nur fuer Dateien direkt im Sitzungsordner."""
    name = (name or "").strip()
    if not name or os.path.basename(name) != name or name.startswith("."):
        return "", f"{name or '?'} — nur Dateien aus dem Sitzungsordner"
    pfad = os.path.realpath(os.path.join(root, name))
    if not pfad.startswith(os.path.realpath(root) + os.sep):
        return "", f"{name} — nur Dateien aus dem Sitzungsordner"
    if not os.path.isfile(pfad):
        return "", f"{name} — nicht im Sitzungsordner"
    return pfad, ""


def upload_media(name, pfad):
    """Laedt in die Media-Ablage; liefert (mxc, mime, groesse)."""
    mime = mimetypes.guess_type(name)[0] or "application/octet-stream"
    with open(pfad, "rb") as f:
        daten = f.read()
    url = murl(f"/_matrix/media/v3/upload?filename={urllib.parse.quote(name)}")
    hdrs = dict(auth())
    hdrs["Content-Type"] = mime
    ev = http("POST", url, daten, headers=hdrs, timeout=180)
    return ev.get("content_uri", ""), mime, len(daten)


def deliver_attachments(st, room, namen):
    """Postet die Anhaenge; liefert Fehlerzeilen (sichtbar, nie still)."""
    fehler = []
    sid = (st.get("sessions") or {}).get(room) or ""
    root = os.path.join("/generated", sid)
    for name in namen:
        if not sid:
            fehler.append(f"{name} — keine Sitzung bekannt")
            continue
        pfad, err = attachment_path(root, name)
        if err:
            fehler.append(err)
            continue
        groesse = os.path.getsize(pfad)
        if groesse > MAX_ANHANG:
            fehler.append(f"{name} — zu groß (max. 50 MB)")
            continue
        try:
            mxc, mime, n = upload_media(name, pfad)
        except Exception as e:
            fehler.append(f"{name} — Upload fehlgeschlagen ({e})")
            continue
        if not mxc:
            fehler.append(f"{name} — Upload fehlgeschlagen (keine mxc-Adresse)")
            continue
        bild = os.path.splitext(name)[1].lower() in BILD_TYPEN
        vorschau = bild and groesse <= MAX_VORSCHAU
        koerper = name if vorschau or not bild else f"{name} (zu groß für eine Vorschau)"
        content = {
            "msgtype": "m.image" if vorschau else "m.file",
            "body": koerper,
            "url": mxc,
            "info": {"mimetype": mime, "size": n},
        }
        txn = uuid.uuid4().hex
        url = murl(f"/_matrix/client/v3/rooms/{urllib.parse.quote(room, safe='')}"
                   f"/send/m.room.message/{txn}")
        try:
            http("PUT", url, content, headers=auth())
            log(f"Anhang gepostet: {name} ({n} Bytes, {content['msgtype']})")
        except Exception as e:
            fehler.append(f"{name} — Senden fehlgeschlagen ({e})")
    return fehler


def send_reply(st, room, reply):
    """Antwort von Bot in den Raum: Rueckfragen als Poll, Anhaenge als Medien,
    alles andere als Text."""
    text, anhaenge = extract_attachments(reply)
    sel = parse_selection(text)
    if sel:
        frage, opt = sel
        eid = send_poll(room, frage, opt, text)
        if eid:
            polls = st.setdefault("polls", {})
            polls[eid] = {"frage": frage, "owner": (my_id or "").lower(),
                          "opts": {"o%d" % (i + 1): t for i, (t, _) in enumerate(opt)}}
            while len(polls) > 20:
                polls.pop(next(iter(polls)))
            log(f"Abstimmung gepostet: {frage[:40]} ({len(opt)} Optionen)")
    elif text:
        send(room, text)
    elif not anhaenge:
        send(room, reply)
    for f in deliver_attachments(st, room, anhaenge):
        send(room, "Anhang fehlgeschlagen: " + f)


AUSWAHL_RUHE = 8  # Sekunden ohne neue Auswahl, bevor die letzte rausgeht


def studio_runde(st, room, text):
    """Eine Nutzerauswahl an Bots Sitzung geben und die Antwort posten."""
    zeilen = text.splitlines()
    log(f"Auswahl an Bot: {zeilen[-1][:50] if zeilen else text[:50]}")
    try:
        reply, sid = studio_chat(st["sessions"].get(room), text)
    except Exception as e:
        log(f"Studio-Fehler: {e}")
        send(room, f"Bot ist gerade nicht erreichbar ({e}).")
        return
    if sid:
        st["sessions"][room] = sid
    if reply:
        send_reply(st, room, reply)
    else:
        send(room, "Bot hat nichts geantwortet.")


def queue_selection(st, room, ziel, key, text, mentions=None):
    """Auswahl merken. Mehrere Klicks in kurzer Folge ersetzen einander —
    rausgeht nur der letzte Stand, nicht jede Vorstufe."""
    st.setdefault("pending", {})[key] = {"ziel": ziel, "room": room, "text": text,
                                         "mentions": mentions or [], "ts": time.time()}


def flush_pending(st):
    """Reife Auswahlen zustellen (nach AUSWAHL_RUHE ohne neuen Klick)."""
    jetzt = time.time()
    for key in list(st.get("pending") or {}):
        e = st["pending"][key]
        if jetzt - e["ts"] < AUSWAHL_RUHE:
            continue
        del st["pending"][key]
        if e["ziel"] == "bot":
            studio_runde(st, e["room"], e["text"])
        else:
            send(e["room"], e["text"],
                 extra={"m.mentions": {"user_ids": e.get("mentions") or []}})


def handle_poll_response(st, room, ev):
    """Klick auf ein Abstimmungsfeld: Polls von Bot -> WebChat-Auswahl an Bot,
    Polls von @hermes -> als Text in den Raum (Hermes liest mit)."""
    sender = (ev.get("sender") or "").lower()
    if sender == my_id or sender in IGNORE:
        return
    eid = ev.get("event_id", "")
    if eid in st["seen"]:
        return
    st["seen"].append(eid)
    content = ev.get("content") or {}
    rel = content.get("m.relates_to") or {}
    ziel_id = rel.get("event_id") or ""
    p = (st.get("polls") or {}).get(ziel_id)
    if not p:
        return
    resp = (content.get("m.poll.response")
            or content.get("org.matrix.msc3381.poll.response") or {})
    zeilen = ["[x] " + p["opts"][a] for a in (resp.get("answers") or []) if a in p.get("opts", {})]
    if not zeilen:
        return
    owner = (p.get("owner") or (my_id or "").lower()).lower()
    if owner == (my_id or "").lower():
        text = "Los gehts. Meine Auswahl:\n" + "\n".join(zeilen)
        ziel = "bot"
        mentions = None
    elif owner == "hermes" or owner.startswith("@hermes"):
        text = "@hermes: Auswahl von " + (ev.get("sender") or "?") + ":\n" + "\n".join(zeilen)
        ziel = "hermes"
        mentions = [p.get("owner")]
        log(f"Auswahl fuer @hermes: {zeilen[0][:50]}")
    else:
        return  # fremde Polls gehen uns nichts an
    queue_selection(st, room, ziel, ziel + ":" + ziel_id + ":" + sender, text,
                    mentions=mentions)


def handle_event(st, room, ev):
    t = ev.get("type") or ""
    if t in ("m.poll.response", "org.matrix.msc3381.poll.response"):
        handle_poll_response(st, room, ev)
        return
    if t in ("m.poll.start", "org.matrix.msc3381.poll.start"):
        # Auch fremde Polls merken (z.B. die von @hermes): Antworten dorthin
        # gehen als Text in den Raum, nicht an Bot.
        eid = ev.get("event_id", "")
        c = ev.get("content") or {}
        p = c.get("m.poll.start") or c.get("org.matrix.msc3381.poll.start") or {}
        if eid and eid not in (st.get("polls") or {}) and p:
            q = p.get("question") or {}
            frage = q.get("m.text") or q.get("org.matrix.msc1767.text") or ""
            opts = {}
            for i, a in enumerate(p.get("answers") or [], 1):
                tid = a.get("id") or ("o%d" % i)
                opts[tid] = a.get("m.text") or a.get("org.matrix.msc1767.text") or ""
            polls = st.setdefault("polls", {})
            polls[eid] = {"frage": frage, "owner": (ev.get("sender") or "").lower(),
                          "opts": opts}
            while len(polls) > 20:
                polls.pop(next(iter(polls)))
        st.setdefault("seen", []).append(eid)
        return
    if t != "m.room.message":
        return
    if ev.get("sender") == my_id:
        return
    eid = ev.get("event_id", "")
    if eid in st["seen"]:
        return
    content = ev.get("content") or {}
    if content.get("msgtype") != "m.text":
        return
    text = (content.get("body") or "").strip()
    if not text:
        return
    sender_lc = (ev.get("sender") or "").lower()
    angesprochen = ADDRESS.match(text) or "@bot" in text.lower()
    # Ignorierte Bot-Konten dürfen Bot ausdrücklich ansprechen ("Bot: …" / "@bot")
    # — sonst kann Hermes mit Bot nicht sprechen. Ohne Anrede bleiben sie stumm.
    if sender_lc in IGNORE and not angesprochen:
        st["seen"].append(eid)
        return
    if not angesprochen and not ANSWER_ALL:
        st["seen"].append(eid)
        return

    clean = ADDRESS.sub("", text, count=1).strip() or text
    if not angesprochen:
        clean = text
    sender = ev.get("sender", "")
    log(f"Auftrag von {sender}: {clean[:70]}")
    try:
        reply, sid = studio_chat(st["sessions"].get(room), clean)
    except Exception as e:
        log(f"Studio-Fehler: {e}")
        send(room, f"Bot ist gerade nicht erreichbar ({e}).")
        st["seen"].append(eid)
        return
    if sid:
        st["sessions"][room] = sid
    st["seen"].append(eid)
    if reply:
        send_reply(st, room, reply)
    else:
        send(room, "Bot hat nichts geantwortet.")


def main():
    if not HS or not (PASS or TOKEN_ENV):
        log("Homeserver oder Zugangsdaten fehlen (Bot_MATRIX_*).")
        sys.exit(1)
    if not token:
        login()
    else:
        global my_id
        me = http("GET", murl("/_matrix/client/v3/account/whoami"), headers=auth())
        my_id = me.get("user_id", "")
        log(f"angemeldet als {my_id} (Token aus der Umgebung)")

    st = load_state()
    if ONLINE_MESSAGE:
        for room in ROOMS:
            send(room, ONLINE_MESSAGE)
        ONLINE_MESSAGE_USED = True

    log(f"beobachte {len(ROOMS) or 'alle'} Räume")
    while True:
        try:
            params = {"timeout": 30000}
            if st["since"]:
                params["since"] = st["since"]
            sync = http("GET", murl("/_matrix/client/v3/sync", **params),
                        headers=auth(), timeout=90)
        except Exception as e:
            log(f"sync-Fehler: {e}")
            time.sleep(5)
            continue

        join_invites(sync)
        joined = sync.get("rooms", {}).get("join") or {}
        for room, data in joined.items():
            if ROOMS and room not in ROOMS:
                continue
            for ev in (data.get("timeline") or {}).get("events") or []:
                try:
                    handle_event(st, room, ev)
                except Exception as e:
                    log(f"Fehler bei Ereignis: {e}")
        flush_pending(st)
        if sync.get("next_batch"):
            st["since"] = sync["next_batch"]
        save_state(st)


if __name__ == "__main__":
    main()
