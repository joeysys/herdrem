package coreclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	defaultReadTimeout  = 10 * time.Second
	defaultWriteTimeout = 15 * time.Second
	maxRPCLineBytes     = 8 << 20 // 8 MiB
)

// Client performs JSON-RPC 2.0 calls against one herdr-core instance.
type Client struct {
	transport    Transport
	reqSeq       atomic.Uint64
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
}

// NewClient constructs a Core OpenRPC client over transport.
func NewClient(transport Transport) *Client {
	return &Client{
		transport:    transport,
		ReadTimeout:  defaultReadTimeout,
		WriteTimeout: defaultWriteTimeout,
	}
}

// Transport returns the underlying transport.
func (c *Client) Transport() Transport { return c.transport }

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      uint64 `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *uint64         `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// rpcConn wraps one dialed JSON-RPC line stream.
type rpcConn struct {
	rw        io.ReadWriteCloser
	r         *bufio.Reader
	seq       *atomic.Uint64
	closeOnce sync.Once
	closeErr  error
}

func (c *Client) dialRPC(ctx context.Context) (*rpcConn, error) {
	rw, err := c.transport.Dial(ctx)
	if err != nil {
		return nil, err
	}
	return &rpcConn{
		rw:  rw,
		r:   bufio.NewReaderSize(rw, 64<<10),
		seq: &c.reqSeq,
	}, nil
}

func (rc *rpcConn) Close() error {
	if rc == nil || rc.rw == nil {
		return nil
	}
	rc.closeOnce.Do(func() {
		rc.closeErr = rc.rw.Close()
	})
	return rc.closeErr
}

func (rc *rpcConn) call(ctx context.Context, method string, params any, out any) error {
	id := rc.seq.Add(1)
	if params == nil {
		params = map[string]any{}
	}
	payload, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return fmt.Errorf("marshal %s: %w", method, err)
	}
	payload = append(payload, '\n')

	// Apply context deadline to underlying connection/pipe when available.
	if dlr, ok := rc.rw.(interface{ SetDeadline(time.Time) error }); ok {
		if dl, has := ctx.Deadline(); has {
			_ = dlr.SetDeadline(dl)
			defer func() { _ = dlr.SetDeadline(time.Time{}) }()
		}
	}

	// Also abort blocking reads/writes if ctx is cancelled without a deadline.
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			_ = rc.Close()
		case <-stopWatch:
		}
	}()
	stopWatching := sync.OnceFunc(func() {
		close(stopWatch)
		<-watchDone
	})
	defer stopWatching()

	if _, err := rc.rw.Write(payload); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("write %s: %w", method, err)
	}

	for {
		line, err := readLineLimited(rc.r, maxRPCLineBytes)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("read %s: %w", method, err)
		}
		var resp rpcResponse
		if err := json.Unmarshal(line, &resp); err != nil {
			return fmt.Errorf("decode %s response: %w", method, err)
		}
		// An uncorrelated error response (null ID) is a protocol-level failure,
		// not an unsolicited notification to skip.
		if resp.ID == nil && resp.Error != nil {
			stopWatching()
			return resp.Error
		}
		// Skip unsolicited notifications while waiting for our reply.
		if resp.ID == nil || *resp.ID != id {
			continue
		}
		stopWatching()
		if err := ctx.Err(); err != nil {
			return err
		}
		if resp.Error != nil {
			return resp.Error
		}
		if out != nil && len(resp.Result) > 0 {
			if err := json.Unmarshal(resp.Result, out); err != nil {
				return fmt.Errorf("decode %s result: %w", method, err)
			}
		}
		return nil
	}
}

func readLineLimited(r *bufio.Reader, limit int) ([]byte, error) {
	var buf []byte
	for {
		frag, isPrefix, err := r.ReadLine()
		if err != nil {
			return nil, err
		}
		if len(buf)+len(frag) > limit {
			return nil, fmt.Errorf("rpc line exceeds %d bytes", limit)
		}
		buf = append(buf, frag...)
		if !isPrefix {
			return buf, nil
		}
	}
}

