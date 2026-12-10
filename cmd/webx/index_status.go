package main

// index_status.go — `webx index --status|--flush` and the index row of
// `webx doctor`: schema version plus the async-embedding backlog.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/kasyap1234/webx/web/index"
)

// indexStatus is the JSON contract of `webx index --status`.
type indexStatus struct {
	Path          string `json:"path"`
	SchemaVersion int    `json:"schema_version"`
	Pages         int    `json:"pages"`
	EmbedPending  int    `json:"embed_pending"`
	EmbedFailed   int    `json:"embed_failed"`
	EmbedError    string `json:"embed_last_error,omitempty"`
}

// readIndexStatus summarizes the index at path. With flush it opens for
// writing, first draining the embed queue and rebuilding the ANN graph;
// otherwise it opens read-only and changes nothing.
func readIndexStatus(ctx context.Context, path string, flush bool) (indexStatus, error) {
	st := indexStatus{Path: path}
	idx, err := index.OpenWith(path, index.OpenOptions{ReadOnly: !flush})
	if err != nil {
		return st, err
	}
	defer idx.Close()
	if flush {
		if err := idx.Flush(ctx); err != nil {
			return st, fmt.Errorf("flush embeddings: %w", err)
		}
		if err := idx.BuildANN(ctx); err != nil {
			return st, fmt.Errorf("build ann: %w", err)
		}
	}
	if st.SchemaVersion, err = idx.SchemaVersion(ctx); err != nil {
		return st, err
	}
	if st.Pages, err = idx.Stats(ctx); err != nil {
		return st, err
	}
	es, err := idx.EmbedStatus(ctx)
	if err != nil {
		return st, err
	}
	st.EmbedPending, st.EmbedFailed, st.EmbedError = es.Pending, es.Failed, es.LastError
	return st, nil
}

// indexHealth is the doctor row for the local index: schema version and the
// embedding backlog. A missing index is not an error (empty note = no row);
// failed embeddings are, since semantic search silently misses those docs.
func indexHealth(ctx context.Context, path string) (ok bool, note string) {
	if !index.Exists(path) {
		return true, ""
	}
	st, err := readIndexStatus(ctx, path, false)
	if err != nil {
		return false, err.Error()
	}
	note = fmt.Sprintf("schema v%d, %d pages, embed backlog %d pending / %d failed",
		st.SchemaVersion, st.Pages, st.EmbedPending, st.EmbedFailed)
	if st.EmbedError != "" {
		note += " (" + st.EmbedError + ")"
	}
	return st.EmbedFailed == 0, note
}

// writeIndexStatus renders st as JSON or as text.
func writeIndexStatus(w io.Writer, st indexStatus, asJSON bool) error {
	if asJSON {
		return json.NewEncoder(w).Encode(st)
	}
	fmt.Fprintf(w, "index:   %s\nschema:  v%d\npages:   %d\nembed:   %d pending, %d failed\n",
		st.Path, st.SchemaVersion, st.Pages, st.EmbedPending, st.EmbedFailed)
	if st.EmbedError != "" {
		fmt.Fprintf(w, "last embed error: %s\n", st.EmbedError)
	}
	return nil
}
