package main

// exit.go — the CLI's failure contract: every error maps to a documented
// exit code, and with `-f json` is reported as a JSON envelope on stderr
// (stdout stays reserved for the command's payload).
//
//	0    success
//	1    generic failure
//	2    usage error (bad flag, missing argument, unsupported --api)
//	3    network / fetch failure (DNS, connect, timeout, HTTP error, render)
//	4    blocked or forbidden (SSRF/domain policy, HTTP 403)
//	5    authentication, payment or quota (HTTP 401/402/429, rate limited)
//	130  interrupted (SIGINT / SIGTERM)

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"

	"github.com/kasyap1234/webx/web/fetch"
	"github.com/spf13/cobra"
)

const (
	exitOK          = 0
	exitGeneric     = 1
	exitUsage       = 2
	exitNetwork     = 3
	exitBlocked     = 4
	exitPayment     = 5
	exitInterrupted = 130
)

// exitErr carries an explicit exit code (and machine code) through the
// error chain.
type exitErr struct {
	code    int
	name    string // stable machine code for the JSON envelope
	wrapped error
}

func (e *exitErr) Error() string { return e.wrapped.Error() }
func (e *exitErr) Unwrap() error { return e.wrapped }

// usageErr marks err as a usage error (exit 2).
func usageErr(err error) error {
	var ee *exitErr
	if err == nil || errors.As(err, &ee) {
		return err
	}
	return &exitErr{code: exitUsage, name: "usage", wrapped: err}
}

func usageErrf(format string, a ...any) error { return usageErr(fmt.Errorf(format, a...)) }

// usageArgs wraps a cobra Args validator so its failures are usage errors.
func usageArgs(orig cobra.PositionalArgs) cobra.PositionalArgs {
	if orig == nil {
		return nil
	}
	return func(cmd *cobra.Command, args []string) error { return usageErr(orig(cmd, args)) }
}

// clientStatus matches the "402 Payment Required: ..." errors the remote
// client returns for non-2xx responses.
var clientStatus = regexp.MustCompile(`^(\d{3}) `)

// classify returns the exit code and stable machine code for err.
func classify(err error) (code int, name string) {
	var ee *exitErr
	if errors.As(err, &ee) {
		return ee.code, ee.name
	}
	if errors.Is(err, context.Canceled) {
		return exitInterrupted, "interrupted"
	}
	switch fc := fetch.ErrorCode(err); fc {
	case "":
	case fetch.CodeBlockedByPolicy:
		return exitBlocked, fc
	case fetch.CodePaymentRequired, fetch.CodeRateLimited:
		return exitPayment, fc
	case fetch.CodeInvalidURL:
		return exitUsage, fc
	case fetch.CodeUnsupportedType:
		return exitGeneric, fc
	default: // http_status, upstream, render_failed, engine_missing, body_too_large
		return exitNetwork, fc
	}
	if m := clientStatus.FindStringSubmatch(err.Error()); m != nil {
		st, _ := strconv.Atoi(m[1])
		switch {
		case st == 403:
			return exitBlocked, "forbidden"
		case st == 401 || st == 402 || st == 429:
			return exitPayment, map[int]string{401: "unauthorized", 402: "payment_required", 429: "rate_limited"}[st]
		case st >= 500:
			return exitNetwork, "server_error"
		}
	}
	var ne net.Error
	if errors.As(err, &ne) || errors.Is(err, context.DeadlineExceeded) {
		return exitNetwork, "network"
	}
	return exitGeneric, "error"
}

// errorEnvelope is the JSON error shape written to stderr under -f json.
type errorEnvelope struct {
	Error    string `json:"error"`
	Code     string `json:"code"`
	ExitCode int    `json:"exit_code"`
	Payment  any    `json:"payment,omitempty"`
}

// writeError reports err on w — `Error: msg` for people, the envelope for
// machines — and returns the exit code.
func writeError(w io.Writer, jsonMode bool, err error) int {
	code, name := classify(err)
	if !jsonMode {
		fmt.Fprintf(w, "Error: %v\n", err)
		return code
	}
	env := errorEnvelope{Error: err.Error(), Code: name, ExitCode: code}
	if p := fetch.PaymentOf(err); p != nil {
		env.Payment = p
	}
	_ = json.NewEncoder(w).Encode(env)
	return code
}

// wantsJSON reports whether -f json was requested — checked on raw args too,
// because a flag-parse failure happens before the flag value is bound.
func wantsJSON(args []string) bool {
	if format == "json" {
		return true
	}
	for i, a := range args {
		switch {
		case a == "-f" || a == "--format":
			if i+1 < len(args) && args[i+1] == "json" {
				return true
			}
		case a == "-fjson" || a == "--format=json" || a == "-f=json":
			return true
		}
	}
	return false
}

// normalizeFormat canonicalises --format; md/markdown stay accepted as
// aliases of text for pre-1.0 scripts.
func normalizeFormat(f string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(f)) {
	case "", "text", "md", "markdown":
		return "text", nil
	case "json":
		return "json", nil
	}
	return "", usageErrf("unknown --format %q (want text|json)", f)
}
