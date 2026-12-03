# Architettura: librerie riutilizzabili per eseguire agenti di coding

> Bozza del 2026-12-03. Descrive driver degli agenti, daemon e requisiti per il lato server del protocollo.
> Legenda: **[proposta]** = scelta di design ancora da validare con l'implementazione.

---

## 1. Il quadro: cinque pezzi, quattro riutilizzabili

```
┌───────────────────────────── laptop ─────────────────────────────┐
│  daemon (app sottile)                                            │
│   ├─ runner-client   ← protocollo con il server (claim, eventi)  │
│   ├─ workspace       ← repo, worktree, brief, skill, MCP, GC     │
│   └─ agent-drivers   ← Claude / Codex / ACP / … dietro 1 API     │
└──────────────────────────────┬───────────────────────────────────┘
                               │ HTTP (verità) + SSE/WebSocket (solo "sveglia")
┌──────────────────────────────┴───────────────────────────────────┐
│  server ARP (qualsiasi stack)                                    │
│   ├─ lato server ARP     ← runtime, run, claim, sweeper, eventi  │
│   └─ app ospite (board)  ← storie, criteri, gate, VCS, PM        │
└──────────────────────────────────────────────────────────────────┘
        + protocol-spec (OpenAPI + capability) condivisa dai due lati
```

| Pezzo | Riutilizzabile? | Cosa contiene | Chi altro lo può usare |
|---|---|---|---|
| **agent-drivers** | sì | pilotaggio dei CLI degli agenti, eventi normalizzati, gestione processi, discovery | daemon, runner in CI, app desktop, tool interni, bot |
| **workspace** | sì | cache dei repo, worktree, snapshot del checkout locale, iniezione di brief, skill e MCP, GC | qualunque app che fa lavorare un agente su un repo |
| **runner-client** | sì, ma legato al protocollo | claim, lease, outbox, invio eventi, cancellazione | ogni client che parla il nostro protocollo |
| **protocol-spec** | sì | contratto daemon ↔ server, versionato con capability | i due lati, in qualunque linguaggio |
| **lato server ARP** | sì, in qualunque linguaggio | metà server del protocollo, modello dati delle run, sweeper, eventi realtime (requisiti in §6) | qualunque app che vuole "agenti che lavorano su X" |
| app ospite / daemon | no | dominio (storie, criteri, gate, VCS) e cucitura | — |

**Il principio che rende tutto riutilizzabile:** il server non conosce i vendor degli agenti (vede solo eventi normalizzati), e le librerie non conoscono le storie (lavorano su una "run" con un soggetto generico).

---

## 2. Linguaggio

**Scelta: Go** (alternativa valutata: TypeScript su Bun), sulla base di questi argomenti:
- Gruppi di processi, Job Object su Windows, `flock`, binario statico, auto-sostituzione atomica: tutto nativo in Go. In TypeScript servirebbero add-on nativi.
- Svantaggio: non esiste un SDK ACP Go ufficiale verificato. Un client ACP proprio è JSON-RPC su stdio: è lavoro contenuto.
- Uso da altri linguaggi: il daemon espone una piccola API HTTP locale, così un'app scritta in un altro linguaggio sulla stessa macchina usa i driver senza re-implementarli.
- **Sveglia:** il protocollo definisce un formato proprio (spec §9) su SSE o WebSocket. SSE si legge con la sola `net/http`; il WebSocket serve solo se il server non offre SSE.
- Librerie Go previste: `zalando/go-keyring` (keychain), `kardianos/service` (servizio launchd/systemd/Windows), `creativeprojects/go-selfupdate` (aggiornamenti), `coder/websocket` (solo per `wake.websocket`), git via CLI.

**Proposta:** librerie Go (`agentdrivers`, `workspace`, `runnerclient`) + daemon Go + `protocol-spec` in OpenAPI. Il server è libero: basta che implementi ARP v1. Se il team preferisce TypeScript, il design non cambia, ma la gestione dei processi diventa il punto debole.

---

## 3. agent-drivers

### 3.1 API pubblica [proposta]

