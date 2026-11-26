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
	parts, err := splitCommandArgs(t.Command)
	if err != nil || len(parts) == 0 {
		if err != nil {
			return nil, fmt.Errorf("%w: invalid stdio command %q: %v", ErrOffline, t.Command, err)
		}
		return nil, fmt.Errorf("%w: empty stdio command", ErrOffline)
	}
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

func (c *stdioConn) Read(p []byte) (int, error)         { return c.r.Read(p) }
func (c *stdioConn) Write(p []byte) (int, error)        { return c.w.Write(p) }
func (c *stdioConn) SetReadDeadline(t time.Time) error  { return c.r.SetReadDeadline(t) }
func (c *stdioConn) SetWriteDeadline(t time.Time) error { return c.w.SetWriteDeadline(t) }
func (c *stdioConn) SetDeadline(t time.Time) error {
	errR := c.r.SetReadDeadline(t)
	errW := c.w.SetWriteDeadline(t)
	if errR != nil {
		return errR
	}
	return errW
}
func (c *stdioConn) Close() error {
	c.closeOnce.Do(func() {
		now := time.Now()
		_ = c.w.SetWriteDeadline(now)
		_ = c.r.SetReadDeadline(now)
		_ = c.w.Close()
		_ = c.r.Close()
		killProcessGroup(c.cmd)
		if c.cmd != nil && c.cmd.Process != nil {
			_ = c.cmd.Wait()
		}
	})
	return nil
}

// splitCommandArgs tokenizes a stdio transport command line (supporting single
// quotes, double quotes, and backslash escapes) without invoking a shell.
func splitCommandArgs(cmd string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	escaped := false
	hasToken := false

	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			hasToken = true
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(ch)
			}
			hasToken = true
			continue
		}
		if inDouble {
			switch ch {
			case '"':
				inDouble = false
			case '\\':
				if i+1 < len(cmd) && (cmd[i+1] == '"' || cmd[i+1] == '\\' || cmd[i+1] == '$' || cmd[i+1] == '`') {
					escaped = true
				} else {
					cur.WriteByte(ch)
				}
			default:
				cur.WriteByte(ch)
			}
			hasToken = true
			continue
		}
		switch ch {
		case ' ', '\t', '\r', '\n':
			if hasToken {
				args = append(args, cur.String())
				cur.Reset()
				hasToken = false
			}
		case '\'':
			inSingle = true
			hasToken = true
		case '"':
			inDouble = true
			hasToken = true
		case '\\':
			escaped = true
			hasToken = true
		default:
			cur.WriteByte(ch)
			hasToken = true
		}
	}
	if escaped || inSingle || inDouble {
		return nil, fmt.Errorf("unterminated quote or escape")
	}
	if hasToken {
		args = append(args, cur.String())
	}
	return args, nil
}
