// convert turns the raw public QA benchmark downloads into the JSONL shape
// `webx eval --bench` loads (see web/eval/bench.go): one object per line with
//
//	{"question": "...", "answers": ["...", ...], "gold_urls": ["https://..."]}
//
// Supported inputs (-dataset):
//
//	simpleqa  google/simpleqa-verified CSV: problem, answer, urls, topic, ...
//	freshqa   FreshQA sheet export: id, split, question, false_premise, source, answer_0..answer_9
//	frames    google/frames-benchmark test.tsv: Prompt, Answer, wikipedia_link_1..10, wikipedia_link_11+
//
// FreshQA's false-premise questions are dropped: their gold "answers" are
// prose rebuttals ("No animal has ever landed on the moon") that a
// substring-in-passages metric cannot meaningfully score.
//
// Usage:
//
//	go run ./scripts/bench/convert -dataset simpleqa -in raw.csv -out full.jsonl [-sample 50 -sample-out s.jsonl]
package main

import (
	"bufio"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

// item mirrors eval.BenchItem plus provenance fields the loader ignores.
type item struct {
	Question string   `json:"question"`
	Answers  []string `json:"answers"`
	GoldURLs []string `json:"gold_urls,omitempty"`
	Topic    string   `json:"topic,omitempty"`
}

func main() {
	dataset := flag.String("dataset", "", "simpleqa | freshqa | frames")
	in := flag.String("in", "", "raw input file")
	out := flag.String("out", "", "full JSONL output")
	sample := flag.Int("sample", 0, "also write an evenly-spaced sample of N items")
	sampleOut := flag.String("sample-out", "", "sample JSONL output (with -sample)")
	flag.Parse()

	if err := run(*dataset, *in, *out, *sample, *sampleOut); err != nil {
		fmt.Fprintln(os.Stderr, "convert:", err)
		os.Exit(1)
	}
}

func run(dataset, in, out string, sample int, sampleOut string) error {
	if in == "" || out == "" {
		return errors.New("-in and -out are required")
	}
	f, err := os.Open(in)
	if err != nil {
		return err
	}
	defer f.Close()

	var items []item
	switch dataset {
	case "simpleqa":
		items, err = readTable(f, ',', simpleQA)
	case "freshqa":
		items, err = readTable(f, ',', freshQA)
	case "frames":
		items, err = readTable(f, '\t', frames)
	default:
		return fmt.Errorf("unknown -dataset %q", dataset)
	}
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return errors.New("no usable rows converted")
	}
	if err := writeJSONL(out, items); err != nil {
		return err
	}
	fmt.Printf("%s: %d items -> %s\n", dataset, len(items), out)
	if sample > 0 && sampleOut != "" {
		s := evenSample(items, sample)
		if err := writeJSONL(sampleOut, s); err != nil {
			return err
		}
		fmt.Printf("%s: %d-item sample -> %s\n", dataset, len(s), sampleOut)
	}
	return nil
}

// rowFn maps one record (keyed by lower-cased header) to an item; ok=false skips it.
type rowFn func(row map[string]string) (item, bool)

// readTable streams a delimited file. It locates the header as the first row
// containing a "question", "problem" or "prompt" column, which also skips the
// banner lines FreshQA's sheet export puts above its real header.
func readTable(r io.Reader, comma rune, fn rowFn) ([]item, error) {
	cr := csv.NewReader(bufio.NewReaderSize(r, 1<<20))
	cr.Comma, cr.FieldsPerRecord, cr.LazyQuotes = comma, -1, true
	var header []string
	var items []item
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if header == nil {
			if hasQuestionColumn(rec) {
				header = make([]string, len(rec))
				for i, h := range rec {
					header[i] = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(h, "\xef\xbb\xbf")))
				}
			}
			continue
		}
		row := make(map[string]string, len(header))
		for i, h := range header {
			if i < len(rec) {
				row[h] = strings.TrimSpace(rec[i])
			}
		}
		if it, ok := fn(row); ok {
			items = append(items, it)
		}
	}
	if header == nil {
		return nil, errors.New("no header row with a question/problem/prompt column")
	}
	return items, nil
}

func hasQuestionColumn(rec []string) bool {
	for _, c := range rec {
		switch strings.ToLower(strings.TrimSpace(c)) {
		case "question", "problem", "prompt":
			return true
		}
	}
	return false
}

func simpleQA(row map[string]string) (item, bool) {
	it := item{Question: row["problem"], Topic: row["topic"]}
	if row["answer"] != "" {
		it.Answers = []string{row["answer"]}
	}
	it.GoldURLs = urlsIn(row["urls"])
	return it, it.Question != "" && len(it.Answers) > 0
}

func freshQA(row map[string]string) (item, bool) {
	if strings.EqualFold(row["false_premise"], "true") {
		return item{}, false
	}
	it := item{Question: row["question"]}
	for i := 0; i <= 9; i++ {
		if a := row[fmt.Sprintf("answer_%d", i)]; a != "" {
			it.Answers = append(it.Answers, a)
		}
	}
	it.GoldURLs = urlsIn(row["source"])
	return it, it.Question != "" && len(it.Answers) > 0
}

func frames(row map[string]string) (item, bool) {
	it := item{Question: row["prompt"]}
	if row["answer"] != "" {
		it.Answers = []string{row["answer"]}
	}
	for i := 1; i <= 10; i++ {
		it.GoldURLs = append(it.GoldURLs, urlsIn(row[fmt.Sprintf("wikipedia_link_%d", i)])...)
	}
	it.GoldURLs = append(it.GoldURLs, urlsIn(row["wikipedia_link_11+"])...)
	return it, it.Question != "" && len(it.Answers) > 0
}

// urlsIn extracts http(s) URLs from a cell holding several separated by
// commas, whitespace or newlines, dropping text-fragment anchors
// ("#:~:text=...") and the stray trailing ")" some SimpleQA rows carry.
func urlsIn(cell string) []string {
	var out []string
	for _, tok := range strings.FieldsFunc(cell, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t' || r == ';'
	}) {
		if !strings.HasPrefix(tok, "http://") && !strings.HasPrefix(tok, "https://") {
			continue
		}
		if i := strings.Index(tok, "#:~:text="); i >= 0 {
			tok = tok[:i]
		}
		if strings.HasSuffix(tok, ")") && strings.Count(tok, "(") < strings.Count(tok, ")") {
			tok = strings.TrimSuffix(tok, ")")
		}
		out = append(out, tok)
	}
	return out
}

// evenSample picks n items at evenly spaced indices: deterministic, no RNG
// seed to document, and spread across the file's topic ordering.
func evenSample(items []item, n int) []item {
	if n >= len(items) {
		return items
	}
	out := make([]item, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, items[i*len(items)/n])
	}
	return out
}

func writeJSONL(path string, items []item) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for _, it := range items {
		if err := enc.Encode(it); err != nil {
			f.Close()
			return err
		}
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
