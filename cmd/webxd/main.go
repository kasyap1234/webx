// webxd — the durable webx server edition. Same routes as `webx serve`,
// backed by Postgres (multi-worker job claims via SKIP LOCKED) or SQLite
// for single-node durability.
//
//	webxd --addr :8080 --dsn postgres://user:pass@host/webx
//	webxd --addr :8080 --store sqlite --dsn /path/jobs.db
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/kasyap1234/webx/internal/serve"
	"github.com/kasyap1234/webx/internal/store"
)

func main() {
	cfg, err := parseConfig(os.Args[1:], os.Getenv, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "webxd:", err)
		os.Exit(2)
	}
	if err := run(cfg); err != nil {
		fmt.Fprintln(os.Stderr, "webxd:", err)
		os.Exit(1)
	}
}

// config is webxd's validated startup configuration. Flags override the
// WEBXD_* environment, which overrides the defaults.
type config struct {
	Addr    string
	Backend string // "pg" | "sqlite"
	DSN     string
	Workers int
}

// parseConfig reads flags (usage goes to out) over env defaults and rejects
// an unusable combination before anything is opened or bound.
func parseConfig(args []string, getenv func(string) string, out io.Writer) (config, error) {
	envOr := func(k, def string) string {
		if v := getenv(k); v != "" {
			return v
		}
		return def
	}
	workers := 4
	if v := getenv("WEBXD_WORKERS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return config{}, fmt.Errorf("WEBXD_WORKERS=%q: not an integer", v)
		}
		workers = n
	}

	var c config
	fs := flag.NewFlagSet("webxd", flag.ContinueOnError)
	fs.SetOutput(out)
	fs.StringVar(&c.Addr, "addr", envOr("WEBXD_ADDR", ":8080"), "listen address")
	fs.StringVar(&c.Backend, "store", envOr("WEBXD_STORE", "pg"), "job store: pg|sqlite")
	fs.StringVar(&c.DSN, "dsn", getenv("WEBXD_DSN"), "postgres://… or sqlite file path")
	fs.IntVar(&c.Workers, "workers", workers, "job workers")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	if fs.NArg() > 0 {
		return config{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	return c, c.validate()
}

func (c *config) validate() error {
	switch c.Backend {
	case "pg", "postgres":
		c.Backend = "pg"
		if c.DSN == "" {
			return errors.New("--dsn postgres://… required for --store pg")
		}
	case "sqlite":
	default:
		return fmt.Errorf("unknown --store %q (want pg or sqlite)", c.Backend)
	}
	if c.Workers < 1 {
		return fmt.Errorf("--workers must be at least 1, got %d", c.Workers)
	}
	if c.Addr == "" {
		return errors.New("--addr must not be empty")
	}
	return nil
}

func run(cfg config) error {
	st, err := openStore(cfg)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	// Closed only after Run returns: workers and the usage ledger write to
	// the store until they have drained.
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	fmt.Fprintf(os.Stderr, "webxd listening on %s (store=%s workers=%d)\n", cfg.Addr, cfg.Backend, cfg.Workers)
	return serve.New(st).Run(ctx, cfg.Addr, cfg.Workers)
}

func openStore(cfg config) (store.Store, error) {
	if cfg.Backend == "sqlite" {
		return store.OpenSQLite(cfg.DSN)
	}
	return store.OpenPostgres(cfg.DSN)
}
