#!/usr/bin/env python3
"""Poll-Frage von @hermes in den Raum stellen (anklickbares Abstimmungsfeld).

Aufruf: python3 poll_frage.py "Frage?" "Option 1" "Option 2" [...]
Antworten der Klicker sammelt die Bruecke (8 s Ruhe) und schreibt sie als Text
in den Raum ("@hermes: Auswahl von …").
"""
import json
import os
import sys
import uuid
import urllib.request

ROOM = "!room:matrix.example.com"
HS = "https://matrix.example.com"


def token():
    for line in open(os.path.expanduser("~/.hermes/.env"), encoding="utf-8"):
        parts = line.rstrip("\n").split("=", 1)
        if len(parts) == 2 and parts[0] == "MATRIX_ACCESS_TOKEN":
            return parts[1].strip().strip('"').strip("'")
    raise SystemExit("kein Token in ~/.hermes/.env")


def main():
    if len(sys.argv) < 4:
        raise SystemExit(__doc__)
    frage, optionen = sys.argv[1], sys.argv[2:21]
    antworten = [{"id": "o%d" % i, "org.matrix.msc1767.text": t, "m.text": t}
                 for i, t in enumerate(optionen, 1)]
    fallback = frage + "\n" + "\n".join("- [ ] " + t for t in optionen)
    content = {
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
    req = urllib.request.Request(
        f"{HS}/_matrix/client/v3/rooms/{ROOM}/send/org.matrix.msc3381.poll.start/{uuid.uuid4().hex}",
        data=json.dumps(content).encode(),
        headers={"Content-Type": "application/json", "Authorization": "Bearer " + token()},
        method="PUT")
    with urllib.request.urlopen(req, timeout=30) as r:
        print("Poll:", json.load(r).get("event_id", ""))


if __name__ == "__main__":
    main()
