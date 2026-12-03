# AGENTS.md

Istruzioni per gli agenti di coding (e per le persone) che lavorano su questo repo.

## Scopo

`agent-daemon` è un daemon locale in Go che esegue i CLI degli agenti di coding (Claude Code, Codex, opencode…) sul laptop dello sviluppatore, per conto di un server centrale. Daemon e server parlano **ARP v1** (Agent Run Protocol).

- Il protocollo è **agnostico rispetto al server**: qualsiasi stack che implementa ARP v1 deve poter usare il daemon. Non introdurre dipendenze da un framework o da un database lato server.
- Regole del protocollo: [`docs/protocol-spec/README.md`](docs/protocol-spec/README.md). Forme di richieste e risposte: [`openapi.yaml`](docs/protocol-spec/openapi.yaml). In caso di conflitto vale il README.
- Design delle librerie: [`docs/ARCHITETTURA-librerie.md`](docs/ARCHITETTURA-librerie.md).

## Struttura

| Package | Ruolo | Stato |
|---|---|---|
| `drivers` | contratto comune: eventi normalizzati, esito, hook dei permessi, registry | fatto |
| `drivers/process` | avvio e arresto dei processi (gruppi di processi, stdin asincrono, righe fino a 32 MiB), solo Unix | fatto |
| `drivers/claude` | driver Claude Code via stream-json | fatto |
| `drivers/codex`, `drivers/acp` | driver Codex app-server e ACP generico | da fare |
| `arp` | tipi del protocollo condivisi da client e server: `arp.Time` (RFC 3339 ms UTC), helper dei path, `Problem`, array obbligatori mai `null` | fatto |
| `client` | client ARP: chiamate tipizzate, classificazione degli errori, batcher degli eventi, outbox durevole, sveglia SSE/WebSocket | fatto |
| `redact` | redazione dei segreti in testo e JSON | fatto |
| `fakeboard`, `cmd/fakeboard` | server ARP finto in memoria con orologio iniettabile e `Sweep()` esplicito, per i test | fatto |
| `conformance` | test d'integrazione `client` ↔ `fakeboard` sui punti di §14 della specifica | fatto |
| `workspace` | `Manager`: `Startup` (recupero dopo un crash), `Prepare` e `Run.Finalize` per ogni run, `GC`. Compone i sottopackage qui sotto | fatto, solo Unix |
| `workspace/gitx` | git da CLI tramite `drivers/process`: senza prompt, hook e firme, con timeout che uccide il gruppo | fatto |
| `workspace/worktree` | snapshot del checkout locale con indice privato, worktree collegata, ref nascosti `refs/agentd/…`, adozione del branch solo con proprietario uguale, finalizzazione | fatto |
| `workspace/layout` | cartelle delle run con path congelato, `.task_owner`, flock su `.task_lock` | fatto |
| `workspace/inject` | brief fra marker e altri file con ripristino byte per byte, manifest per il recupero, skip-worktree | fatto |
| `workspace/assets` | skill per digest (tar.gz sicuro) e config MCP in file 0600 | fatto |
| `workspace/gc` | regole di pulizia (2 h, +24 h, 14 giorni, 72 h dopo un 404) | fatto |
| `cmd/agentd` | il daemon da installare | da fare |

## Comandi

```sh
gofmt -l .                                             # deve restituire niente
go vet ./...
go test -race ./...                                    # nessun CLI reale, nessuna quota
golangci-lint run ./...                                # configurazione in .golangci.yml
npx -y @redocly/cli lint docs/protocol-spec/openapi.yaml   # se tocchi l'OpenAPI
AGENTD_SMOKE=1 go test ./drivers/claude -run Smoke -v  # CLI claude reale: consuma quota, solo su richiesta
```

Requisiti: Go (versione in `go.mod`), macOS o Linux. La CI (`.github/workflows/ci.yml`) esegue gofmt, vet, test con `-race`, golangci-lint e il lint dell'OpenAPI.

