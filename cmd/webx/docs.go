package main

// docs.go — `webx docs`: versioned, offline documentation packs for the
// libraries a project depends on. The engine lives in web/docs; this file is
// flag parsing and output only.

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/kasyap1234/webx/web/docs"
	"github.com/kasyap1234/webx/web/netguard"
	"github.com/spf13/cobra"
)

// docsCLI carries the flag state of the docs subcommands. Each newDocsCmd
// call builds an independent set, so commands never share flag values.
type docsCLI struct {
	indirect, dev, ignoreRobots, noBuild bool
	limit, k, maxTokens, conc            int
	rate                                 float64
	lib                                  string
}

func newDocsCmd() *cobra.Command {
	c := &docsCLI{}
	root := &cobra.Command{
		Use:   "docs",
		Short: "Versioned offline docs packs for your project's dependencies",
		Long: "Resolve the libraries in go.mod / package.json / pyproject.toml / Cargo.toml to their exact " +
			"versions, install a searchable doc pack for each (downloaded prebuilt from WEBX_DOCPACKS_URL, " +
			"or crawled locally), and search them offline.\n\nSpecs are [eco:]lib[@version], eco one of " +
			"go|npm|pypi|crates; it's inferred from your project when omitted.",
	}
	resolve := &cobra.Command{
		Use: "resolve [dir]", Short: "List dependencies with exact versions", Args: cobra.MaximumNArgs(1),
		RunE: c.resolve,
	}
	resolve.Flags().BoolVar(&c.indirect, "indirect", false, "include go.mod // indirect requirements")
	resolve.Flags().BoolVar(&c.dev, "dev", false, "include dev/test dependencies")

	build := &cobra.Command{
		Use: "build <lib>[@version]", Short: "Crawl a library's docs into a local pack", Args: cobra.ExactArgs(1),
		RunE: c.build,
	}
	c.buildFlags(build)

	pull := &cobra.Command{
		Use: "pull <lib>[@version]", Short: "Download a prebuilt pack (builds locally if none exists)", Args: cobra.ExactArgs(1),
		RunE: c.pull,
	}
	pull.Flags().BoolVar(&c.noBuild, "no-build", false, "fail instead of building locally when no prebuilt pack exists")
	c.buildFlags(pull)

	sync := &cobra.Command{
		Use: "sync [dir]", Short: "Install packs for every dependency of the project", Args: cobra.MaximumNArgs(1),
		RunE: c.sync,
	}
	sync.Flags().BoolVar(&c.indirect, "indirect", false, "include go.mod // indirect requirements")
	sync.Flags().BoolVar(&c.dev, "dev", false, "include dev/test dependencies")
	sync.Flags().IntVar(&c.conc, "concurrency", 3, "dependencies processed in parallel")
	c.buildFlags(sync)

	search := &cobra.Command{
		Use: `search "<query>"`, Short: "Search installed packs", Args: cobra.ExactArgs(1),
		RunE: c.search,
	}
	search.Flags().StringVar(&c.lib, "lib", "", "restrict to one library: name or name@version")
	search.Flags().IntVarP(&c.k, "k", "k", 8, "max results")
	search.Flags().IntVar(&c.maxTokens, "max-tokens", 2000, "token budget for the returned passages")

	ls := &cobra.Command{Use: "ls", Short: "List installed packs", Args: cobra.NoArgs, RunE: c.ls}
	rm := &cobra.Command{
		Use: "rm <lib>[@version]", Short: "Remove installed packs (all versions without @version)", Args: cobra.ExactArgs(1),
		RunE: c.rm,
	}
	export := &cobra.Command{
		Use: "export <dir>", Short: "Write installed packs + index.json as release assets (for pack publishers)",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			idx, err := docsStore().Export(args[0])
			if err != nil {
				return err
			}
			if format == "json" {
				return printJSON(cmd, idx)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "exported %d packs to %s\n", len(idx.Packs), args[0])
			return err
		},
	}
	root.AddCommand(resolve, build, pull, sync, search, ls, rm, export)
	for _, sc := range root.Commands() {
		sc.SilenceUsage = true
		sc.Args = usageArgs(sc.Args) // arg-count mistakes exit 2, like every other command
	}
	return root
}

