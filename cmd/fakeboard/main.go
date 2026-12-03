// Command fakeboard runs the in-memory ARP v1 server of package fakeboard,
// for local manual runs against the daemon. Nothing is persisted.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/fakeboard"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fakeboard:", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("listen", "127.0.0.1:7777", "listen address")
	daemonID := flag.String("daemon-id", "", "pre-pair this daemon id and print its device token")
	provider := flag.String("provider", "claude", "provider of the demo agent (with -demo)")
	demo := flag.Bool("demo", false, "seed a demo agent and run for -daemon-id")
	prompt := flag.String("prompt", "Say hello and stop.", "prompt of the demo run")
	sweep := flag.Duration("sweep", 30*time.Second, "sweeper interval")
	verbose := flag.Bool("v", false, "debug logging")
	flag.Parse()

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	srv := fakeboard.New(fakeboard.Options{Logger: logger})

	if *daemonID != "" {
		fmt.Printf("device token for %s: %s\n", *daemonID, srv.AddDevice(*daemonID))
		if *demo {
			agentID := srv.CreateAgent(fakeboard.AgentSpec{DaemonID: *daemonID, Provider: *provider})
			key := "DEMO-1"
			runID := srv.Enqueue(fakeboard.RunSpec{
				AgentID: agentID,
				Subject: arp.Subject{Type: "story", ID: "demo-1", Key: &key},
				Prompt:  *prompt,
			})
			fmt.Printf("demo agent %s, queued run %s\n", agentID, runID)
		}
	} else if *demo {
		return errors.New("-demo requires -daemon-id")
	}
	fmt.Printf("pairing code (120 s): %s\n", srv.NewPairingCode())

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv.StartSweeper(ctx, *sweep)

	hs := &http.Server{Addr: *addr, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	logger.Info("listening", "addr", "http://"+*addr+arp.BasePath)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	srv.Close()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return hs.Shutdown(shutdownCtx)
}