// ValidateHello checks protocol generation and required methods against a
// HelloResult. Capability-driven: does not hardcode Core versions.
func ValidateHello(hello HelloResult) ([]string, error) {
	if hello.Generation != SupportedGeneration {
		return nil, fmt.Errorf("%w: protocol generation %d (want %d)", ErrIncompatible, hello.Generation, SupportedGeneration)
	}
	missing := hello.MissingRequiredMethods()
	if len(missing) > 0 {
		return missing, fmt.Errorf("%w: missing required methods: %v", ErrIncompatible, missing)
	}
	return nil, nil
}

// classifyHelloError maps a failed `hello` RPC to the typed startup errors:
// an unsupported-generation RPC error means the peer speaks an incompatible
// protocol, while transport-level failures (closed pipe/socket, EOF) mean the
// instance is offline — a real RPC error of any other kind is returned as-is.
func classifyHelloError(err error) error {
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) {
		if rpcErr.Kind() == "unsupported_generation" {
			return fmt.Errorf("%w: %w", ErrIncompatible, rpcErr)
		}
		return err
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("%w: %w", ErrOffline, err)
	}
	return err
}

// Handshake opens a connection, executes `hello`, and verifies generation and
// required methods. The returned rpcConn stays open for the caller to use or close.
func (c *Client) handshakeConn(ctx context.Context) (*rpcConn, HelloResult, error) {
	rc, err := c.dialRPC(ctx)
	if err != nil {
		return nil, HelloResult{}, err
	}
	var hello HelloResult
	err = rc.call(ctx, "hello", map[string]any{"generation": SupportedGeneration}, &hello)
	if err != nil {
		_ = rc.Close()
		return nil, HelloResult{}, classifyHelloError(err)
	}
	if _, err := ValidateHello(hello); err != nil {
		_ = rc.Close()
		return nil, hello, err
	}
	return rc, hello, nil
}

// Probe performs a read-only handshake and `server.status` check for diagnostics
// (`herdrem doctor`) and startup verification.
func (c *Client) Probe(ctx context.Context, instanceID string) ProbeResult {
	res := ProbeResult{
		InstanceID: instanceID,
		Address:    c.transport.Address(),
	}
	tctx, cancel := c.withReadTimeout(ctx)
	defer cancel()

	rc, err := c.dialRPC(tctx)
	if err != nil {
		res.Health = SourceOffline
		res.Detail = err.Error()
		res.Err = err
		return res
	}
	defer rc.Close()

	var hello HelloResult
	if err := rc.call(tctx, "hello", map[string]any{"generation": SupportedGeneration}, &hello); err != nil {
		err = classifyHelloError(err)
		if errors.Is(err, ErrIncompatible) {
			var rpcErr *RPCError
			msg := err.Error()
			if errors.As(err, &rpcErr) {
				msg = rpcErr.Message
			}
			res.Health = SourceIncompatible
			res.Detail = fmt.Sprintf("unsupported protocol generation (%s)", msg)
			res.Err = err
			return res
		}
		res.Health = SourceOffline
		res.Detail = err.Error()
		res.Err = err
		return res
	}
	res.Hello = &hello

	missing, compatErr := ValidateHello(hello)
	if compatErr != nil {
		res.Health = SourceIncompatible
		res.MissingMethods = missing
		res.Detail = compatErr.Error()
		res.Err = compatErr
		return res
	}

	var st StatusResult
	if hello.HasMethod("server.status") {
		if err := rc.call(tctx, "server.status", nil, &st); err == nil {
			res.ServerStatus = &st
		}
	}

	res.Health = SourceReady
	if res.ServerStatus != nil {
		res.Detail = fmt.Sprintf("version %s, generation %d, core %s (%d live)", hello.Version, hello.Generation, hello.Core.Name, res.ServerStatus.Live)
	} else {
		res.Detail = fmt.Sprintf("version %s, generation %d, core %s", hello.Version, hello.Generation, hello.Core.Name)
	}
	return res
}

