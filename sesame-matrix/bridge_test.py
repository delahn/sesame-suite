#!/usr/bin/env python3
"""Tests für die Abstimmungsfelder der Brücke (Auswahl-Erkennung)."""

import unittest

import bridge


class AuswahlTest(unittest.TestCase):
    def test_normalisiert_einzeiler(self):
        # Modelle schreiben Optionen gern in eine Zeile — nur an " - " vor
        # einem Kreuz trennen, niemals "gross - Szene" zerreißen.
        got = bridge.normalize_tasks("- [x] A - [ ] B")
        self.assertEqual(got.split("\n"), ["- [x] A", "- [ ] B"])
        got = bridge.normalize_tasks("- [ ] gross - Szene")
        self.assertEqual(got.split("\n"), ["- [ ] gross - Szene"])

    def test_pars_rueckfrage(self):
        text = "**Welches Motiv?**\n- [ ] Katze\n- [x] Hund\n- [ ] Vogel"
        frage, opt = bridge.parse_selection(text)
        self.assertEqual(frage, "Welches Motiv?")
        self.assertEqual(opt, [("Katze", False), ("Hund", True), ("Vogel", False)])

    def test_pars_verklebter_einzeiler(self):
        # Echtes Muster aus dem Raum (24.12.): alles in einer Zeile, Marker ohne
        # Leerraum am Text ("…3D-Modell- [ ] Dasselbe…").
        text = ("**Welches Motiv soll ich als nächstes erzeugen?**- [ ] Katze freigestellt, "
                "ohne Sessel — sauberer Ausgangspunkt für ein 3D-Modell- [ ] Dasselbe Motiv "
                "nochmal als 3D über vecshape-bild-3d (schnell, ohne Textur)- [ ] Etwas ganz "
                "anderes, ich nenne es dir")
        frage, opt = bridge.parse_selection(text)
        self.assertEqual(frage, "Welches Motiv soll ich als nächstes erzeugen?")
        self.assertEqual([t for t, _ in opt], [
            "Katze freigestellt, ohne Sessel — sauberer Ausgangspunkt für ein 3D-Modell",
            "Dasselbe Motiv nochmal als 3D über vecshape-bild-3d (schnell, ohne Textur)",
            "Etwas ganz anderes, ich nenne es dir",
        ])

    def test_keine_auswahl(self):
        self.assertIsNone(bridge.parse_selection("ganz normaler Fließtext"))
        self.assertIsNone(bridge.parse_selection("**Frage**\n- [ ] nur eine Option"))

    def test_ohne_ueberschrift(self):
        frage, opt = bridge.parse_selection("- [ ] A\n- [ ] B")
        self.assertEqual(frage, "Auswahl")
        self.assertEqual(len(opt), 2)

    def test_maximal_20(self):
        zeilen = "\n".join("- [ ] Option %02d" % i for i in range(25))
        _, opt = bridge.parse_selection(zeilen)
        self.assertEqual(len(opt), 20)


class AuswahlQueueTest(unittest.TestCase):
    def test_klicks_ersetzen_sich(self):
        st = {}
        bridge.queue_selection(st, "r", "bot", "k1", "erste")
        bridge.queue_selection(st, "r", "bot", "k1", "letzte")
        self.assertEqual(len(st["pending"]), 1)
        self.assertEqual(st["pending"]["k1"]["text"], "letzte")
        bridge.queue_selection(st, "r", "hermes", "k2", "zweite")
        self.assertEqual(len(st["pending"]), 2)

    def test_rueckweg_an_hermes(self):
        alt, bridge.my_id = bridge.my_id, "@bot:matrix.example.com"
        try:
            st = {"polls": {"$p1": {"frage": "F?", "owner": "@hermes:matrix.example.com",
                                    "opts": {"o1": "Option A"}},
                  "$p2": {"frage": "G?", "owner": "@bot:matrix.example.com",
                          "opts": {"o1": "Option B"}}},
                  "seen": [], "pending": {}}
            ev1 = {"event_id": "$r1", "sender": "@nutzer:x",
                   "content": {"m.relates_to": {"event_id": "$p1"},
                               "m.poll.response": {"answers": ["o1"]}}}
            bridge.handle_poll_response(st, "r", ev1)
            k = "hermes:$p1:@nutzer:x"
            self.assertIn(k, st["pending"])
            self.assertTrue(st["pending"][k]["text"].startswith("@hermes: Auswahl von @nutzer:x"))
            self.assertEqual(st["pending"][k]["mentions"], ["@hermes:matrix.example.com"])
            ev2 = {"event_id": "$r2", "sender": "@nutzer:x",
                   "content": {"m.relates_to": {"event_id": "$p2"},
                               "m.poll.response": {"answers": ["o1"]}}}
            bridge.handle_poll_response(st, "r", ev2)
            self.assertEqual(st["pending"]["bot:$p2:@nutzer:x"]["ziel"], "bot")
            # fremde Polls bleiben unangetastet
            st["polls"]["$p3"] = {"frage": "H?", "owner": "@karl:x", "opts": {"o1": "X"}}
            ev3 = {"event_id": "$r3", "sender": "@nutzer:x",
                   "content": {"m.relates_to": {"event_id": "$p3"},
                               "m.poll.response": {"answers": ["o1"]}}}
            bridge.handle_poll_response(st, "r", ev3)
            self.assertNotIn("hermes:$p3:@nutzer:x", st["pending"])
            self.assertNotIn("bot:$p3:@nutzer:x", st["pending"])
        finally:
            bridge.my_id = alt


class MedienTest(unittest.TestCase):
    def test_marker_und_text(self):
        text = ("Hier die Ergebnisse:\n[[datei: katze.png]]\n[[datei:katze.glb]]\n"
                "Viel Spaß!")
        t, namen = bridge.extract_attachments(text)
        self.assertEqual(namen, ["katze.png", "katze.glb"])
        self.assertEqual(t, "Hier die Ergebnisse:\nViel Spaß!")

    def test_marker_nur(self):
        t, namen = bridge.extract_attachments("[[datei: katze.glb]]")
        self.assertEqual(namen, ["katze.glb"])
        self.assertEqual(t, "")

    def test_pfad_jail(self):
        import os
        import tempfile
        root = tempfile.mkdtemp()
        offen = os.path.join(root, "a.png")
        with open(offen, "wb") as f:
            f.write(b"x")
        pfad, err = bridge.attachment_path(root, "a.png")
        self.assertEqual(pfad, offen)
        self.assertEqual(err, "")
        # Punktfassung im Namen bleibt gueltig ("a..b.png" ist ein Dateiname)
        offen2 = os.path.join(root, "a..b.png")
        with open(offen2, "wb") as f:
            f.write(b"x")
        self.assertEqual(bridge.attachment_path(root, "a..b.png")[0], offen2)
        for schlecht in ("../a.png", "sub/a.png", "..", ".", "", "x/y.png", ".versteckt"):
            pfad, err = bridge.attachment_path(root, schlecht)
            self.assertEqual(pfad, "", schlecht)
            self.assertTrue(err, schlecht)
        _, err = bridge.attachment_path(root, "fehlt.png")
        self.assertIn("nicht", err)


if __name__ == "__main__":
    unittest.main()
