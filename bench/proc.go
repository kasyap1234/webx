package main

// proc.go — runs `webx serve` as a child process so peak RSS and CPU time are
// the server's own, read from the kernel's rusage after exit rather than
// sampled (sampling misses spikes; ru_maxrss is the true high-water mark).
// One fresh child per concurrency level keeps each level's peak independent
// and its cache cold.

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// buildWebx compiles ./cmd/webx into dir and returns the binary path.
func buildWebx(dir string) (string, error) {
	bin := filepath.Join(dir, "webx")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/webx")
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("go build ./cmd/webx (run from the repo root): %w", err)
	}
	return bin, nil
}

// serverProc is a running `webx serve` child.
type serverProc struct {
	cmd  *exec.Cmd
	base string
	done chan struct{} // closed when the child has been reaped
}

// freePort asks the kernel for an unused loopback port.
func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// startServe launches the child and blocks until /health answers.
// blockPrivate=false lets it fetch the loopback corpus server (hermetic mode);
// real-URL runs keep the SSRF guard on, exactly as production would.
func startServe(ctx context.Context, bin, workDir string, workers int, blockPrivate bool) (*serverProc, error) {
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	cmd := exec.Command(bin, "serve", "--addr", addr,
		"--jobs-db", filepath.Join(workDir, fmt.Sprintf("jobs-%d.db", port)),
		"--workers", fmt.Sprint(workers))
	cmd.Env = append(cmd.Environ(),
		"HOME="+workDir, // isolate ~/.webx (cache, index, sessions) from the user's real one
		"WEBX_INDEX_DB="+filepath.Join(workDir, fmt.Sprintf("index-%d.db", port)),
		// The default per-IP limiter (240 req/min) would 429 a single load
		// generator; this bench measures the engine, not the limiter.
		"WEBX_RATE_RPM=100000000",
	)
	if !blockPrivate {
		cmd.Env = append(cmd.Env, "WEBX_BLOCK_PRIVATE=0")
	}
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &serverProc{cmd: cmd, base: "http://" + addr, done: make(chan struct{})}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait(); close(p.done) }()

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-exited:
			return nil, fmt.Errorf("webx serve exited during startup: %v", err)
		case <-ctx.Done():
			p.kill()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
		resp, err := http.Get(p.base + "/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return p, nil
			}
		}
	}
	p.kill()
	return nil, fmt.Errorf("webx serve not ready on %s after 20s", addr)
}

func (p *serverProc) kill() {
	_ = p.cmd.Process.Kill()
	<-p.done
}

// stop asks the child to exit (SIGINT → graceful drain), escalates to kill
// after 10s, and returns its lifetime peak RSS and CPU time.
func (p *serverProc) stop() (rssBytes int64, cpu time.Duration) {
	_ = p.cmd.Process.Signal(os.Interrupt)
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
	return childUsage(p.cmd.ProcessState)
}
