# sesame-mcp

Der Hub als MCP-Schnittstelle für Agenten.

Ein Agent, der curl-Zeilen zusammensetzt, vertut sich an Quoting, Adressen und
Feldnamen. Hier gibt es für jede Aufgabe genau ein Werkzeug mit benannten
Feldern — weniger Freiheitsgrade, weniger Fehler.

Der Server redet JSON-RPC 2.0 über stdio (zeilenweises JSON) und ist bewusst
dünn: jede Werkzeugausführung ist ein HTTP-Aufruf an den Hub. Die Schnittstelle
selbst beschreibt der Hub (`GET /api`, `/api.md`) — hier steht keine zweite
Wahrheit.

## Werkzeuge

| Werkzeug | Wirkung |
|---|---|
| `fleet` | Rechner, online, `worker`, Fassungen, Werkzeuge |
| `job_submit` | Auftrag einreihen (Rohbefehl oder Workflow-Vorlage) |
| `job_status` | Aufträge ansehen (mit ID einen einzelnen) |
| `job_cancel` | Auftrag zurückziehen |
| `files_put` / `files_get` / `files_list` | Tauschordner |
| `workflows_list` / `workflows_get` | Vorlagen |
| `idle` | seit wann ohne Auftrag |
| `machine_update` / `machine_wake` | Aktualisieren, wecken |
| `api_docs` | vollständige Schnittstelle als Markdown |

## Einbau (Studio)

```yaml
mcp_servers:
  sesame:
    command: /opt/studio/bin/sesame-mcp
    args:
      - --hub
      - http://hub:8080
    enabled: true
```

Adresse auch über `SESAME_HUB` möglich. `--tools` listet die Werkzeuge ohne
Client (zum Prüfen).
