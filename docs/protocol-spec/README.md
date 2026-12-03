# Agent Run Protocol (ARP) v1 — specifica

> Bozza 0.2 del 2026-12-03. Contratto fra **daemon** (laptop, pilota agenti di coding) e **server ARP** (qualsiasi implementazione, in qualsiasi linguaggio, che rispetta questo documento).
> File compagno: [`openapi.yaml`](openapi.yaml), la forma esatta di richieste e risposte. In caso di conflitto **vale questo documento**, e l'OpenAPI va corretto.
> Le parole **DEVE / NON DEVE / DOVREBBE / PUÒ** hanno il senso di RFC 2119.
> Gli identificativi (endpoint, campi, valori enum) sono in inglese perché sono parte del contratto.

---

## 1. Scopo e confini

ARP descrive **come una run di agente viene assegnata a una macchina, eseguita e rendicontata**.

**Cosa NON descrive:**
- **cosa** fa l'agente (prompt, brief e skill sono contenuto opaco, preparato dall'app ospite);
- **su cosa** lavora: il `subject` è un riferimento generico (storia, bug, documento…);
- l'API che l'agente usa durante la run per parlare con l'app. È un MCP dell'app; ARP fornisce solo il token di run che la autentica (§7);
- quale vendor di agente gira. Il server vede solo eventi normalizzati (§8).

**Principi:**
1. **HTTP è la verità.** Il canale di sveglia (§9) porta solo segnali senza contenuto. Un daemon che lo ignora DEVE funzionare comunque, con il polling.
2. **Idempotenza ovunque.**
   - Eventi: deduplicati per `(run, seq)`.
   - Esiti: terminali una volta sola. Una ripetizione restituisce 200.
   - Uso dei token: snapshot cumulativi che sovrascrivono il precedente.
3. **Fencing.** Ogni assegnazione ha un `dispatch_token`. Chi lo perde (riassegnazione, timeout) riceve 409 e DEVE scartare il proprio lavoro senza rumore.
4. **Si fallisce in modo chiuso.** Capability assente = non supportata. Token di run assente = l'agente non parte.

---

## 2. Concetti

| Termine | Significato |
|---|---|
| **Daemon** | processo su una macchina, identificato da `daemon_id` (UUIDv7 generato alla prima esecuzione e salvato in un file 0600). Appartiene a un **utente** |
| **Runtime** | coppia daemon × provider di agente installato (`claude`, `codex`, `acp:opencode`…). Un laptop con Claude e Codex = 2 runtime |
| **Agent** | configurazione salvata sul server (provider, modello, istruzioni, limiti), legata a **un** runtime |
| **Run** | una singola esecuzione di un agente su un `subject`. Ha stati (§5), eventi (§8), uso dei token, esito |
| **Subject** | riferimento opaco a ciò su cui si lavora: `{type, id, key, title}`. Lo definisce l'app ospite |
| **Device token** | credenziale di lunga durata del daemon (prefisso `dvt_`) |
| **Run token** | credenziale della singola run, data all'agente (prefisso `rnt_`) |
| **Dispatch token** | valore opaco che identifica *questa* assegnazione della run (fencing) |

---

## 3. Trasporto, versioni, errori

- **Base URL:** `{server}/api/arp/v1`. Solo HTTPS, eccetto `localhost` in sviluppo.
- **Formato:** JSON UTF-8.
  - Il server DEVE rimuovere i byte NUL da ogni stringa ricevuta: molti sistemi di storage li rifiutano, e un solo byte può bloccare una run.
  - Date in RFC 3339 con millisecondi, in UTC.
- **Autenticazione:** `Authorization: Bearer <token>`.
- **Header obbligatori del daemon** su ogni richiesta:
  - `ARP-Client: <nome>/<versione> (<os>; <arch>)`;
  - `ARP-Capabilities: cap1 cap2 …`, separate da spazi (§10).
- **Errori:** `application/problem+json` (RFC 9457) con il campo esteso `code`:

