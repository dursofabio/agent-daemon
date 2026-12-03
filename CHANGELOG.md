# Changelog

Tutte le modifiche rilevanti a questo progetto sono documentate in questo file.

Il formato segue [Keep a Changelog](https://keepachangelog.com/it/1.1.0/) e il progetto adotta il [Semantic Versioning](https://semver.org/lang/it/).

## [Unreleased]

### Aggiunto
- Licenza PolyForm Noncommercial 1.0.0: solo uso non commerciale.
- Specifica **ARP v1** (Agent Run Protocol) fra daemon e server: stati delle run, fencing con `dispatch_token`, outbox, token di dispositivo e di run, capability. Versione OpenAPI 3.1 e spiegazione visuale del flusso.
- Documento di architettura delle librerie (driver, workspace, client, requisiti di un server ARP).
- `drivers`: contratto comune agli agenti, con eventi normalizzati, esito autorevole, hook unico dei permessi e registry.
- `drivers/process` (Unix): avvio dei CLI in un proprio gruppo di processi, arresto dell'intero gruppo (TERM, poi KILL), stdin asincrono, lettura a righe fino a 32 MiB.
- `drivers/claude`: driver per Claude Code via stream-json.
  - Permessi gestiti dall'hook; senza policy viene negato tutto.
  - Modalità dei permessi forzata a `default`: se il CLI parte in un'altra modalità, la run viene rifiutata.
  - Riconoscimento di ripresa rifiutata, sessioni avvelenate (rifiuto del modello, contesto esaurito), uso dei token per singola run.
  - Test su trascrizioni registrate da Claude Code 2.1.332 e smoke test opzionale con il CLI reale.
- `AGENTS.md` con scopo, struttura, comandi e convenzioni per gli agenti di coding; `CLAUDE.md` che lo importa.
- `CONTRIBUTING.md`, `.editorconfig` e configurazione di golangci-lint.
- CI su GitHub Actions: gofmt, `go vet`, `go test -race` su Linux e macOS, golangci-lint, lint dell'OpenAPI.
- ARP: canale di sveglia con formato proprio su due trasporti, `wake.sse` e `wake.websocket`, sull'endpoint `GET /daemons/{id}/wake` autenticato con il device token. Nuovo parametro `wake.keepalive_s`.

### Modificato
- ARP (bozza 0.2, OpenAPI `1.0.0-draft.2`) e documentazione resi agnostici rispetto al server: nessun framework, database o servizio realtime imposto. Il lato server è descritto come insieme di requisiti (claim atomico, sweeper, idempotenza).

### Rimosso
- ARP: la precedente capability di sveglia, legata a un protocollo realtime esterno, insieme a `wake.none` e all'endpoint `POST /wake/auth`. Senza capability `wake.*` il daemon usa solo il polling.
