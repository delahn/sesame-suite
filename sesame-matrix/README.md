# Brücke Matrix <-> Studio

Ein Matrix-Konto allein antwortet nicht: es braucht etwas, das die Nachrichten
liest, sie an die Studio-Sitzung gibt und die Antwort zurückschreibt. Das ist
dieser Container.

## Wie es funktioniert

1. Die Brücke meldet sich mit dem Konto aus `bot-matrix.env` an (Passwort, sonst
   Token) und nimmt offene Einladungen selbst an.
2. Sie liest den Ereignisstrom (`/sync`) und sucht Nachrichten, die **angesprochen**
   sind: Text beginnt mit `Bot:` (oder `bot,` / `@bot:`), oder `@bot` kommt darin vor.
3. Angesprochene Texte gehen an `POST /api/chat` des Studios. Pro Raum gibt es eine
   feste Sitzung, damit Bot den Faden behält.
4. Die Antwort geht als Nachricht zurück in den Raum, lange Antworten in Stücken.

Nachrichten von Bots werden ignoriert, solange sie nicht mit `Bot:` beginnen —
sonst schreiben sich zwei Agenten gegenseitig zu.

## Voraussetzungen

- **Unverschlüsselter Raum.** Verschlüsselte Räume (Megolm) kann diese Brücke nicht
  lesen; das bräuchte Olm-Krypto und einen eigenen Geräteschlüssel.
- Zugangsdaten in `bot-matrix.env` neben der `docker-compose.yml`:

```
Bot_MATRIX_HOMESERVER=https://…
Bot_MATRIX_USER=bot
Bot_MATRIX_PASS=…
```

`Bot_MATRIX_TOKEN` geht auch, dann entfällt das Passwort.

## Einstellungen

- `MATRIX_ROOMS` — Raum-IDs mit Komma; leer = alle beigetretenen Räume
- `STUDIO_URL` — Standard `http://hermes:8899`
- `STATE_DIR` — Ablage für Sitzungszuordnung und Leseposition (Standard `/state`)
- `ONLINE_MESSAGE` — einmalige Meldung beim Start (z. B. „Brücke ist online")

## Betrieb

```
docker compose up -d matrix
docker logs -f sesame-matrix
```

Der Zustand liegt in `./matrix-state`. Wird sie gelöscht, liest die Brücke den
Raumverlauf erneut ein und antwortet auf alles, was sie noch nicht kennt —
deshalb bleibt der Ordner stehen.
