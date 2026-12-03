# Contribuire

Grazie dell'interesse. Il progetto è in sviluppo e le API possono cambiare.

## Licenza

Il codice è distribuito con la [PolyForm Noncommercial 1.0.0](LICENSE.md).

## Prima di iniziare

- Per modifiche non banali apri prima una issue: si concorda l'approccio prima di scrivere codice.
- Le regole del progetto (struttura, convenzioni, lingua, vincoli) sono in [`AGENTS.md`](AGENTS.md). Valgono per le persone e per gli agenti di coding.
- Le modifiche al protocollo ARP toccano il contratto con i server: vanno discusse in una issue e aggiornate in entrambi i file di [`docs/protocol-spec`](docs/protocol-spec/README.md).

## Pull request

1. Un argomento per pull request.
2. Prima di aprirla:
   ```sh
   gofmt -l .
   go vet ./...
   go test -race ./...
   golangci-lint run ./...
   ```
3. Aggiorna [`CHANGELOG.md`](CHANGELOG.md) nella sezione `[Unreleased]`.
4. Nuovo comportamento di un driver → nuovo test, su una trascrizione registrata dal CLI reale e anonimizzata.
5. Nessun riferimento a persone, aziende o progetti di terzi (vedi `AGENTS.md`).

La CI deve essere verde prima del merge.