| HTTP | `code` | Significato | Cosa fa il daemon |
|---|---|---|---|
| 400 | `invalid_request` | payload non valido | non ritenta, registra nel log |
| 401 | `token_invalid` / `token_expired` | credenziale non valida | device: chiede un nuovo login. Run: termina l'agente |
| 403 | `forbidden` | il token non autorizza la risorsa (es. `daemon_id` nel path diverso da quello del token) | non ritenta, registra nel log |
| 403 | `runtime_not_owned` | runtime non di questo daemon | lo rimuove, si ri-registra |
| 404 | `not_found` | run o daemon sconosciuto | run: interrompe **subito** l'agente (§6.4). Daemon: si ri-registra |
| 409 | `stale_dispatch` | `dispatch_token` superato | scarta il lavoro **senza segnalarlo** |
| 409 | `invalid_transition` | transizione non ammessa dallo stato corrente | non ritenta |
| 422 | `capability_required` | manca una capability necessaria | logga; l'aggiornamento del daemon è a carico dell'operatore |
| 429 | `rate_limited` | troppe richieste | rispetta `Retry-After` |
| 5xx, 408, rete | — | transitorio | ritenta con backoff (§11) |

---

## 4. Autenticazione e accoppiamento del dispositivo

### 4.1 Login interattivo (loopback + PKCE)
1. Il daemon apre un listener su `127.0.0.1:<porta casuale>`. Genera `state` (128 bit) e `code_verifier` (PKCE S256).
2. Il daemon apre il browser su `{app}/arp/pair?callback=http://127.0.0.1:<porta>/cb&state=…&code_challenge=…&device_name=…`.
3. L'utente fa login nell'app e conferma il dispositivo. Il browser viene rediretto a `callback?code=…&state=…`.
4. Il daemon verifica `state` e chiama `POST /pair/exchange` con `code`, `code_verifier`, `daemon_id`, `device_name`.
5. Risposta: `{device_token, expires_at}`. Il daemon lo salva nel **keychain del sistema operativo**. Se il keychain non è disponibile, in un file 0600, con un avviso.

**Regole:**
- `code` vale una volta sola, per al massimo 120 s.
- Il `device_token` è legato a `(user, daemon_id)`. Il server salva solo lo SHA-256.

### 4.2 Login senza browser (fase 2)
`POST /pair/device-code`, in stile OAuth Device Authorization Grant. Riservato: non fa parte della v1.

### 4.3 Rinnovo e revoca
- `POST /tokens/renew`: il daemon lo chiama all'avvio e ogni 72 h. Il server decide se estendere: lo fa quando restano meno di 7 giorni, portando la scadenza a +90 giorni. Il daemon **non** interpreta la scadenza.
- `POST /tokens/revoke`: chiamato dal logout. Il server DEVE invalidare il token.
- Un 401 su qualsiasi chiamata: il daemon smette di prendere lavori e chiede un nuovo login. Le run già in corso continuano: hanno il loro token di run e l'outbox.

---

## 5. Stati della run

```mermaid
stateDiagram-v2
    [*] --> queued
    [*] --> deferred : fire_at futuro
    deferred --> queued : scadenza raggiunta e runtime vivo
    queued --> dispatched : claim
    dispatched --> queued : riconsegna (lease scaduto, 90 s)
    dispatched --> running : start (fencing ok)
    running --> completed : complete
    dispatched --> failed : fail / sweeper
    running --> failed : fail / sweeper
    queued --> cancelled
    deferred --> cancelled
    dispatched --> cancelled
    running --> cancelled : cancel richiesto + cancel-ack o timeout
    completed --> [*]
    failed --> [*]
    cancelled --> [*]
```

**Regole:**
- Gli stati terminali (`completed`, `failed`, `cancelled`) sono **definitivi**. Un retry è una **nuova run** (`attempt+1`, `parent_run_id`).
- Ogni transizione è una scrittura condizionata allo stato corrente (compare-and-set).
- Un comando terminale su una run già terminale restituisce **200** con lo stato attuale, senza modifiche.
- `cancel_requested` è un **flag**, non uno stato: la run resta `running` finché il daemon non conferma o lo sweeper la chiude.
- **Cosa eredita un retry.** Se la run precedente ha fissato un `session_id` e **non** ha `session_poisoned`, il retry riceve `resume.session_id` = quel valore, `resume.expected: true` e `workspace.branch.continue: true` sullo stesso branch. Così l'agente riprende da dove era arrivato invece di rifare lavoro già eseguito. Se la sessione è avvelenata, si riparte con una sessione nuova e una nota nel prompt; il branch, se la run precedente ne ha riportato uno, prosegue comunque (`continue: true`), così il lavoro già committato non va perso.
- `waiting_local` è riservato alla fase 2 (attesa del lock sulla cartella locale), non serve in v1.

**`failure_reason`** (enum chiuso; decide se ritentare):

