package coreclient

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Transport dials a herdr-core JSON-RPC stream (local Unix socket, named pipe,
// or stdio process such as `hc connect`).
type Transport interface {
	Dial(ctx context.Context) (io.ReadWriteCloser, error)
	Address() string
	IsLocal() bool
}

// DefaultSocketPath resolves herdr-core's default local Unix socket path.
// Matches herdr-core's runtime directory convention:
//  1. $XDG_RUNTIME_DIR/herdr-core/default.sock
//  2. /run/user/<uid>/herdr-core/default.sock (if /run/user/<uid> exists)
//  3. /tmp/herdr-core-<uid>/default.sock
func DefaultSocketPath() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); xdg != "" {
		return filepath.Join(xdg, "herdr-core", "default.sock")
	}
	uid := os.Getuid()
	runUser := fmt.Sprintf("/run/user/%d", uid)
	if info, err := os.Stat(runUser); err == nil && info.IsDir() {
		return filepath.Join(runUser, "herdr-core", "default.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("herdr-core-%d", uid), "default.sock")
}

// UnixTransport dials a local Unix domain socket.
type UnixTransport struct {
	Path    string
	Timeout time.Duration
}

// NewUnixTransport creates a Unix socket transport. Empty path uses DefaultSocketPath.
func NewUnixTransport(path string) *UnixTransport {
	return &UnixTransport{
		Path:    strings.TrimSpace(path),
		Timeout: 5 * time.Second,
	}
}

func (t *UnixTransport) resolvedPath() string {
	if t.Path != "" {
		return t.Path
	}
	return DefaultSocketPath()
}

func (t *UnixTransport) Address() string { return t.resolvedPath() }
func (t *UnixTransport) IsLocal() bool   { return true }

func (t *UnixTransport) Dial(ctx context.Context) (io.ReadWriteCloser, error) {
	timeout := t.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "unix", t.resolvedPath())
	if err != nil {
		return nil, fmt.Errorf("%w: dial %s: %v", ErrOffline, t.resolvedPath(), err)
	}
	return conn, nil
}

// StdioTransport spawns a command (such as `hc connect` or `ssh host hc connect`)
// and speaks line-delimited JSON-RPC over its stdin/stdout.
type StdioTransport struct {
	Command string
	Local   bool
}

// NewStdioTransport creates a stdio-based transport.
func NewStdioTransport(command string, local bool) *StdioTransport {
	return &StdioTransport{Command: strings.TrimSpace(command), Local: local}
}

func (t *StdioTransport) Address() string { return "stdio:" + t.Command }
func (t *StdioTransport) IsLocal() bool   { return t.Local }

func (t *StdioTransport) Dial(ctx context.Context) (io.ReadWriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrOffline, err)
	}
	if t.Command == "" {
		return nil, fmt.Errorf("%w: empty stdio command", ErrOffline)
	}
	parts := strings.Fields(t.Command)
	// Use explicit OS pipes instead of cmd.StdoutPipe/StdinPipe so concurrent
	// Read/Close never races with exec.Cmd.Wait's internal pipe closing, and
	// place the child in its own process group so Close kills descendants too.
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("%w: stdin pipe: %v", ErrOffline, err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		return nil, fmt.Errorf("%w: stdout pipe: %v", ErrOffline, err)
	}

	cmd := exec.Command(parts[0], parts[1:]...)
	cmd.Stdin = inR
	cmd.Stdout = outW
	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
		return nil, fmt.Errorf("%w: start %q: %v", ErrOffline, t.Command, err)
	}
	// Parent closes child-side pipe ends immediately so EOF propagates cleanly.
	_ = inR.Close()
	_ = outW.Close()
	return &stdioConn{cmd: cmd, r: outR, w: inW}, nil
}

type stdioConn struct {
	cmd       *exec.Cmd
	r         *os.File
	w         *os.File
	closeOnce sync.Once
}

func (c *stdioConn) Read(p []byte) (int, error)  { return c.r.Read(p) }
func (c *stdioConn) Write(p []byte) (int, error) { return c.w.Write(p) }
func (c *stdioConn) Close() error {
	c.closeOnce.Do(func() {
		_ = c.w.Close()
		_ = c.r.Close()
		killProcessGroup(c.cmd)
		if c.cmd != nil && c.cmd.Process != nil {
			_ = c.cmd.Wait()
		}
	})
	return nil
}
