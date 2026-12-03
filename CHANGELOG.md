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

- `arp`: tipi del protocollo condivisi da client e server, con date in RFC 3339 al millisecondo in UTC, helper dei path, errori RFC 9457 e array obbligatori mai `null`.
- `client`: client ARP del daemon.
  - Chiamate tipizzate per tutti gli endpoint, con header ARP e classificazione degli errori secondo la tabella della specifica.
  - Batcher degli eventi (`seq`, limiti di 500 eventi e 1 MiB, troncamento a 64 KiB, redazione) e invio di uso dei token e sessione.
  - Outbox durevole (file 0600, fsync, rename atomico) con replay prima di `recover-orphans`, quarantena e `fail` sintetico.
  - Canale di sveglia su SSE e WebSocket con watchdog del keepalive e backoff con jitter.
- `redact`: redazione di chiavi, token, JWT, PEM, stringhe di connessione e `KEY=value` sensibili, in testo e JSON.
- `fakeboard` e `cmd/fakeboard`: server ARP finto in memoria, con orologio iniettabile, sweeper esplicito, iniezione di guasti e sveglia SSE/WebSocket.
- `conformance`: test d'integrazione fra client e fakeboard su tutti i punti di conformità della specifica.
- `workspace` (Unix): preparazione e chiusura della cartella di ogni run.
  - Worktree collegata creata da uno snapshot del checkout locale con indice privato, senza toccare indice, HEAD, branch e stash dello sviluppatore; ref nascosti contro il `git gc`; branch che prosegue solo se il proprietario coincide.
  - Cartelle con path congelato alla prima run, proprietario e lock; recupero dopo un crash, con il lavoro salvato in un ref di residui.
  - Brief fra marker in `CLAUDE.md`/`AGENTS.md` con ripristino byte per byte; skill scaricate per digest ed estratte in modo sicuro; config MCP in un file 0600 con il token di run solo negli header.
  - Finalizzazione a ogni uscita: i file iniettati non arrivano mai sul branch, anche se l'agente li committa.
  - Pulizia periodica che non tocca mai il checkout dello sviluppatore né cartelle con proprietario vivo.
  - File segreti non tracciati (`.env`, chiavi, `.netrc`…) mai inclusi: bloccano lo snapshot con un messaggio chiaro e alla chiusura finiscono nei residui locali.
  - Limite di dimensione alla chiusura (2000 file / 200 MiB): oltre, il lavoro va nei residui invece che in un commit.
  - Una cartella per agente: due agenti sullo stesso subject non si bloccano a vicenda.
  - Retry interni sul download delle skill; se gli errori transitori persistono la run fallisce con `asset_unavailable`.
- `drivers`: `RunSpec.MCPConfigFile`; il driver Claude passa a `--mcp-config` il path del file invece del JSON, così il token non finisce in argv.

- `drivers/discovery`: ricerca del CLI (override, PATH, shell di login con alias neutralizzati, cache con scadenza) e sonda della versione con verdetti confermati e versione minima. Il driver Claude la usa e passa al CLI il PATH della shell di login quando serve.
- Driver Claude: errori di rete o del provider classificati come `provider_network` (ritentabile) solo se nessun tool è partito.
- `workspace`:
  - `CLAUDE.md` come symlink a un file dentro la worktree (es. `AGENTS.md`) è supportato;
  - le modifiche dell'agente al file del brief vengono conservate, togliendo solo il nostro blocco; se il blocco è stato alterato, la versione dell'agente finisce in un ref nascosto;
  - ogni run ha un `TMPDIR` privato, rimosso alla chiusura.
- `client`: `FetchSkill` per scaricare le skill senza timeout totale, con watchdog d'inattività; `PollActionOf` per decidere dal poll di stato; esito `OutcomeSuperseded`.

### Corretto
- Driver Claude:
  - le regole `allow` nei settings dell'utente o del repo non scavalcano più l'hook dei permessi: il CLI parte senza setting source e il brief gli viene passato esplicitamente;
  - il timer di inattività non scatta più mentre la policy decide un permesso, né dopo il frame finale;
  - i tool in background sono forzati in primo piano, e se partono comunque la run fallisce invece di chiudersi con una risposta prematura;
  - il rifiuto di un sotto-agente non avvelena più la sessione principale; gli errori 400 sulla storia della conversazione sì;
  - le variabili del daemon non arrivano più all'agente;
  - uso dei token attribuito per modello.
- Client:
  - un 404 o un 401 senza problem document (proxy, deploy) è transitorio e non ferma più l'agente;
  - uno stato terminale al poll ferma l'agente;
  - un esito scavalcato dal server non viene più contato come consegnato;
  - l'outbox adotta i file temporanei rimasti da un crash invece di cancellarli;
  - il device token non cambia più al rinnovo;
  - le connessioni HTTP morte vengono chiuse dopo due heartbeat falliti;
  - la redazione copre altri formati di token.
- `drivers/process`: dopo l'uscita del processo principale non si manda più alcun segnale al suo gruppo, che poteva essere stato riassegnato a un processo estraneo. I processi rimasti vengono chiusi all'uscita del leader, prima di raccoglierlo.
- Workspace: un branch riscritto sotto la baseline non viene più consegnato come lavoro; una worktree cancellata a mano non blocca più il branch che prosegue.

### Modificato
- ARP (bozza 0.2, OpenAPI `1.0.0-draft.2`) e documentazione resi agnostici rispetto al server: nessun framework, database o servizio realtime imposto. Il lato server è descritto come insieme di requisiti (claim atomico, sweeper, idempotenza).
- ARP, chiarimenti emersi dall'implementazione:
  - nuovo codice d'errore `forbidden` (403);
  - campo `detail` negli eventi `error`;
  - `capabilities` nel corpo di `start`;
  - header ARP dichiarati su tutti gli endpoint del daemon;
  - tipi di evento sconosciuti scartati senza errore;
  - `fail` sintetico per un `complete` in quarantena, con 401 e 403 che non contano come rifiuti;
  - `dispatch_token` ammesso nell'outbox;
  - keepalive WebSocket che conta anche ping e pong;
  - branch che prosegue anche con sessione avvelenata.
  - nuovo motivo di fallimento ritentabile `asset_unavailable`, per skill non scaricabili a causa di errori transitori.
- ARP bozza 0.3 (OpenAPI `1.0.0-draft.3`):
  - 404 e 401 sono distruttivi solo con il problem document giusto;
  - uno stato terminale al poll ferma l'agente;
  - il device token non ruota;
  - un `daemon_id` appartiene a un solo utente;
  - un solo processo per profilo;
  - comandi dell'heartbeat ripetuti finché valgono, con `stop_run` documentato;
  - `deregister` documentato;
  - sveglia quando una run finita sblocca lavoro;
  - claim non consegnati rimessi subito in coda;
  - run dimenticate chiuse dal server;
  - lease di preparazione che esenta dal `dispatch_timeout`, con il nuovo limite `prepare_max_s` imposto dal daemon.
- Documento di architettura: lezioni 29–46 dal lavoro sul protocollo, sul driver Claude e sul workspace.

### Rimosso
- ARP: la precedente capability di sveglia, legata a un protocollo realtime esterno, insieme a `wake.none` e all'endpoint `POST /wake/auth`. Senza capability `wake.*` il daemon usa solo il polling.