| Valore | Ritentabile | Sessione da scartare |
|---|---|---|
| `runtime_offline` | sì, come `deferred` finché il runtime non torna | no |
| `runtime_recovery` (daemon riavviato) | sì | no |
| `dispatch_timeout` | sì | no |
| `provider_network` | sì (fino a 3 tentativi, ultimo ritardato) | no |
| `agent_error` | no | no |
| `agent_timeout` (watchdog di inattività) | no | sì |
| `context_overflow` | no | **sì** |
| `refused` (rifiuto del modello) | no | **sì** |
| `resume_rejected` (dopo il retry interno) | no | sì |
| `workspace_error` (git, snapshot, permessi) | no | no |
| `asset_unavailable` (skill non scaricabili per un errore transitorio, dopo i retry interni del daemon) | sì | no |
| `policy_denied` (la policy ha bloccato un'azione indispensabile) | no | no |
| `cancelled_by_user` | — (usare `cancel-ack`) | no |

---

## 6. Ciclo di vita lato daemon

```mermaid
sequenceDiagram
    participant D as Daemon
    participant S as Server
    D->>S: POST /daemons/register
    S-->>D: runtime ids, config, server_capabilities
    D->>S: replay outbox (complete/fail/cancel-ack pendenti)
    D->>S: POST /daemons/{id}/recover-orphans (pending_terminal_run_ids)
    loop ogni 15 s
        D->>S: POST /daemons/{id}/heartbeat
        S-->>D: commands[], server_time
    end
    Note over D,S: sveglia (opzionale) → claim immediato
    D->>S: POST /daemons/{id}/claim (slot già riservato)
    S-->>D: runs[] con dispatch_token e run_token
    loop finché prepara
        D->>S: POST /runs/{id}/prepare-lease
    end
    D->>S: POST /runs/{id}/start (dispatch_token)
    par durante la run
        D->>S: POST /runs/{id}/events (batch)
        D->>S: PUT /runs/{id}/usage (cumulativo)
        D->>S: PUT /runs/{id}/session
        D->>S: GET /runs/{id}/status (ogni 5 s)
    end
    D->>S: POST /runs/{id}/complete | fail | cancel-ack (con outbox)
```

### 6.1 Registrazione
`POST /daemons/register`. Si chiama all'avvio, a ogni cambio dei runtime rilevati e dopo un 404 sull'heartbeat.
- **Richiesta:** `daemon_id`, `device_name`, `runtimes[]` (`provider`, `version`, `status: available|unavailable`, `unavailable_reason?`).
- **Risposta:**
  - `runtimes[]` con `id` assegnato dal server, upsert su `(daemon_id, provider)`;
  - `server_capabilities[]`;
  - `config` con i parametri di §11. Il server è la fonte dei tempi.
- Un runtime con versione sotto il minimo del provider viene segnalato come `unavailable` con motivo `version_below_minimum`. Il server NON GLI assegna run.

Dopo la **prima** registrazione successiva all'avvio del processo, l'ordine è **obbligatorio**:
1. **replay dell'outbox** (§11): gli esiti salvati prima del crash arrivano per primi;
2. poi `POST /daemons/{id}/recover-orphans {pending_terminal_run_ids}`, con gli id ancora nell'outbox per cui il replay non è riuscito (es. server momentaneamente irraggiungibile).

Il server porta a `failed` (`runtime_recovery`) le run in `dispatched`/`running` di quel daemon, **escluse** quelle in `pending_terminal_run_ids`. Le run fallite così verranno ritentate.
- Il motivo dell'ordine: altrimenti un lavoro **finito** prima del crash verrebbe marcato come fallito e ritentato, ripetendone gli effetti.
- Il daemon NON DEVE chiamarlo nelle ri-registrazioni a processo vivo: ucciderebbe run attive.

### 6.2 Heartbeat
`POST /daemons/{id}/heartbeat`, ogni `heartbeat_interval_s` (default 15).
- **Richiesta:** `runtimes[]` (`id`, `status`), `active_run_ids[]`.
- **Risposta:** `server_time`, `server_capabilities[]`, `commands[]`.
  - Comandi v1: `refresh_runtimes`, `update_available{version,url,signature}`.
  - Comandi sconosciuti: ignorati.
- Una run in `active_run_ids` che il server considera terminale porta all'invio del comando `stop_run{run_id}`.

### 6.3 Claim
`POST /daemons/{id}/claim`.

**Regole per il daemon:**
- DEVE **riservare gli slot di esecuzione prima** di chiamare, e chiedere `max_runs` = slot riservati. `max_runs: 0` è valido e non assegna nulla.
- Frequenza: subito dopo una sveglia; subito di nuovo se tutti gli slot richiesti sono stati riempiti; altrimenti dopo `next_poll_after_ms` (default 30 s, ±20% di jitter).

**Richiesta:** `max_runs`, `runtime_ids?` (default: tutti quelli del daemon).

**Lato server, in una transazione per agente:**
1. lock dell'agente;
2. limiti di concorrenza dell'agente e del runtime;
3. prossima run per priorità ed età, con un lock di riga che salta le righe già bloccate da altri claim (o un meccanismo equivalente), che rispetti tutte queste condizioni:
   - agente ancora legato a quel runtime;
   - runtime fresco;
   - nessun'altra run attiva per lo **stesso agente sullo stesso subject**;
4. creazione di `dispatch_token` e `run_token` nella stessa transazione.

Un errore su un elemento non annulla quelli già assegnati: si restituisce un batch parziale.

**Risposta:** `runs[]` di tipo `RunAssignment` (§6.5), più `next_poll_after_ms`.

**Risposta persa.** Una run `dispatched` che non riceve `start` né rinnovi del lease entro `redelivery_after_s` (90) torna `queued` con un **nuovo** `dispatch_token`. Il vecchio daemon, se ricompare, riceverà 409.

### 6.4 Preparazione, start, cancellazione
- **Preparazione:** finché prepara la worktree, il daemon chiama `POST /runs/{id}/prepare-lease {dispatch_token}` ogni `prepare_lease_renew_s` (15). Il lease dura `prepare_lease_s` (45).
- **Start:** `POST /runs/{id}/start {dispatch_token, runtime_id, capabilities}` porta la run a `running`.
  - 409 `stale_dispatch`: il daemon pulisce, **non** avvia l'agente e non invia altro.
  - Il daemon NON DEVE avviare l'agente prima di un `start` riuscito.
  - `start` o `prepare-lease` su una run cancellata mentre era `dispatched`: 409 `invalid_transition`. Il daemon pulisce e non ritenta.
- **Cancellazione:** il daemon interroga `GET /runs/{id}/status` ogni `status_poll_s` (5). Risposta: `{status, cancel_requested}`.
  - `cancel_requested: true` → interrompe l'agente (cancellazione nativa, poi kill del gruppo di processi) e manda `cancel-ack`.
  - `404` → stop immediato, senza `cancel-ack`.
  - Errori di rete o 5xx sul poll NON DEVONO interrompere l'agente.
  - Prima di inviare `complete`, il daemon DEVE fare un ultimo `status`: una cancellazione arrivata nel frattempo vince.

### 6.5 RunAssignment

Contenuto preparato dall'app ospite. Il daemon lo tratta come opaco, salvo i campi operativi.

```jsonc
{
  "run": { "id": "…", "attempt": 1, "dispatch_token": "…",
           "subject": { "type": "story", "id": "…", "key": "ACME-42", "title": "…" } },
  "run_token": { "value": "rnt_…", "expires_at": "…" },
  "agent": { "id": "…", "provider": "claude", "model": "…", "effort": "high",
             "custom_args": [], "env": { "NON_SECRET": "…" } },
  "prompt": "…",                              // messaggio utente di questo turno
  "brief": { "content": "…", "sha256": "…" }, // → CLAUDE.md / AGENTS.md (blocco con marker)
  "skills": [ { "name": "sd-implement", "sha256": "…", "url": "/api/arp/v1/skills/{sha256}" } ],
  "mcp_servers": [ { "name": "app", "transport": "http", "url": "…",
                     "headers": { "Authorization": "Bearer {{run_token}}" } } ],
  "workspace": {
    "mode": "local_worktree",                 // v1: local_worktree | managed_clone (fase 2)
    "repos": [ { "key": "acme-api", "url": "…", "base_ref": "develop" } ],
    "primary_repo": "acme-api",
    "subpath": null,                          // sottocartella per monorepo
    "branch": { "name": "agent/claude/ACME-43", "continue": false }
  },
  "resume": { "session_id": null, "expected": false },
  "limits": { "idle_timeout_s": 7200, "hard_timeout_s": null, "first_progress_timeout_s": 120 },
  "policy": { "profile": "default" }          // v1: solo il nome del profilo (Appendice A)
}
```

**Regole:**
- **Repo locali.** Il server non conosce i path dei laptop. Il daemon mappa `repos[].key` → path locale tramite la **propria** configurazione: `arp repo link acme-api ~/code/acme-api`. Repo non mappato in `local_worktree` → `fail` con `workspace_error` e messaggio chiaro.
- **Segnaposto del token.** `{{run_token}}` è l'unico segnaposto. Il daemon lo sostituisce **solo** dentro `mcp_servers[].headers` e lo passa all'agente come variabile d'ambiente `ARP_RUN_TOKEN`.
- **Skill.** Si scaricano per `sha256` da `GET /skills/{sha256}` (archivio tar.gz, autenticato con il device token) e si tengono in cache per digest.
- **Brief.** Il `brief` DEVE essere identico fra le run dello stesso agente e subject, se la configurazione non cambia: è il prefisso della cache dei prompt. Il contenuto del singolo turno va in `prompt`.
- **Policy.** In v1 il server indica solo il **nome** del profilo. La definizione dei profili (cosa si consente in automatico, cosa si nega, per ogni provider) è nell'Appendice A, **da decidere**. Un profilo sconosciuto al daemon → `fail` con `policy_denied`.
- **Resume.** Se il daemon non può riprendere `resume.session_id` (sessione non trovata, cartella cambiata), DEVE partire da una sessione nuova e anteporre al prompt una nota di continuità persa. Lo segnala con l'evento `status{code:"resume_rejected"}`.

---

## 7. Token di run

- Creato al claim, restituito solo nel `RunAssignment`. Il server salva l'hash.
- Valido **solo finché la run non è terminale**: la verifica fa join sullo stato della run. Scadenza massima 24 h.
- È l'**unica** credenziale data all'agente. Il device token NON DEVE mai raggiungere il processo dell'agente.
- **Ambito:** autentica le chiamate dell'agente all'app ospite (MCP, API) come *agente X in esecuzione sulla run Y*.
  - Ruolo: l'app ospite DEVE applicare il **più basso** fra i ruoli del proprietario del runtime, del proprietario dell'agente e di chi ha avviato la run.
  - Le rotte che emettono credenziali o cambiano impostazioni DEVONO rifiutarlo.
- **Endpoint ARP che accetta il token di run:** solo `GET /runs/{id}/self`, per l'introspezione (debug e strumenti). Tutti gli altri endpoint ARP richiedono il device token.

---

## 8. Eventi

`POST /runs/{id}/events {dispatch_token, events[]}`

**Batch:**
- inviato ogni `event_flush_ms` (default 250). Il primo evento della run si invia subito;
- al massimo **500 eventi o 1 MiB** per batch;
- un batch che fallisce PUÒ essere scartato: il server tollera buchi nei `seq`.

**`seq`:**
- intero per run, parte da 1, strettamente crescente, assegnato dal daemon;
- unicità `(run_id, seq)`: un duplicato viene ignorato e conteggiato in `duplicates`.

**Campi comuni:**
- `seq`;
- `at`: istante in cui il daemon ha **osservato** l'evento, non quello di invio. Se `at` manca o è implausibile (oltre ±10 min rispetto al server), il server usa l'ora di ricezione per **tutto** il batch;
- `type`;
- `parent_call_id`: valorizzato per gli eventi dei sotto-agenti.

| `type` | Campi | Note |
|---|---|---|
| `text` | `content` | i delta adiacenti DOVREBBERO essere accorpati dal daemon prima del `seq` |
| `thinking` | `content` | PUÒ essere omesso per politica |
| `tool_start` | `call_id`, `tool`, `input` (oggetto) | `call_id` rigenerato dal daemon (UUID) per run: i provider riusano gli id |
| `tool_end` | `call_id`, `status: ok\|error`, `output`, `output_truncated` | |
| `status` | `code`, `message?` | codici: `session_started`, `resume_rejected`, `waiting`, `compacting`, `rate_limited`… |
| `permission` | `call_id?`, `request`, `decision: allow\|deny`, `rule?` | traccia le decisioni della policy |
| `log` | `level`, `message` | diagnostica del daemon |
| `error` | `message`, `detail?` | errori non fatali |
| `turn_end` | `stop_reason?` | |

**Limiti e redazione:**
- `content` e `output` al massimo **64 KiB** ciascuno. Il daemon tronca e imposta `output_truncated: true`.
- **Redazione su entrambi i lati.**
  - Il daemon redige `input` e `output` dei tool prima dell'invio.
  - Il server riapplica la redazione prima di salvare e diffondere: chiavi cloud, PEM, `sk-…`, JWT, `Bearer …`, `dvt_`/`rnt_`, stringhe di connessione, `KEY=value` sensibili.
- `raw` (frame originale del provider): solo con capability `events.raw` attiva lato server; default off.

**Altri canali della run:**
- **Uso dei token:** `PUT /runs/{id}/usage {dispatch_token, usage[]}`. Ogni elemento ha `provider`, `model`, `input`, `output`, `cache_read`, `cache_write` e `cost_usd_micros?`. I valori sono **cumulativi**: il server sovrascrive per `(run, provider, model)`, quindi ripetere l'invio non causa doppi conteggi.
- **Sessione:** `PUT /runs/{id}/session {dispatch_token, session_id}`. Va inviato appena il provider espone l'id, così un crash non perde il puntatore per il resume.

---

## 9. Canale di sveglia (opzionale)

Il server annuncia in `server_capabilities` zero, uno o entrambi i meccanismi:
- `wake.sse`: stream Server-Sent Events;
- `wake.websocket`: connessione WebSocket.

Nessuna capability `wake.*` = solo polling. Il daemon:
- apre **al massimo una** connessione di sveglia, e solo di un tipo annunciato dal server;
- se il server li annuncia entrambi, DOVREBBE preferire `wake.sse`.

### 9.1 Endpoint
`GET /daemons/{daemon_id}/wake`, autenticato con il device token come ogni altra chiamata.
- Lo stesso endpoint serve entrambi i trasporti:
  - `Accept: text/event-stream` → SSE;
  - handshake WebSocket (`Upgrade: websocket`) con sottoprotocollo `arp.wake.v1` → WebSocket. Il server DEVE selezionare `arp.wake.v1`, altrimenti il daemon chiude.
- 403 se `daemon_id` non è il daemon del token.
- 404 se il server non supporta il trasporto richiesto.

### 9.2 Messaggi
Ogni messaggio ha un **nome** e un **payload**. Il payload è sempre un oggetto JSON, anche vuoto.

| Nome | Payload | Cosa fa il daemon |
|---|---|---|
| `ready` | `{}` | primo messaggio dopo l'apertura: la sottoscrizione è attiva |
| `run.available` | `{runtime_id}` | claim immediato (§6.3) |
| `daemon.refresh` | `{}` | heartbeat immediato (§6.2) |

- Nomi sconosciuti e campi sconosciuti: ignorati.
- Niente replay: i messaggi non hanno id. Dopo una riconnessione il claim di recupero copre quelli persi.

**Codifica SSE:**
- `event: <nome>`, poi `data: <payload JSON su una riga>`, poi una riga vuota;
- keepalive: una riga di commento (`: keepalive`) ogni `wake.keepalive_s`;
- il server DEVE disattivare buffering e compressione dello stream e rispondere con `Cache-Control: no-store`;
- il campo `retry:` di SSE viene ignorato: vale il backoff di §9.3.

**Codifica WebSocket:**
- un frame di testo per messaggio: `{"event": "<nome>", "data": {…}}`;
- keepalive: frame di ping ogni `wake.keepalive_s`, a cui il daemon risponde con pong;
- il daemon NON DEVE inviare messaggi di dati; il server li ignora.

### 9.3 Regole
- I messaggi **non hanno contenuto**: niente dati delle run, solo un invito a fare claim o heartbeat.
- **Il claim non passa mai dal canale di sveglia.** Polling e heartbeat restano attivi anche con la sveglia connessa.
- Connessione morta: nessun byte (SSE) o nessun frame, compresi i frame di controllo ping/pong (WebSocket), per più di 2 × `wake.keepalive_s`. Il daemon la chiude e riconnette.
- Riconnessione: backoff da 1 a 30 s con ±20% di jitter. Il backoff si azzera solo se la connessione è rimasta viva almeno 10 s dopo `ready`. Dopo ogni riconnessione: claim di recupero, replay dell'outbox, poll dello stato delle run attive.
- Lato server: se il server notifica altri client (per esempio un'interfaccia web) dell'accodamento di una run, DEVE farlo **prima** della sveglia al daemon.

---

## 10. Capability

**Come si annunciano:**
- **Daemon → server:** header `ARP-Capabilities` su ogni richiesta. Il server le salva alla registrazione e le rilegge allo `start`.
- **Server → daemon:** `server_capabilities` in register e heartbeat.

**Regole:**
- Ogni lato NON DEVE dedurre il supporto da ciò che annuncia lui stesso.
- Capability assente = non supportata.
- Una funzione critica per la sicurezza si attiva **solo** se annunciata dalla controparte. I numeri di versione non bastano: le build di sviluppo li aggirano.

| Capability | Lato | v1 | Significato |
|---|---|---|---|
| `arp.v1` | entrambi | ✔ | parla questa versione |
| `workspace.local_worktree` | daemon | ✔ | sa lavorare da checkout locale in worktree |
| `workspace.managed_clone` | daemon | fase 2 | clona dai `repos[].url` |
| `policy.enforce` | daemon | ✔ (profili TBD) | applica il profilo indicato in `policy.profile` (Appendice A) |
| `events.raw` | server | — | accetta `raw` |
| `wake.sse` | server | ✔ | canale di sveglia via SSE (§9) |
| `wake.websocket` | server | ✔ | canale di sveglia via WebSocket (§9) |
| `run.steer` | entrambi | fase 2 | messaggi a run in corso (`/runs/{id}/inputs`) |
| `update.signed` | entrambi | ✔ | aggiornamenti con firma verificata |

**Compatibilità:**
- Campi nuovi: solo **additivi**. Chi riceve DEVE ignorare quelli sconosciuti.
- Tipi di evento sconosciuti (§8): il server li scarta senza errore e li conta come accettati, così un daemon più recente non perde il batch.
- Booleani introdotti dopo la v1: **tre stati** (assente ≠ `false`).
- Una rottura del contratto richiede `/api/arp/v2`. Il server DOVREBBE servire v1 e v2 in parallelo per almeno una release del daemon.

---

## 11. Esiti, outbox e parametri temporali

**Esiti:**

| Endpoint | Corpo |
|---|---|
| `POST /runs/{id}/complete` | `{dispatch_token, output, session_id?, branch?, stats?}` |
| `POST /runs/{id}/fail` | `{dispatch_token, failure_reason, message, session_id?, branch?, session_poisoned: bool}` |
| `POST /runs/{id}/cancel-ack` | `{dispatch_token, session_id?, branch?, cleanup_confirmed: bool}` |

- `branch` riporta il lavoro committato anche quando la run fallisce o è cancellata: non va perso.
- `output` è solo la risposta finale. Vuoto se non c'è testo: **mai** testo segnaposto.

**Outbox (obbligatorio per il daemon):**
- prima del primo invio, l'esito viene scritto su disco: un file per run, 0600, scrittura su temp + fsync + rename;
- directory separata per server, profilo e daemon. **Mai credenziali nel file** (device token, token di run). Il `dispatch_token` sì: è un valore di fencing, serve a consegnare l'esito e non dà accesso a nulla;
- retry con backoff 4/8/16/32/64 s su 5xx, 408, 429 e errori di rete; poi replay all'avvio e a ogni riconnessione, con backoff fino a 5 min;
- il file si cancella solo dopo un 2xx;
- **quarantena** solo dopo 3 rifiuti permanenti (4xx diversi da 401, 403, 408 e 429: i problemi di credenziali non sono un rifiuto dell'esito, vedi §4.3) distribuiti su almeno 10 minuti. Un `complete` in quarantena genera un `fail` sintetico (`agent_error`, con il motivo del rifiuto nel messaggio e `session_id`/`branch` dell'originale), e l'originale viene conservato per diagnosi. Senza, la run resterebbe `running` per sempre;
- un successo che non si riesce a consegnare per errori **transitori** (rete, 5xx, 408, 429) NON DEVE mai diventare un fallimento: resta nell'outbox finché non passa. Solo la quarantena qui sopra, cioè un rifiuto permanente del server, porta al `fail` sintetico.

**Parametri** (inviati dal server in `config`, con questi valori di default):

| Parametro | Default | Note |
|---|---|---|
| `heartbeat_interval_s` | 15 | |
| `runtime_stale_after_s` | 150 | il server lo segna offline. DEVE essere > 2 × heartbeat |
| `reconnect_grace_s` | 10800 | le run di un runtime offline falliscono come `runtime_offline` solo dopo questo tempo |
| `claim_poll_s` | 30 | ±20% di jitter |
| `prepare_lease_s` / `prepare_lease_renew_s` | 45 / 15 | |
| `redelivery_after_s` | 90 | `dispatched` senza lease → di nuovo `queued` |
| `dispatch_timeout_s` | 300 | `dispatched` bloccata con runtime vivo → `failed` (`dispatch_timeout`) |
| `status_poll_s` | 5 | |
| `event_flush_ms` | 250 | |
| `late_event_grace_s` | 60 | eventi e uso dei token accettati fino a 60 s dopo l'esito terminale (flush finale del daemon). Oltre: 409 `invalid_transition` |
| `cancel_ack_timeout_s` | 120 | una run con `cancel_requested` senza `cancel-ack` entro questo tempo → `cancelled` d'ufficio |
| `run_token_max_ttl_s` | 86400 | **in v1 le run oltre 24 h non sono supportate**: il token scade e l'agente perde l'accesso all'app. Il watchdog di inattività (2 h) le chiude quasi sempre prima |
| `max_concurrent_runs` (per daemon) | 20 | limite superiore di sicurezza. I limiti veri sono per agente e per runtime, sul server |
| `wake.keepalive_s` | 25 | intervallo dei keepalive sul canale di sveglia (§9) |

**Sweeper (server, ogni 30 s):**
- runtime → offline dopo `runtime_stale_after_s`;
- `dispatched` → riconsegna o `dispatch_timeout`;
- run di runtime offline oltre `reconnect_grace_s` → `failed(runtime_offline)` + retry `deferred`;
- **una run `running` non viene mai chiusa a orologio se il suo runtime manda heartbeat.** Vale solo il watchdog di inattività del daemon.

---

## 12. Sicurezza: riepilogo obbligatorio

1. Token salvati **solo come hash** (SHA-256).
2. Il device token sta nel keychain. Il token di run va all'agente solo tramite env o header MCP. **Mai in argv** (si vede in `ps`).
3. Il server ignora qualsiasi header di identità inviato dal client: l'identità viene solo dal token.
4. **Endpoint locali del daemon** (`/health`, `/shutdown`, eventuale API locale):
   - solo su `127.0.0.1`;
   - `/shutdown` e le mutazioni richiedono un segreto locale (file 0600);
   - `/health` restituisce l'identità (`daemon_id`, pid, profilo), da verificare prima di uno stop.
5. Gli aggiornamenti del daemon DEVONO essere **firmati**: il checksum da solo non basta. Si applicano solo quando non ci sono run attive.
6. Redazione dei segreti su entrambi i lati (§8).
7. Path locali validati dal daemon: niente `/`, `$HOME`, cartelle di sistema, anche dopo la risoluzione dei symlink.

---

## 13. Fuori dalla v1 (riservati)

- `POST /pair/device-code`: login senza browser.
- `workspace.managed_clone`, `waiting_local`: modalità in-place con lock condiviso.
- `run.steer`: `GET /runs/{id}/inputs`, `POST /runs/{id}/inputs/{iid}/ack`.
- Ambienti di sviluppo (dev server per run) e relativi comandi via heartbeat.
- Claim o altri comandi sul canale di sveglia (in v1 è solo un segnale, §9).

---

## 14. Conformità

Una suite di test di conformità (fase 1) DEVE coprire almeno:
- fencing: `start` con token vecchio → 409;
- idempotenza: `complete` ripetuto → 200 senza effetti; eventi duplicati ignorati; uso dei token rinviato → nessun doppio conteggio;
- riconsegna dopo una risposta di claim persa;
- `recover-orphans` solo al primo avvio del processo, **dopo** il replay dell'outbox, e senza toccare le run in `pending_terminal_run_ids`;
- un retry eredita sessione e branch quando la sessione non è avvelenata;
- `GET /daemons/{id}/wake` con il device token di un altro daemon → 403;
- sveglia: `ready` come primo messaggio, keepalive entro `wake.keepalive_s`, nomi sconosciuti ignorati;
- token di run rifiutato dopo lo stato terminale;
- `max_runs: 0` non assegna nulla;
- byte NUL rimossi.

Il **server** viene testato con un daemon finto, il **daemon** con un server finto che implementa questo OpenAPI.

---

## Appendice A — Profili di policy (DA DECIDERE)

Decisione aperta: quanto restringere i permessi degli agenti. Il protocollo trasporta solo il nome del profilo. La semantica va definita qui, per provider, prima di attivare `policy.enforce`.

Bozza di partenza, non normativa:

| Profilo | Intento |
|---|---|
| `permissive` | consenti tutto. Il controllo resta a sandbox del sistema operativo, protezione dei branch e credenziali |
| `default` | consenti automaticamente lettura, modifica dentro la worktree e comandi di test o build noti. Nega push su branch protetti e scritture fuori dalla worktree. Tutto il resto: consentito e registrato con un evento `permission` |
| `strict` | come `default`, ma tutto ciò che non è nell'elenco consentito viene negato |

Per ogni provider va specificato come si attiva la modalità che chiede i permessi:
- Claude: niente `bypassPermissions`, con le richieste che arrivano come `can_use_tool`;
- Codex: una policy di approvazione e una sandbox diverse da `danger-full-access`;
- ACP: varia da agente ad agente.