```
driver := registry.Get("claude")                    // provider descriptor + driver
session, err := driver.Start(ctx, RunSpec{
    Workdir, Prompt, Model, Effort,
    Resume   { SessionID, Expected bool },
    Limits   { IdleTimeout, FirstProgressTimeout, HardTimeout },
    MCP      { Managed bool, Servers... },          // assente = eredita, {} = gestito e rigido
    Args     { Extra, Custom },                     // filtrati con blocklist per provider
    Env      { ... },                               // merge con allow/deny list
    ProviderOptions { ... },                        // campi specifici, tipizzati
})
for ev := range session.Events() { ... }            // stream con perdite: SOLO per UI/log
res := session.Wait()                               // UNICA fonte di verità sull'esito
session.Steer(text)  // → Delivered | TurnEnded | Unsupported   (se Caps.CanSteer)
session.Cancel()
```

**Eventi normalizzati** (unione piatta):
- `text.delta`, `thinking.delta`;
- `tool.start{callId,name,input}`, `tool.end{callId,output,status}`;
- `session{id}`: id della sessione pubblicato **presto**, per non perderlo se il processo crasha;
- `usage{cumulative}`, `rateLimit`, `log`, `turn.end`;
- `parentId` per i sotto-agenti;
- `raw` opzionale, per il debug.

**Risultato:**
- `status`: completed | failed | aborted | timeout | cancelled;
- `output`: solo la risposta finale, **vuota se fallita**;
- `error`, `sessionId`, `usage` per modello (bucket esclusivi: input / output / cacheRead / cacheWrite), `noToolCallsStarted`;
- `resume`: rejected | transient | notRejected | unknown.

**Capability per provider** (descrittore nel registry):
- `canResume`, `resumeRejectionDetectable`;
- `canSteer` (via controlHooks | rpcSteer | slashSteer | hookRelay);
- `streamsToolStart`;
- `usage` (mid / final / cumulative);
- `effortVia`, `promptVia` (stdin | argv | rpc), `cancelVia` (rpc | signal);
- file del brief (`CLAUDE.md` / `AGENTS.md` / …), cartella delle skill, modalità di iniezione MCP;
- versione minima, flag bloccati.