func (c *docsCLI) buildFlags(cmd *cobra.Command) {
	cmd.Flags().IntVar(&c.limit, "limit", 500, "max pages per pack")
	cmd.Flags().Float64Var(&c.rate, "rate", 3, "requests per second per host")
	cmd.Flags().BoolVar(&c.ignoreRobots, "ignore-robots", false, "don't honor robots.txt (default: honored)")
}

func (c *docsCLI) buildOptions(logf func(string, ...any)) docs.BuildOptions {
	return docs.BuildOptions{
		Limit: c.limit, RatePerSec: c.rate, IgnoreRobots: c.ignoreRobots,
		Policy: netguard.FromEnv(), Logf: logf,
	}
}

func stderrLogf(cmd *cobra.Command) func(string, ...any) {
	w := cmd.ErrOrStderr()
	return func(f string, a ...any) { fmt.Fprintf(w, "webx: "+f+"\n", a...) }
}

func docsStore() docs.Store { return docs.Store{Dir: docs.DefaultDir()} }

func newResolver(s docs.Store) *docs.Resolver { return docs.NewResolver(docs.NewCache(s.CacheDir())) }

// completeSpec parses arg and fills ecosystem/version from the project in
// the working directory.
func completeSpec(arg string) (docs.Spec, error) {
	spec, err := docs.ParseSpec(arg)
	if err != nil {
		return spec, usageErr(err)
	}
	deps, _ := docs.ResolveDir(".", docs.ResolveOptions{Indirect: true, Dev: true})
	if spec, err = spec.Complete(deps); err != nil {
		return spec, usageErr(err)
	}
	return spec, nil
}

