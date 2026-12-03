# agent-daemon

Daemon locale che esegue agenti di coding (Claude Code, Codex, opencode…) sul computer dello sviluppatore, per conto di una board centrale condivisa dal team.

- **Nessun vincolo di provider:** guida i CLI originali degli agenti, con il login dello sviluppatore. Il server riceve solo eventi normalizzati.
- **Nessun vincolo di VCS:** lavora su worktree git locali.
- **Protocollo aperto:** il daemon parla con il server tramite **ARP v1** (Agent Run Protocol), descritto in [`docs/protocol-spec`](docs/protocol-spec/README.md). Qualsiasi server che rispetta la specifica può usarlo.

> **Stato:** in sviluppo, nessuna release. Le API possono cambiare.

## Come funziona

```
Board (server)  ──HTTP──►  agent-daemon (laptop)  ──avvia──►  CLI dell'agente  ──►  repo locale
      ▲                         │
      └──── eventi ed esito ────┘
```

1. Il daemon si registra e dichiara quali CLI sono installati.
2. Prende una run dalla coda del server (claim).
3. Prepara una worktree e avvia il CLI dell'agente con il prompt.
4. Inoltra al server gli eventi (testo, tool, permessi, uso dei token) e infine l'esito.

Ogni richiesta di permesso dell'agente passa da un'unica funzione di policy. Se la policy non c'è, tutto viene negato.

Il flusso completo, con diagrammi, è in [`docs/protocol-spec/flusso-arp.html`](docs/protocol-spec/flusso-arp.html).

## Struttura

| Package | Cosa fa | Stato |
|---|---|---|
| [`drivers`](drivers/drivers.go) | Contratto comune a tutti gli agenti: eventi, esito, hook dei permessi, registry | ✅ |
| [`drivers/process`](drivers/process/process_unix.go) | Avvio e arresto dei processi: gruppo di processi, stdin asincrono, righe fino a 32 MiB | ✅ Unix |
| [`drivers/claude`](drivers/claude/claude.go) | Driver per Claude Code (protocollo stream-json) | ✅ |
| `drivers/codex`, `drivers/acp` | Driver per Codex e per gli agenti ACP | da fare |
| [`arp`](arp/arp.go) | Tipi del protocollo ARP v1 condivisi da client e server: date, path, errori | ✅ |
| [`client`](client/doc.go) | Client ARP: registrazione, heartbeat, claim, eventi a batch, outbox durevole, sveglia SSE/WebSocket | ✅ |
| [`redact`](redact/redact.go) | Redazione dei segreti in testo e JSON prima dell'invio | ✅ |
| [`fakeboard`](fakeboard/server.go), [`cmd/fakeboard`](cmd/fakeboard/main.go) | Server ARP finto in memoria, per i test e per provare il daemon in locale | ✅ |
| [`conformance`](conformance/doc.go) | Test d'integrazione client ↔ fakeboard sui punti di conformità della specifica | ✅ |
| [`workspace`](workspace/workspace.go) | Prepara e chiude la cartella di ogni run: worktree dal checkout locale con snapshot, brief, skill e MCP, finalizzazione e pulizia periodica | ✅ Unix |
| `cmd/agentd` | Il daemon da installare | da fare |

## Uso del driver

```go
import (
	"github.com/dursofabio/agent-daemon/drivers"
	_ "github.com/dursofabio/agent-daemon/drivers/claude"
)

d, _ := drivers.Get("claude")
s, err := d.Start(ctx, drivers.RunSpec{
	Workdir: "/path/to/worktree",
	Prompt:  "Implementa la storia US-12",
	OnPermission: func(ctx context.Context, r drivers.PermissionRequest) drivers.PermissionDecision {
		return drivers.PermissionDecision{Allow: r.Tool == "Read"}
	},
})
if err != nil { /* ... */ }

for ev := range s.Events() { // con perdite: solo per UI e log
	fmt.Println(ev.Kind, ev.Text)
}
res := s.Wait()              // unica fonte di verità sull'esito
```

## Sviluppo

Requisiti: Go 1.26+, macOS o Linux.

```sh
go vet ./...
go test -race ./...                                    # nessun CLI reale, nessuna quota
golangci-lint run ./...
AGENTD_SMOKE=1 go test ./drivers/claude -run Smoke -v  # usa il CLI claude installato (modello haiku)
```

I test del driver riproducono trascrizioni registrate dal CLI reale ([`drivers/claude/testdata`](drivers/claude/testdata)): il binario di test fa da CLI finto.

## Documentazione

- [Specifica ARP v1](docs/protocol-spec/README.md) e [OpenAPI](docs/protocol-spec/openapi.yaml)
- [Flusso visuale](docs/protocol-spec/flusso-arp.html)
- [Architettura delle librerie](docs/ARCHITETTURA-librerie.md)
- [Istruzioni per gli agenti di coding](AGENTS.md) e [come contribuire](CONTRIBUTING.md)
- [Changelog](CHANGELOG.md)

## Licenza

[PolyForm Noncommercial 1.0.0](LICENSE.md): uso consentito solo per scopi non commerciali (studio, ricerca, progetti personali). Per qualsiasi uso commerciale serve un accordo scritto con l'autore.
