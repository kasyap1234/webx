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
	"syscall"

	"github.com/kasyap1234/webx/internal/boot"
	"github.com/kasyap1234/webx/internal/config"
	"github.com/kasyap1234/webx/internal/serve"
	"github.com/kasyap1234/webx/internal/store"
)

func main() {
	get, fileKeys, path, ferr := config.OSLayered()
	if ferr != nil {
		fmt.Fprintf(os.Stderr, "webxd: config %s: %v\n", path, ferr)
	}
	d, err := parseConfig(os.Args[1:], get, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "webxd:", err)
		os.Exit(2)
	}
	for _, w := range boot.Warnings(append(config.EnvNames(), fileKeys...)) {
		fmt.Fprintln(os.Stderr, "webxd:", w)
	}
	if err := run(d); err != nil {
		fmt.Fprintln(os.Stderr, "webxd:", err)
		os.Exit(1)
	}
}

// daemon is webxd's validated startup configuration: the process-level
// settings (flags over WEBXD_* over defaults) plus the full webx Config that
// is installed into the library packages.
type daemon struct {
	Addr    string
	Backend string // "pg" | "sqlite"
	DSN     string
	Workers int
	Cfg     config.Config
}

// parseConfig loads and validates the whole environment (every bad value is
// reported at once), then layers flags over it and rejects an unusable
// combination before anything is opened or bound.
func parseConfig(args []string, getenv func(string) string, out io.Writer) (daemon, error) {
	cfg, err := config.Load(getenv)
	if err != nil {
		return daemon{}, fmt.Errorf("invalid configuration:\n%w", err)
	}
	d := daemon{Cfg: cfg}
	fs := flag.NewFlagSet("webxd", flag.ContinueOnError)
	fs.SetOutput(out)
	fs.StringVar(&d.Addr, "addr", cfg.Jobs.Addr, "listen address")
	fs.StringVar(&d.Backend, "store", cfg.Jobs.Store, "job store: pg|sqlite")
	fs.StringVar(&d.DSN, "dsn", cfg.Jobs.DSN, "postgres://... or sqlite file path")
	fs.IntVar(&d.Workers, "workers", cfg.Jobs.Workers, "job workers")
	if err := fs.Parse(args); err != nil {
		return daemon{}, err
	}
	if fs.NArg() > 0 {
		return daemon{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	return d, d.validate()
}

func (c *daemon) validate() error {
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

func run(cfg daemon) error {
	if err := boot.Apply(cfg.Cfg); err != nil {
		return err
	}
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
	return serve.New(st, boot.ServeOptions(cfg.Cfg)).Run(ctx, cfg.Addr, cfg.Workers)
}

func openStore(cfg daemon) (store.Store, error) {
	if cfg.Backend == "sqlite" {
		return store.OpenSQLite(cfg.DSN)
	}
	return store.OpenPostgres(cfg.DSN)
}