func (c *docsCLI) resolve(cmd *cobra.Command, args []string) error {
	dir := "."
	if len(args) == 1 {
		dir = args[0]
	}
	deps, err := docs.ResolveDir(dir, docs.ResolveOptions{Indirect: c.indirect, Dev: c.dev})
	if err != nil && len(deps) == 0 {
		return err
	}
	if err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "webx: %v\n", err)
	}
	if format == "json" {
		return printJSON(cmd, nonNil(deps))
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
	for _, d := range deps {
		ver := d.Version
		if ver == "" {
			ver = "(latest)"
		} else if !d.Exact {
			ver = "~" + ver // a range minimum, not a lock
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", d.Ecosystem, d.Name, ver, d.File)
	}
	return tw.Flush()
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func (c *docsCLI) build(cmd *cobra.Command, args []string) error {
	spec, err := completeSpec(args[0])
	if err != nil {
		return err
	}
	m, err := c.buildPack(cmd, spec)
	if err != nil {
		return err
	}
	return printManifest(cmd, m)
}

func (c *docsCLI) buildPack(cmd *cobra.Command, spec docs.Spec) (*docs.Manifest, error) {
	store := docsStore()
	logf := stderrLogf(cmd)
	src, err := newResolver(store).Resolve(cmd.Context(), spec.Ecosystem, spec.Lib, spec.Version)
	if err != nil {
		return nil, err
	}
	logf("building %s:%s@%s from %s", src.Ecosystem, src.Lib, src.Version, strings.Join(append(src.Roots, src.Pages...), ", "))
	return store.Build(cmd.Context(), src, c.buildOptions(logf))
}

func (c *docsCLI) pull(cmd *cobra.Command, args []string) error {
	spec, err := completeSpec(args[0])
	if err != nil {
		return err
	}
	store := docsStore()
	m, updated, err := docs.NewPuller(store).Pull(cmd.Context(), spec)
	switch {
	case err == nil:
		if !updated {
			fmt.Fprintf(cmd.ErrOrStderr(), "webx: %s@%s already up to date\n", m.Lib, m.Version)
		}
	case errors.Is(err, docs.ErrNotAvailable) && !c.noBuild:
		fmt.Fprintf(cmd.ErrOrStderr(), "webx: no prebuilt pack for %s — building locally\n", spec)
		m, err = c.buildPack(cmd, spec)
		if err != nil {
			return err
		}
	default:
		return err
	}
	return printManifest(cmd, m)
}

func printManifest(cmd *cobra.Command, m *docs.Manifest) error {
	if format == "json" {
		return printJSON(cmd, m)
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s:%s@%s  %d pages  %s  sha256:%.12s\n",
		m.Ecosystem, m.Lib, m.Version, m.Pages, humanBytes(m.Bytes), m.SHA256)
	return err
}

func (c *docsCLI) sync(cmd *cobra.Command, args []string) error {
	dir := "."
	if len(args) == 1 {
		dir = args[0]
	}
	deps, err := docs.ResolveDir(dir, docs.ResolveOptions{Indirect: c.indirect, Dev: c.dev})
	if err != nil && len(deps) == 0 {
		return err
	}
	logf := stderrLogf(cmd)
	logf("syncing %d dependencies", len(deps))
	store := docsStore()
	sy := &docs.Syncer{
		Store: store, Resolver: newResolver(store), Puller: docs.NewPuller(store),
		Build: c.buildOptions(logf), Concurrency: c.conc, Logf: logf,
	}
	results := sy.Sync(cmd.Context(), deps)
	failed := 0
	for _, r := range results {
		if r.Status == docs.StatusFailed {
			failed++
		}
	}
	if format == "json" {
		if err := printJSON(cmd, nonNil(results)); err != nil {
			return err
		}
	} else {
		tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
		for _, r := range results {
			fmt.Fprintf(tw, "%s\t%s@%s\t%s\t%s\n", r.Dep.Ecosystem, r.Dep.Name, r.Version, r.Status, r.Error)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d dependencies failed", failed, len(results))
	}
	return nil
}

func (c *docsCLI) search(cmd *cobra.Command, args []string) error {
	opt := docs.SearchOptions{Query: args[0], K: c.k, MaxTokens: c.maxTokens}
	if c.lib != "" {
		spec, err := docs.ParseSpec(c.lib)
		if err != nil {
			return usageErr(err)
		}
		opt.Ecosystem, opt.Lib, opt.Version = spec.Ecosystem, spec.Lib, spec.Version
	}
	results, err := docsStore().Search(cmd.Context(), opt)
	if err != nil {
		return err
	}
	tokens := 0
	for _, r := range results {
		tokens += r.EstTokens
	}
	if format == "json" {
		return printJSON(cmd, map[string]any{"query": opt.Query, "results": nonNil(results), "est_tokens": tokens})
	}
	return writeDocResults(cmd.OutOrStdout(), results)
}

func writeDocResults(w io.Writer, results []docs.Result) error {
	if len(results) == 0 {
		_, err := fmt.Fprintln(w, "no results — install packs with `webx docs sync` or `webx docs pull <lib>`")
		return err
	}
	for i, r := range results {
		head := r.Title
		if r.HeadingPath != "" {
			head = r.HeadingPath
		}
		if _, err := fmt.Fprintf(w, "[%d] %s@%s — %s (~%d tokens)\n    %s\n%s\n\n",
			i+1, r.Lib, r.Version, head, r.EstTokens, r.URL, r.Text); err != nil {
			return err
		}
	}
	return nil
}

func (c *docsCLI) ls(cmd *cobra.Command, _ []string) error {
	packs, err := docsStore().List()
	if err != nil {
		return err
	}
	if format == "json" {
		return printJSON(cmd, nonNil(packs))
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
	for _, m := range packs {
		vec := ""
		if m.Embedded {
			vec = "vec"
		}
		fmt.Fprintf(tw, "%s\t%s@%s\t%d pages\t%s\t%s\t%s\n", m.Ecosystem, m.Lib, m.Version, m.Pages,
			humanBytes(m.Bytes), m.BuiltAt.Format(time.DateOnly), vec)
	}
	return tw.Flush()
}

func (c *docsCLI) rm(cmd *cobra.Command, args []string) error {
	spec, err := docs.ParseSpec(args[0])
	if err != nil {
		return usageErr(err)
	}
	n, err := docsStore().Remove(spec)
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("no installed pack matches %s", spec)
	}
	if format == "json" {
		return printJSON(cmd, map[string]int{"removed": n})
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "removed %d pack(s)\n", n)
	return err
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGT"[exp])
}