## Convenzioni

**Processi e driver**
- **Solo `drivers/process` avvia processi.** Nessun altro package usa `os/exec` per lanciare CLI di agenti o git (`workspace/gitx` passa da lì): serve il gruppo di processi per poterli fermare tutti (TERM, attesa del gruppo, KILL).
- `Session.Events()` è **con perdite**: serve solo a UI e log. `Session.Wait()` è l'**unica** fonte di verità sull'esito e non deve dipendere da chi legge gli eventi.
- **Mai `bypassPermissions`** (né gli equivalenti degli altri provider, come `danger-full-access` o `allow_always`). Ogni richiesta di permesso passa dall'hook `OnPermission`; senza policy si nega tutto.
- **Mai toccare il checkout dello sviluppatore**: né indice, né HEAD, né branch, né stash, né file. Si lavora solo in worktree collegate e con indici privati; il lavoro dell'agente non si cancella mai, al massimo finisce in un ref `refs/agentd/leftovers/…`.
- I segreti (token di run) non vanno mai in argv: si passano via file 0600 o variabile d'ambiente.
- Un'uscita pulita senza evento di risultato è un fallimento; la risposta finale è solo il testo dopo l'ultimo tool call, e un output vuoto resta vuoto.

**Test**
- I test dei driver riproducono **trascrizioni registrate dal CLI reale**, con la versione del CLI nel nome del file (es. `claude-2.1.332-tools.jsonl`). Il binario di test fa da CLI finto (vedi `drivers/claude/fakecli_test.go`).
- Le trascrizioni vanno **anonimizzate** prima del commit: niente path personali, nomi utente, email, token, id di organizzazione.
- Le lezioni del catalogo in [`docs/ARCHITETTURA-librerie.md` §8](docs/ARCHITETTURA-librerie.md#8-catalogo-delle-lezioni-selezione-da-trasformare-in-test) vanno trasformate in test quando si implementa il pezzo a cui si riferiscono. Nel nome o nel commento del test cita il numero della lezione.
- Gli smoke test con CLI reali restano dietro `AGENTD_SMOKE=1` e non girano in CI.

**Protocollo**
- Una modifica al contratto ARP va fatta in **entrambi** i file della specifica (README e `openapi.yaml`), mantenendo la compatibilità additiva descritta in §10. Una rottura richiede `/api/arp/v2`.
- HTTP è la verità: il canale di sveglia porta solo segnali senza contenuto, e il claim non passa mai da lì.
- I path degli endpoint si costruiscono **solo** con gli helper di `arp` (`arp.PathClaim(id)`…); le date sono `arp.Time`.
- Il `fakeboard` segue la specifica alla lettera: se un test d'integrazione fallisce, si corregge il lato sbagliato (o la specifica), non si adatta il fake al client.

## Lingua

- **Documentazione** (README, `docs/`, CHANGELOG, questo file) in **italiano**.
- **Identificatori**, commenti nel codice, messaggi di errore, nomi di campi ed endpoint del protocollo in **inglese**.

## Vincolo: nessun riferimento a terzi

Il repo è pubblico. Non nominare persone, aziende, datori di lavoro, progetti di altri o piattaforme concorrenti: né nel codice, né nella documentazione, né nelle trascrizioni, né nei messaggi di commit. Si possono nominare solo:
- gli agenti che il daemon guida (Claude Code, Codex, opencode, gli agenti ACP…);
- le librerie e gli standard tecnici usati (Go, SSE, WebSocket, OpenAPI…).

Prima di ogni commit, fai un grep sulle modifiche per controllare che non entrino riferimenti di questo tipo.

## CHANGELOG

Ogni modifica rilevante aggiorna [`CHANGELOG.md`](CHANGELOG.md), sezione `[Unreleased]`, nel formato Keep a Changelog (`Aggiunto`, `Modificato`, `Rimosso`, `Corretto`…).