### 3.2 Moduli interni
1. **core:** tipi; contratto di finalizzazione; scelta della risposta finale (testo dopo l'ultimo tool call); filtro degli argomenti custom.
2. **process** (**l'unico che può creare processi**):
   - gruppo di processi su Unix, Job Object creato sospeso su Windows;
   - chiusura TERM → attesa che sparisca **il gruppo** → KILL;
   - stdin scritto su una goroutine separata;
   - lettore a righe con limite;
   - coda di stderr;
   - diagnostica per argv troppo lunghi e per stub npm.
3. **jsonrpc:** client stdio con richieste pendenti, timeout per metodo, gestione delle richieste dal server, gate sulle notifiche.
4. **driver per famiglia** (v1 = tre):
   - **stream-json (Claude):** `claude -p --output-format stream-json --input-format stream-json --verbose --include-partial-messages`;
     - stdin **resta aperto** perché le `control_request` aspettano risposta;
     - permessi gestiti da noi, `AskUserQuestion` disabilitato;
     - `--resume`; attribuzione dei turni tramite uuid del comando;
     - baseline dell'uso su resume.
   - **codex app-server:** `initialize` → `thread/start|resume` (con `excludeTurns`, `project_doc_max_bytes` alzato) → `turn/start`, poi `turn/steer` / `turn/interrupt`;
     - approvazioni gestite da noi;
     - filtro per `threadId` e gate del turno;
     - `CODEX_HOME` per singola run.
   - **ACP generico:** `initialize` → `session/new|load|resume` → `session/prompt`, poi `session/cancel` o kill del gruppo;
     - permessi gestiti da noi (mai `allow_always`, mai rispondere `cancelled`);
     - host per i terminali;
     - normalizzazione dei tre formati di enum;
     - attesa di silenzio di 250 ms dopo la risposta;
     - aggiornamenti bloccati finché il prompt non è inviato;
     - effort riletto dopo averlo impostato;
     - rilevamento dei panic su stderr.
5. **providers:** registry dei descrittori.
6. **discovery:**
   - override via env, poi `PATH`, poi **la shell di login** (un daemon avviato da GUI o launchd non ha il PATH di nvm, brew, mise), poi i percorsi noti delle app;
   - sonda della versione con timeout e verdetti confermati prima di disattivare un runtime;
   - catalogo dei modelli.

**Dopo la v1:** Cursor (relay degli hook + tracciamento delle shell in background), Copilot, Qwen, OpenCode in modalità run, pool di processi già pronti, instradamento dei `.ps1` su Windows.

**Note sui provider:**
- **Copilot non usa ACP**;
- **OpenCode** sceglie per ogni run fra `run` e `acp`.

### 3.3 Politica dei permessi: decisione da prendere
La via più semplice è far girare **tutti** gli agenti in modalità "consenti tutto" (Claude `bypassPermissions`, Codex `danger-full-access`, ACP risposte automatiche "allow"). Ha una ragione: le modalità che chiedono il permesso fermano una run senza persona davanti, e su macOS la sandbox di Codex blocca il DNS.

Avere regole nostre significa **attivare le modalità che chiedono**, provider per provider:
- **Claude:** niente `bypassPermissions`. Le richieste arrivano come `can_use_tool` sul protocollo di controllo e rispondiamo noi.
- **Codex:** una policy di approvazione che chiede, più una sandbox diversa da `danger-full-access`. Da provare su macOS per il problema DNS (lezione 27).
- **ACP:** il comportamento varia da agente ad agente. Alcuni chiedono sempre, altri mai.
- In tutti i casi serve una **lista di auto-consenso per provider** (lettura, modifica di file nella worktree, comandi di test noti), altrimenti ogni tool call diventa una richiesta.

Proposta:
- il driver espone un **hook di policy** unico, `OnPermission(request) → allow | deny(reason)`, alimentato dalle richieste native: `can_use_tool` di Claude, approvazioni Codex, `request_permission` ACP;
- l'app decide: niente push su `main`, niente scritture fuori dalla worktree, niente rete fuori dalla allowlist;
- questo **non è un confine di sicurezza**: uno script lanciato dall'agente può aggirarlo. Restano quindi sandbox del sistema operativo (srt), protezione dei branch e credenziali con ambito limitato.

### 3.4 Test
- **CLI finti:** il binario di test si ri-esegue in "modalità CLI" scelta da una variabile d'ambiente.
- **Trascrizioni registrate** dai CLI reali, con nome che include la versione del CLI, riprodotte dal finto.
- **Test di contratto uguali per ogni driver:** uso dei token, resume, cancellazione, "nessun processo fuori dal supervisore".
- **Smoke test con agenti veri** attivati da un flag, perché consumano quota.

---

## 4. workspace

**Layout:**
- `<root>/<workspace>-<coda-id>/<CHIAVE-ISSUE>-<coda-id-subject>-<coda-id-agente>/` (una cartella per agente: due agenti sullo stesso subject non si bloccano) con dentro `workdir/`, `logs/`, la home del provider (es. `CODEX_HOME`), `.task_owner`, `.task_lock`.
- Si usa la **coda** dell'UUIDv7, perché l'inizio è un timestamp condiviso da run create insieme.
- Il path deciso alla prima run viene congelato, così rinominare la issue non sposta la cartella.

**Proprietà e vita della cartella:**
- `.task_owner` indica chi la possiede;
- un `flock` su `.task_lock`, tenuto dal daemon e non da un processo figlio, risponde a "il proprietario è vivo?";
- una cartella senza proprietario ma con contenuto non si cancella mai.

**Cache dei repo:**
- repo bare, chiave = URL normalizzato (HTTPS e SSH condividono la cache);
- refspec su `refs/remotes/origin/*`; `remote set-head --auto` dopo ogni fetch;
- git senza prompt (`GIT_TERMINAL_PROMPT=0`, `GCM_INTERACTIVE=never`) e con timeout che uccide l'albero di processi;
- lock per repo, con priorità al lavoro sulle run;
- timbro esplicito di "ultimo uso" (mtime e atime non sono affidabili).

**Checkout locale dello sviluppatore (modalità worktree), la parte più preziosa:**
- validazione del path: niente `/`, `$HOME`, `/Users`, anche dopo aver risolto i symlink;
- lock tra processi sulla directory git comune;
- **snapshot** dello stato dello sviluppatore con un **indice privato**: l'indice dell'utente viene copiato preservando l'mtime, `add -A`, `write-tree`, `commit-tree`. L'indice e l'`index.lock` dell'utente non vengono mai toccati;
- limiti: 2000 file non tracciati o 200 MiB, niente symlink non tracciati;
- ref nascosti:
  - `refs/<nostro>/local-state/<branch>` protegge lo snapshot dal `git gc` dell'utente;
  - `…/leftovers/…` raccoglie i residui;
- commit di baseline sempre presente: il lavoro dell'agente è il diff fra baseline e branch;
- finalizzazione su **ogni** uscita: se l'agente non ha committato, i residui vengono committati automaticamente; altrimenti finiscono nel ref nascosto. Se il commit fallisce, la worktree resta e la run fallisce indicando il path;
- un branch che prosegue (follow-up dopo la review) si adotta **solo se il proprietario registrato coincide**, mai in base al nome.

**Iniettore di file:**
- blocco delimitato da marker in `CLAUDE.md` / `AGENTS.md`: creato, aggiunto o sostituito;
- ripristino **esatto** dei byte finali dell'utente (troncarli rovinerebbe i CLAUDE.md degli utenti);
- fuori dai commit con `skip-worktree` nelle worktree collegate (l'`info/exclude` è dell'utente);
- manifest dei file scritti, con rollback;
- **brief identico byte per byte fra le run**: i dati del singolo turno vanno nel prompt, così la cache dei prompt resta valida.

**Skill e MCP:**
- skill copiate nella cartella nativa di ogni provider;
- config MCP: file temporaneo per Claude, TOML 0600 nella `CODEX_HOME` per Codex, `mcpServers` in `session/new` per ACP (filtrati sulle capability dell'agente);
- **segreti mai in argv**.

**GC:**
- ogni 2 ore;
- issue finita + 24h → pulizia completa; limite massimo 14 giorni;
- un 404 dal server può significare solo "accesso perso": si aspetta 72h;
- **mai** toccare la directory locale dell'utente;
- cache dei repo eliminate dopo 30 giorni di inutilizzo.

---

## 5. runner-client e protocollo

**Regola d'oro:** HTTP è la verità. Il canale di sveglia (SSE o WebSocket) porta solo **segnali senza contenuto**. Se non si fa mai il claim sulla sveglia, sparisce tutta la complessità del "doppio claim".

| Fase | Comportamento |
|---|---|
| Registrazione | `register` con `daemon_id` persistente (UUIDv7 su file 0600) e runtime rilevati (provider, versione). Header `ARP-Capabilities` |
| Heartbeat | ogni 15 s, con `active_run_ids` = ogni run dal claim fino alla consegna dell'esito. La risposta porta `server_capabilities` e i comandi, **ripetuti** finché la loro condizione vale: vanno trattati come idempotenti |
| Claim | **batch** (`runtime_ids`, `max_runs`), **solo con slot già occupato**: un task assegnato non resta mai in `dispatched` senza capacità. Poll ogni 30 s, immediato su `run.available` |
| Preparazione | lease rinnovabile ogni 15 s (lato server dura 45 s) mentre si prepara la worktree. Con il lease vivo il server non applica `dispatch_timeout`: il limite è del daemon (`prepare_max_s`, 600 s), oltre il quale fa `fail` con `workspace_error` o `asset_unavailable` |
| Start | `start` con `runtime_id` + `dispatch_token` come **fencing token**: 409 = claim perso, si scarta tutto in silenzio |
| Eventi | batch ogni 150–500 ms, `seq` per run assegnato dal daemon, timestamp al momento dell'osservazione, input dei tool **redatti sul daemon**. Batch persi = buchi nei `seq` tollerati dal server |
| Uso dei token | snapshot cumulativi, il server sovrascrive (replay sicuro) |
| Esito | `complete` / `fail` / `cancel-ack` con retry e backoff, più un **outbox durevole su disco** (un file 0600 per run, fsync, rename atomico), rigiocato all'avvio e a ogni riconnessione. "Già terminale" = consegnato; con uno stato diverso l'esito è scavalcato e si scarta |
| Cancellazione | poll di `status` ogni 5 s. Stato terminale o 404 `not_found` = fermare subito l'agente, senza `cancel-ack`. Gli errori di rete, e i 404/401 senza problem document, **non** fermano l'agente. Controllo finale prima di `complete` |
| Crash | all'avvio `recover-orphans`, che fallisce e ritenta le run rimaste orfane. Un lock esclusivo per (server, profilo) impedisce che due processi con lo stesso `daemon_id` girino insieme |
| Sicurezza | token del daemon (lunga durata, nel keychain) **≠ token della run** (creato al claim, l'unico dato all'agente, muore con la run). **Il daemon non avvia l'agente senza token di run** |

**Capability:**
- capability assente = funzione non supportata (si fallisce in modo chiuso);
- i campi nuovi sono solo additivi;
- i booleani che possono mancare sono a tre stati;
- si preferiscono le capability ai controlli di versione.

---

## 6. Requisiti di un server ARP

Questa sezione descrive cosa deve garantire **qualsiasi** server che implementa ARP v1, senza imporre linguaggio, framework o database. Le regole normative sono nella [specifica](protocol-spec/README.md); qui c'è il modello che le rende realizzabili.

**Storage:**
- Serve una garanzia di **unicità** per la deduplica delle run pendenti (stesso agente, stesso subject) e per gli eventi `(run_id, seq)`.
- Il claim ha bisogno di **lock di riga che saltano le righe già bloccate** da altri claim concorrenti, o di un meccanismo equivalente (code atomiche, compare-and-set).
- Rimuovere i byte NUL da ogni stringa che arriva dal daemon: molti sistemi di storage li rifiutano, e un solo byte può bloccare una run in `running`.

**Modello dati indicativo (v1).** I nomi sono solo un esempio:

| Entità | Contenuto |
|---|---|
| `daemons` | daemon registrati: utente, nome, ultimo contatto, versione, capability |
| `runtimes` | coppia daemon × provider: stato, versione, limite di concorrenza opzionale |
| `agents` | `runtime_id`, concorrenza (default 1), modello, istruzioni, env cifrato, archiviazione |
| `agent_runs` | vedi sotto |
| `agent_run_events` | `(run_id, seq)` unico; tipo, tool, call_id, contenuto, input JSON, output, flag di troncamento |
| `agent_run_usage` | chiave `(run, provider, model)`, upsert |
| `run_tokens` | solo hash, legati a run, agente e utente |
| `daemon_tokens` | solo hash, con scadenza e revoca |

`agent_runs` contiene:
- soggetto **polimorfico** (`subject_type`, `subject_id`);
- `agent_id`, e `runtime_id` **copiato al momento dell'accodamento**;
- scheduling: stato, priorità, `fire_at`, `dispatched_at`, `started_at`, `completed_at`, `prepare_lease_expires_at`;
- retry: `attempt`, `max_attempts`, `parent_run_id`;
- esito: `failure_reason`, errore, risultato;
- continuità: sessione, cartella di lavoro, branch;
- input: input accorpati, input consegnati;
- `subject_snapshot`, `workflow_step`, attribuzione.

**Stati di una run:** `queued → dispatched → running → completed | failed | cancelled`, più `deferred` (con `fire_at`).

**Claim (atomico, in una transazione o equivalente):**
1. lock della riga dell'agente;
2. limite di concorrenza dell'agente, poi limite del runtime;
3. prossima run in ordine priorità/età, saltando quelle bloccate da altri claim, che rispetti tutte queste condizioni:
   - agente ancora legato a quel runtime;
   - runtime "fresco" (150 s);
   - **nessun'altra run attiva per lo stesso agente sullo stesso soggetto**;
4. creazione del token di run **nella stessa transazione**.

**Sweeper (processo periodico, ogni 30 s):**
- runtime stantio dopo 150 s;
- `dispatched` con lease **vivo** → nessuna azione (il limite della preparazione lo impone il daemon con `prepare_max_s`);
- `dispatched` senza lease vivo → fallita (`dispatch_timeout`) dopo 300 s dal dispatch con runtime vivo, oppure **riconsegnata** dopo 90 s senza contatti;
- `running` **mai uccisa a orologio se il runtime è vivo**. Unica eccezione: la run che il daemon non elenca più in `active_run_ids` per 2 heartbeat dopo lo `start` → `failed(runtime_recovery)`;
- un fallimento deciso dal server invalida il `dispatch_token`: le chiamate non terminali del vecchio daemon ricevono 409, gli esiti 200 `already_terminal`;
- tolleranza alla disconnessione configurabile (default 3h);
- le run `runtime_offline` vengono ritentate come `deferred` e promosse solo quando torna un heartbeat fresco.

**Retry:** solo per guasti di infrastruttura, `max_attempts` 2. Dopo un guasto "non sicuro per il resume" (contesto esaurito, 400 invalid_request) si riparte con una sessione nuova.

**Input durante una run in coda:** un nuovo commento si accorpa alla run non ancora reclamata, che viene riattribuita al nuovo autore. A fine run si rigiocano gli input non consegnati, confrontando ricevute e piano.

**Idempotenza:**
- eventi deduplicati per `(run, seq)`; buchi nei `seq` tollerati;
- esiti terminali una volta sola, una ripetizione restituisce 200;
- uso dei token in upsert su `(run, provider, model)`.

**Tempo reale:**
- verso le interfacce (browser o altro): canale a scelta del server, fuori da ARP. Alla riconnessione si recupera con `GET runs/{id}/events?after_seq=`;
- verso i daemon: solo il canale di sveglia di ARP (spec §9, `wake.sse` e/o `wake.websocket`), senza contenuto. Si sveglia all'accodamento e quando una run terminale sblocca lavoro in coda.

**Errori:** 404 e 401 solo con problem document e solo per "risorsa inesistente" e "credenziale non valida"; gli errori interni e di storage sono 5xx. Un `daemon_id` appartiene a un solo utente: il pairing di un `daemon_id` altrui fallisce con 403.

**Cosa fornisce l'app ospite** (resta fuori dalla parte ARP del server):
- l'interfaccia `RunSubject`: payload del prompt e snapshot, chiave di serializzazione, autorizzazione;
- le policy di trigger: assegnazione, menzione, accorpamento dei commenti, parcheggio in backlog;
- le guardie di workflow (per esempio un 409 quando il subject ha cambiato stato dopo il claim) e i gate dei criteri;
- la risoluzione dei ruoli.

**API per gli agenti:**
- il token di run dà l'identità dell'agente, legata alla run;
- ruolo = **il più basso** fra le persone coinvolte (proprietario del runtime, dell'agente, chi ha avviato la run, il responsabile);
- le rotte riservate alle persone rifiutano i token di run (un agente non può ottenere credenziali durature);
- 409 se la storia si è mossa dopo il claim.

---

## 7. Perimetro della v1

| Pezzo | v1 | Dopo |
|---|---|---|
| agent-drivers | Claude stream-json, Codex app-server, ACP generico (validato con OpenCode e Kiro; Gemini CLI da verificare); hook di policy; resume con rilevamento del rifiuto; cancellazione del gruppo di processi | Cursor, Copilot, Qwen, pool di processi pronti, steering per tutti, Windows `.ps1` |
| workspace | solo checkout locale in **worktree** con snapshot e limiti; brief con marker + skip-worktree; skill e MCP; GC per età | modalità in-place, cache dei repo remoti, branch che proseguono con replay a tre vie, migrazione delle trascrizioni, ambienti dev con blocchi di porte |
| runner-client | un profilo; login via browser → token nel keychain; claim HTTP + sveglia SSE/WebSocket; heartbeat; eventi a batch; outbox; cancel via poll; watchdog di inattività 2h; `/health` e `/shutdown` **autenticati** | auto-update **firmato**, avvio automatico, auto-riparazione dei path, più profili |
| lato server ARP | modello dati sopra, claim, fencing, sweeper, retry, eventi, uso, token, sveglia | sessioni avvelenate, steering, run programmate (`deferred` con `fire_at`), rollup dell'uso, privacy dei dettagli dei tool |

**Scelte di sicurezza:**
- aggiornamenti firmati, non solo con checksum;
- token nel keychain, mai in un file in chiaro;
- `/shutdown` autenticato, non basta il loopback;
- logout che revoca il token sul server;
- policy dei permessi invece di "consenti tutto".

---

## 8. Catalogo delle lezioni (selezione: da trasformare in test)

**Processi e I/O**
1. Scrivere stdin su un thread separato: i CLI scrivono prima di leggere e le pipe si bloccano.
2. Uccidere il **gruppo** di processi e attendere che sparisca il gruppo, non il leader. Su Windows: Job Object creato sospeso.
3. Le sonde di versione hanno bisogno di `WaitDelay`, o i nipoti tengono aperte le pipe.
4. Un daemon avviato da GUI o launchd non ha il PATH della shell: risolverlo con la shell di login (in cache) e scriverlo nelle unit di servizio.
5. Gli shim npm su Windows ri-tokenizzano argv: prompt via stdin.

**Esiti e sessioni**
6. Un'uscita pulita senza evento di risultato è un **fallimento**.
7. Il testo prima di un tool call non diventa mai la risposta finale. Output vuoto resta vuoto.
8. Un resume che restituisce un id di sessione diverso significa resume rifiutato. Riconoscere il rifiuto dal testo solo con pattern stretti: un falso positivo butta via una conversazione viva.
9. Rifiuto del modello o contesto esaurito → sessione "avvelenata": non riprenderla.
10. Claude in resume riporta l'uso **cumulativo**: serve una baseline. Gli `output_tokens` intermedi sono segnaposto.
11. Codex multiplexa thread di sotto-agenti: filtrare per `threadId` **prima** del gate del turno. Ignorare le notifiche arrivate prima di `turn/start`, perché sono la storia rigiocata dal resume.
12. Codex tronca `AGENTS.md` a 32 KiB se non si alza `project_doc_max_bytes`.
13. ACP: mai `allow_always`. Rispondere `cancelled` a una richiesta di permesso può annullare l'intero turno. Chunk finale e uso arrivano **dopo** la risposta: aspettare il silenzio.
14. **Mai** ritentare da zero dopo che un tool ha già girato: ripeterebbe effetti collaterali.
15. Sostituire gli id dei tool call a ogni run (i provider li riusano).

**Git e file dell'utente**
16. Copiare un indice git con mtime nuovo nasconde modifiche della stessa dimensione: preservare l'mtime.
17. `info/exclude` di una worktree collegata è un file dell'utente: usare `skip-worktree`.
18. Il cambio del branch di default non si vede senza `remote set-head --auto`.
19. Su macOS `/tmp` è `/private/tmp`: canonicalizzare prima di confrontare path. Su Windows le junction ingannano `EvalSymlinks`.
20. Path dei socket Unix: massimo circa 104 byte, quindi base temporanea corta.

**Protocollo**
21. Un claim la cui risposta va persa resta in `dispatched` per sempre senza riconsegna dopo 90 s.
22. Mai convertire un successo non consegnato in un fallimento. Scopo dell'outbox = server + profilo + daemon.
23. Una cancellazione può arrivare fra l'uscita dell'agente e `complete`: ricontrollare.
24. `recover-orphans` durante una ri-registrazione per cambio di profilo uccide run vive.
25. Pubblicare l'evento `queued` **prima** di svegliare il daemon, e invalidare la cache dei claim vuoti prima della sveglia.

**Aggiornamenti**
26. Su Windows non si sovrascrive un `.exe` in esecuzione: rinominarlo in `.old`, con rollback.
27. Il cleanup del cgroup di systemd uccide un successore lanciato da sé: uscire con un codice dedicato e far riavviare a systemd.
28. Una stringa di versione vuota provoca un ciclo di reload: non trattarla mai come un cambio.

**Protocollo (bozza 0.3)**
29. Un 404 o un 401 senza problem document viene da un intermediario: è transitorio, non distruttivo.
30. Uno stato terminale al poll di `status` significa fermare subito l'agente, senza `cancel-ack`.
31. Un solo processo per profilo: un secondo processo con lo stesso `daemon_id` farebbe fallire con `recover-orphans` le run vive del primo.
32. I comandi dell'heartbeat si ripetono finché valgono: una risposta persa non deve perderli.
33. Una run `running` dimenticata dal daemon (assente da `active_run_ids`) va chiusa dal server, o resta aperta per sempre.
34. Un lease di preparazione vivo esenta dal `dispatch_timeout`: il limite della preparazione lo impone il daemon.

**Driver Claude (verificate su 2.1.332)**
35. Le regole `allow` nei file di settings (utente, progetto, locale) approvano i tool senza `can_use_tool`: si lancia con `--setting-sources ""` (le managed settings restano attive).
36. Senza setting source il CLI non carica il `CLAUDE.md` della workdir: il brief si passa con `--append-system-prompt-file`.
37. Letture nella workdir e comandi Bash di sola lettura sono approvati dal CLI senza passare dall'hook: la policy vede solo i tool che modificano.
38. Il timer di inattività si sospende mentre una richiesta di permesso aspetta risposta, e non conta più dopo il frame `result`.
39. I tool in background danno una risposta prematura: si forzano in primo piano e, se partono lo stesso, la run fallisce.
40. Con più frame `result` decide il primo; l'uso dei token si somma da `model_usage_since_last_result`, per modello (questo sostituisce la "baseline" della lezione 10).
41. Il rifiuto del modello dentro un sotto-agente non rende rifiutata né avvelenata la sessione principale.
42. Un errore 400 sulla storia della conversazione avvelena la sessione; un `invalid_request_error` generico no.
43. Le variabili del daemon (`AGENTD_*`, `ARP_*`) non arrivano mai all'agente, salvo quelle passate apposta.

**Workspace**
44. L'agente può riscrivere il branch sotto la baseline (reset, rebase): prima di consegnare il lavoro si verifica che la baseline sia ancora un antenato.
45. Una worktree cancellata a mano resta registrata in git: si rimuove solo quella registrazione, se è nostra, mai con un `prune` globale.
46. Un outbox che crasha fra fsync e rename lascia l'unica copia nel file temporaneo: all'avvio si adotta, non si cancella.
47. Mai segnalare un gruppo di processi dopo aver raccolto il leader: il numero del gruppo può essere riassegnato a un processo estraneo. Si rileva l'uscita senza raccogliere (`waitid` con `WNOWAIT`), si chiudono i processi rimasti e solo dopo si raccoglie il leader.

**Discovery e versioni**
48. La shell di login risolve il CLI solo neutralizzando alias e funzioni omonimi, leggendo la risposta fra marker univoci e accettando solo path assoluti con cartella canonicalizzata.
49. Un CLI trovato tramite la shell di login può girare solo con il PATH di quella shell (l'interprete nello shebang): sonda e run lo esportano.
50. Una sonda fallita rende il runtime "sconosciuto": diventa non disponibile solo dopo più fallimenti consecutivi.
51. Un errore di rete o del provider si ritenta solo se nessun tool è partito, contando anche un `tool_use` solo iniziato in streaming.
52. Il 429 vale come errore di rete solo dal campo strutturato: dal testo un limite d'uso sembrerebbe un errore transitorio.

**Brief e file temporanei**
53. Un `CLAUDE.md` che è un symlink si segue solo se punta a un file regolare dentro la worktree (mai fuori, mai in `.git`): si scrive e si ripristina il target, il link resta intatto.
54. Le modifiche dell'agente al file del brief sono lavoro suo: al ritiro si toglie solo il nostro blocco; se il blocco è stato alterato si ripristina l'originale e la versione dell'agente va in un ref nascosto.
55. Un ritiro ripetuto dopo un errore non deve rifare lo strip: vedrebbe la versione dell'agente senza blocco e la tratterebbe come conflitto.
56. Ogni run ha un `TMPDIR` privato e corto (socket ≤ 104 byte), legato per nome alla cartella della run e rimosso solo tenendo il lock della cartella.

---

## 9. Decisioni aperte

1. **Go o TypeScript** per daemon e librerie. Consiglio Go.
2. **Policy dei permessi:** quanto restringere per default.
3. **Dove pubblicare le librerie:** monorepo con moduli separati. Licenza decisa: PolyForm Noncommercial 1.0.0.
