// webxd — the durable webx server edition. Same routes as `webx serve`,
// backed by Postgres (multi-worker job claims via SKIP LOCKED) or SQLite
// for single-node durability.
//
//	webxd --addr :8080 --dsn postgres://user:pass@host/webx
//	webxd --addr :8080 --store sqlite --dsn /path/jobs.db
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/kasyap1234/webx/internal/serve"
	"github.com/kasyap1234/webx/internal/store"
)

func main() {
	addr := flag.String("addr", envOr("WEBXD_ADDR", ":8080"), "listen address")
	backend := flag.String("store", envOr("WEBXD_STORE", "pg"), "job store: pg|sqlite")
	dsn := flag.String("dsn", envOr("WEBXD_DSN", ""), "postgres://… or sqlite file path")
	workers := flag.Int("workers", envInt("WEBXD_WORKERS", 4), "job workers")
	flag.Parse()

	if err := run(*addr, *backend, *dsn, *workers); err != nil {
		fmt.Fprintln(os.Stderr, "webxd:", err)
		os.Exit(1)
	}
}

func run(addr, backend, dsn string, workers int) error {
	st, err := openStore(backend, dsn)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	// Closed only after Run returns: workers and the usage ledger write to
	// the store until they have drained.
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	fmt.Fprintf(os.Stderr, "webxd listening on %s (store=%s workers=%d)\n", addr, backend, workers)
	return serve.New(st).Run(ctx, addr, workers)
}

func openStore(backend, dsn string) (store.Store, error) {
	switch backend {
	case "pg", "postgres":
		if dsn == "" {
			return nil, fmt.Errorf("--dsn postgres://… required for --store pg")
		}
		return store.OpenPostgres(dsn)
	case "sqlite":
		return store.OpenSQLite(dsn)
	default:
		return nil, fmt.Errorf("unknown --store %s", backend)
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	var n int
	if v := os.Getenv(k); v != "" {
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 {
			return n
		}
	}
	return def
}