func (c *Client) withReadTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	d := c.ReadTimeout
	if d <= 0 {
		d = defaultReadTimeout
	}
	return context.WithTimeout(ctx, d)
}

func (c *Client) withWriteTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	d := c.WriteTimeout
	if d <= 0 {
		d = defaultWriteTimeout
	}
	return context.WithTimeout(ctx, d)
}

// callOnce runs one RPC method on a freshly handshaked connection.
func (c *Client) callOnce(ctx context.Context, method string, params any, out any) error {
	rc, _, err := c.handshakeConn(ctx)
	if err != nil {
		return err
	}
	defer rc.Close()
	return rc.call(ctx, method, params, out)
}

// ServerStatus fetches `server.status`.
func (c *Client) ServerStatus(ctx context.Context) (StatusResult, error) {
	tctx, cancel := c.withReadTimeout(ctx)
	defer cancel()
	var res StatusResult
	err := c.callOnce(tctx, "server.status", nil, &res)
	return res, err
}

// ListTerminals fetches `terminal.list`.
func (c *Client) ListTerminals(ctx context.Context, all bool) (ListResult, error) {
	tctx, cancel := c.withReadTimeout(ctx)
	defer cancel()
	var res ListResult
	err := c.callOnce(tctx, "terminal.list", map[string]any{"all": all}, &res)
	return res, err
}

// GetTerminal fetches `terminal.get`.
func (c *Client) GetTerminal(ctx context.Context, terminal string) (Terminal, error) {
	tctx, cancel := c.withReadTimeout(ctx)
	defer cancel()
	var res Terminal
	err := c.callOnce(tctx, "terminal.get", map[string]any{"terminal": terminal}, &res)
	return res, err
}

// ReadTerminal fetches `terminal.read`.
func (c *Client) ReadTerminal(ctx context.Context, terminal string, lines int) (ReadResult, error) {
	tctx, cancel := c.withReadTimeout(ctx)
	defer cancel()
	params := map[string]any{"terminal": terminal}
	if lines > 0 {
		params["lines"] = lines
	}
	var res ReadResult
	err := c.callOnce(tctx, "terminal.read", params, &res)
	return res, err
}

// GetDoc reads a shared Core JSON document (`doc.get`) without modifying it.
func (c *Client) GetDoc(ctx context.Context, name, on string) (DocGetResult, error) {
	tctx, cancel := c.withReadTimeout(ctx)
	defer cancel()
	params := map[string]any{"name": name}
	if on != "" {
		params["on"] = on
	}
	var res DocGetResult
	err := c.callOnce(tctx, "doc.get", params, &res)
	return res, err
}

// SetDoc writes a Core JSON document (`doc.set`) using optimistic concurrency
// (`version` from the preceding `doc.get`, or 0 when never written).
func (c *Client) SetDoc(ctx context.Context, name, on string, value any, version uint64) (DocSetResult, error) {
	tctx, cancel := c.withWriteTimeout(ctx)
	defer cancel()
	params := map[string]any{
		"name":    name,
		"value":   value,
		"version": version,
	}
	if on != "" {
		params["on"] = on
	}
	var res DocSetResult
	err := c.callOnce(tctx, "doc.set", params, &res)
	return res, err
}

// SetTerminalLabels sets or clears labels on a Core terminal (`terminal.label`).
// Passing an empty value for a key removes that label.
func (c *Client) SetTerminalLabels(ctx context.Context, terminal string, labels map[string]string) (Terminal, error) {
	tctx, cancel := c.withWriteTimeout(ctx)
	defer cancel()
	var res Terminal
	err := c.callOnce(tctx, "terminal.label", map[string]any{
		"terminal": terminal,
		"labels":   labels,
	}, &res)
	return res, err
}

// RunTerminal starts a new Core terminal (`terminal.run`).
// On timeout it does NOT retry and NEVER treats a matching historical or
// other-machine terminal name as confirmation of this call; instead it gathers
// diagnostic context and returns *UncertainOutcomeError.
func (c *Client) RunTerminal(ctx context.Context, params RunParams) (Terminal, error) {
	tctx, cancel := c.withWriteTimeout(ctx)
	defer cancel()
	var res Terminal
	err := c.callOnce(tctx, "terminal.run", params, &res)
	if err == nil {
		return res, nil
	}
	if !isTimeoutErr(err) {
		return Terminal{}, err
	}
	// Never blindly retry terminal.run and never attribute an existing name match
	// (which could belong to a finished terminal or another machine) to this call.
	reconcileCtx, rcancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer rcancel()
	observed := ""
	if list, lerr := c.ListTerminals(reconcileCtx, true); lerr == nil {
		observed = fmt.Sprintf("%d terminal(s) currently known", len(list.Terminals))
	}
	return Terminal{}, &UncertainOutcomeError{
		Op:       "terminal.run",
		Detail:   "request timed out; not retried to avoid duplicate spawn",
		Observed: observed,
		Cause:    err,
	}
}

// SendText delivers text + submit once via `terminal.send`.
// On timeout it does NOT retry and NEVER treats an unattributed turn increment
// (which could be caused by another client or desktop App) as delivery confirmation.
func (c *Client) SendText(ctx context.Context, params SendParams) (SendResult, error) {
	tctx, cancel := c.withWriteTimeout(ctx)
	defer cancel()
	var res SendResult
	err := c.callOnce(tctx, "terminal.send", params, &res)
	if err == nil {
		return res, nil
	}
	if !isTimeoutErr(err) {
		return SendResult{}, err
	}
	// Never blindly retry terminal.send; inspect terminal.get strictly for
	// operator visibility while reporting uncertain outcome.
	reconcileCtx, rcancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer rcancel()
	observed := ""
	if term, gerr := c.GetTerminal(reconcileCtx, params.Terminal); gerr == nil {
		st := DeriveAgentState(term)
		observed = fmt.Sprintf("state=%s agent=%s turn=%d", term.State, st, term.Turn)
	}
	return SendResult{}, &UncertainOutcomeError{
		Op:       "terminal.send",
		Detail:   "request timed out; not retried to avoid duplicate input",
		Observed: observed,
		Cause:    err,
	}
}

// SendKeys presses named keys via `terminal.keys`. Never auto-retries on
// timeout: a second submission could double-press the same keys.
func (c *Client) SendKeys(ctx context.Context, params KeysParams) (KeysResult, error) {
	tctx, cancel := c.withWriteTimeout(ctx)
	defer cancel()
	var res KeysResult
	err := c.callOnce(tctx, "terminal.keys", params, &res)
	if isTimeoutErr(err) {
		return KeysResult{}, &UncertainOutcomeError{
			Op:     "terminal.keys",
			Detail: "request timed out; not retried to avoid duplicate input",
			Cause:  err,
		}
	}
	return res, err
}

// RemoveTerminal deletes a finished (exited) terminal via `terminal.rm`.
func (c *Client) RemoveTerminal(ctx context.Context, terminal string) (RemoveResult, error) {
	tctx, cancel := c.withWriteTimeout(ctx)
	defer cancel()
	var res RemoveResult
	err := c.callOnce(tctx, "terminal.rm", map[string]any{"terminal": terminal}, &res)
	if isTimeoutErr(err) {
		return RemoveResult{}, &UncertainOutcomeError{
			Op:     "terminal.rm",
			Detail: "request timed out; refresh session list to check",
			Cause:  err,
		}
	}
	return res, err
}

func isTimeoutErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
