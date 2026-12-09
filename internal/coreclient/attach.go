package coreclient

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

const (
	frameHeaderSize           = 9
	attachEventBufferSize     = 64
	attachInputChunkSize      = 32 << 10
	defaultAttachWriteTimeout = 5 * time.Second
	attachCloseWriteTimeout   = 500 * time.Millisecond
)

type writeDeadliner interface {
	SetWriteDeadline(time.Time) error
}

type connDeadliner interface {
	SetDeadline(time.Time) error
}

// AttachEventKind identifies one ordered item emitted by an AttachStream.
type AttachEventKind uint8

const (
	AttachEventData AttachEventKind = iota + 1
	AttachEventResize
	AttachEventClose
)

// AttachEvent is one ordered stream item delivered to an AttachStream consumer.
// RESIZE frames arrive in stream order ahead of replacement paints and never
// consume DATA flow-control credit.
type AttachEvent struct {
	Kind        AttachEventKind
	Data        []byte
	Cols        uint16
	Rows        uint16
	CloseReason *AttachCloseReason
	Err         error
}

// AttachStream manages one framed `terminal.attach` stream to herdr-core.
// It enforces Core 0.1.21's observe-only boundary, automatic_input negotiation,
// and byte-credit flow control.
type AttachStream struct {
	rc                  *rpcConn
	channel             uint32
	terminal            Terminal
	observe             bool
	resizeNotifications bool
	automaticInput      bool

	writeMu      sync.Mutex
	writeTimeout time.Duration
	events       chan AttachEvent
	stopCh       chan struct{}
	done         chan struct{}
	closeOnce    sync.Once
	closed       atomic.Bool
	userClosed   atomic.Bool
}

// Channel returns the Core framed stream channel number.
func (s *AttachStream) Channel() uint32 { return s.channel }

// Terminal returns the initial terminal metadata returned by `terminal.attach`.
func (s *AttachStream) Terminal() Terminal { return s.terminal }

// Observe reports whether this stream was opened in read-only observer mode.
func (s *AttachStream) Observe() bool { return s.observe }

// ResizeNotifications reports whether the entire Core path confirmed core→viewer
// RESIZE frames before replacement paints.
func (s *AttachStream) ResizeNotifications() bool { return s.resizeNotifications }

// AutomaticInput reports whether BOTH hello.features and terminal.attach
// confirmed support for AUTOMATIC_INPUT (frame kind 6).
func (s *AttachStream) AutomaticInput() bool { return s.automaticInput }

// Events returns the ordered channel of VT data, resize, and close events.
// The channel closes after the terminal/stream closes.
func (s *AttachStream) Events() <-chan AttachEvent { return s.events }

// Done is closed once the attach stream's reader loop has fully exited.
func (s *AttachStream) Done() <-chan struct{} { return s.done }

// SendInput writes human input bytes as DATA (kind 0) on the attach channel.
// Observe-only streams fail closed with ErrObserveOnly.
func (s *AttachStream) SendInput(data []byte) error {
	if s.observe {
		return ErrObserveOnly
	}
	if len(data) == 0 {
		return nil
	}
	return s.writeDataChunks(FrameData, data)
}

// SendAutomaticInput writes terminal-generated query reply bytes.
// Per Core 0.1.21 spec: sends AUTOMATIC_INPUT (kind 6) ONLY when BOTH hello
// and terminal.attach confirmed automatic_input support; otherwise falls back
// to DATA (kind 0) so older cores never drop unknown frame kinds.
func (s *AttachStream) SendAutomaticInput(data []byte) error {
	if s.observe {
		return ErrObserveOnly
	}
	if len(data) == 0 {
		return nil
	}
	kind := FrameData
	if s.automaticInput {
		kind = FrameAutomaticInput
	}
	return s.writeDataChunks(kind, data)
}

func (s *AttachStream) writeDataChunks(kind uint8, data []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.writeLocked("terminal.attach.input", func() (int, error) {
		total := 0
		rem := data
		for len(rem) > 0 {
			n := len(rem)
			if n > attachInputChunkSize {
				n = attachInputChunkSize
			}
			w, err := writeFrameCount(s.rc.rw, s.channel, kind, rem[:n])
			total += w
			if err != nil {
				return total, err
			}
			rem = rem[n:]
		}
		return total, nil
	})
}

// Resize sends a viewer→core RESIZE frame (kind 3: cols u16 LE, rows u16 LE).
// Observe-only streams fail closed with ErrObserveOnly.
func (s *AttachStream) Resize(cols, rows uint16) error {
	if s.observe {
		return ErrObserveOnly
	}
	if cols == 0 || rows == 0 {
		return fmt.Errorf("invalid terminal size %dx%d", cols, rows)
	}
	var payload [4]byte
	binary.LittleEndian.PutUint16(payload[0:2], cols)
	binary.LittleEndian.PutUint16(payload[2:4], rows)
	return s.writeControlFrame(FrameResize, payload[:])
}

// Focus sends a viewer→core FOCUS frame (kind 4: 1 gained, 0 lost).
// Observe-only streams fail closed with ErrObserveOnly.
func (s *AttachStream) Focus(focused bool) error {
	if s.observe {
		return ErrObserveOnly
	}
	var b [1]byte
	if focused {
		b[0] = 1
	}
	return s.writeControlFrame(FrameFocus, b[:])
}

// SendFacts sends viewer display metrics/colors via FACTS (kind 5).
func (s *AttachStream) SendFacts(d Display) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return s.writeControlFrame(FrameFacts, raw)
}

// AckCredit returns flow-control credit (kind 1: u32 LE bytes consumed) to Core.
// Call this after consuming/forwarding DATA payloads; never count RESIZE frames.
func (s *AttachStream) AckCredit(n uint32) error {
	if n == 0 {
		return nil
	}
	var payload [4]byte
	binary.LittleEndian.PutUint32(payload[:], n)
	return s.writeControlFrame(FrameCredit, payload[:])
}

func (s *AttachStream) writeControlFrame(kind uint8, payload []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.writeLocked("terminal.attach.control", func() (int, error) {
		return writeFrameCount(s.rc.rw, s.channel, kind, payload)
	})
}

func (s *AttachStream) writeLocked(op string, fn func() (int, error)) error {
	if s.closed.Load() {
		return io.ErrClosedPipe
	}
	timeout := s.writeTimeout
	if timeout <= 0 {
		timeout = defaultAttachWriteTimeout
	}
	deadline := time.Now().Add(timeout)

	wd, hasWD := s.rc.rw.(writeDeadliner)
	deadlineApplied := false
	if hasWD && wd.SetWriteDeadline(deadline) == nil {
		deadlineApplied = true
	}

	// Re-check after arming the deadline so a concurrent Close() cannot have its
	// past deadline overwritten before closing the transport.
	if s.closed.Load() {
		if deadlineApplied {
			_ = wd.SetWriteDeadline(time.Now())
		}
		return io.ErrClosedPipe
	}

	var fallbackTimedOut atomic.Bool
	var timer *time.Timer
	if !deadlineApplied {
		timer = time.AfterFunc(timeout, func() {
			fallbackTimedOut.Store(true)
			s.abort()
		})
	}

	written, err := fn()

	if timer != nil {
		timer.Stop()
	}
	if deadlineApplied && !s.closed.Load() {
		_ = wd.SetWriteDeadline(time.Time{})
	}
	if err == nil {
		return nil
	}

	timedOut := fallbackTimedOut.Load() || isTimeoutErr(err)
	s.abort()
	if written == 0 && s.userClosed.Load() {
		return io.ErrClosedPipe
	}
	if timedOut {
		return &UncertainOutcomeError{
			Op:     op,
			Detail: "attach stream write timed out; stream closed",
			Cause:  err,
		}
	}
	if written > 0 {
		return &UncertainOutcomeError{
			Op:     op,
			Detail: "attach stream write failed mid-frame; stream closed",
			Cause:  err,
		}
	}
	return err
}

func (s *AttachStream) abort() {
	s.closed.Store(true)
	if wd, ok := s.rc.rw.(writeDeadliner); ok {
		_ = wd.SetWriteDeadline(time.Now())
	}
	_ = s.rc.Close()
}

// Close detaches by attempting a bounded CLOSE frame (kind 2) when no write is
// in progress, or interrupting any blocked in-flight write immediately, then
// closing the underlying connection. Safe to call multiple times.
func (s *AttachStream) Close() error {
	s.closeOnce.Do(func() {
		s.userClosed.Store(true)
		s.closed.Store(true)
		close(s.stopCh)

		if s.writeMu.TryLock() {
			closeTimeout := attachCloseWriteTimeout
			if s.writeTimeout > 0 && s.writeTimeout < closeTimeout {
				closeTimeout = s.writeTimeout
			}
			wd, hasWD := s.rc.rw.(writeDeadliner)
			deadlineApplied := false
			if hasWD && wd.SetWriteDeadline(time.Now().Add(closeTimeout)) == nil {
				deadlineApplied = true
			}
			var timer *time.Timer
			if !deadlineApplied {
				timer = time.AfterFunc(closeTimeout, func() {
					_ = s.rc.Close()
				})
			}
			_ = writeFrame(s.rc.rw, s.channel, FrameClose, nil)
			if timer != nil {
				timer.Stop()
			}
			s.writeMu.Unlock()
		} else if wd, ok := s.rc.rw.(writeDeadliner); ok {
			_ = wd.SetWriteDeadline(time.Now())
		}
		_ = s.rc.Close()
	})
	<-s.done
	return nil
}

// Attach opens a dedicated framed connection to Core, performs `hello` with
// `framed: true`, calls `terminal.attach` on channel 0, and returns a live
// AttachStream. The caller owns closing the returned stream.
func (c *Client) Attach(ctx context.Context, params AttachParams) (*AttachStream, error) {
	if params.Terminal == "" {
		return nil, fmt.Errorf("terminal address is required")
	}
	if params.Cols == 0 {
		params.Cols = 80
	}
	if params.Rows == 0 {
		params.Rows = 24
	}
	// Only observers opt into core→observer resize_notifications.
	if !params.Observe {
		params.ResizeNotifications = false
	}

	// Dial with background-style lifetime on the transport itself (same lesson
	// as Instance.runOnce for StdioTransport: cancelling a handshake timeout must
	// not kill a live stream after Attach returns). Guard the handshake window
	// explicitly with a watcher that closes rc ONLY if setup fails or ctx cancels
	// before Attach returns.
	rc, err := c.dialRPC(ctx)
	if err != nil {
		return nil, err
	}

	setupTimeout := c.ReadTimeout
	if setupTimeout <= 0 {
		setupTimeout = defaultReadTimeout
	}
	setupCtx, cancelSetup := context.WithTimeout(ctx, setupTimeout)
	defer cancelSetup()

	var hello HelloResult
	helloParams := map[string]any{
		"generation": SupportedGeneration,
		"framed":     true,
		"features":   []string{"resize_notifications", "automatic_input"},
	}
	if err := rc.call(setupCtx, "hello", helloParams, &hello); err != nil {
		_ = rc.Close()
		return nil, classifyHelloError(err)
	}
	if _, err := ValidateHello(hello); err != nil {
		_ = rc.Close()
		return nil, err
	}
	if !hello.Framed || !hello.HasMethod("terminal.attach") {
		_ = rc.Close()
		return nil, fmt.Errorf("%w: core does not support framed terminal.attach", ErrIncompatible)
	}

	// Connection is now in framed mode on both sides. Send `terminal.attach`
	// JSON-RPC request on channel 0 as DATA and await its channel 0 reply.
	reqID := rc.seq.Add(1)
	reqPayload, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      reqID,
		Method:  "terminal.attach",
		Params:  params,
	})
	if err != nil {
		_ = rc.Close()
		return nil, fmt.Errorf("marshal terminal.attach: %w", err)
	}

	if dlr, ok := rc.rw.(connDeadliner); ok {
		if dl, has := setupCtx.Deadline(); has {
			_ = dlr.SetDeadline(dl)
		}
	}
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-setupCtx.Done():
			_ = rc.Close()
		case <-stopWatch:
		}
	}()

	writeErr := writeFrame(rc.rw, 0, FrameData, reqPayload)
	var attachRes AttachResult
	var replyErr error
	var buffered []rawFrame
	bufferedBytes := 0
	if writeErr == nil {
		for {
			f, rerr := readFrame(rc.r)
			if rerr != nil {
				if setupCtx.Err() != nil {
					replyErr = setupCtx.Err()
				} else {
					replyErr = fmt.Errorf("read terminal.attach reply: %w", rerr)
				}
				break
			}
			if f.channel == 0 && f.kind == FrameClose {
				replyErr = errors.New("core closed terminal.attach before replying")
				break
			}
			if f.channel != 0 || f.kind != FrameData {
				// Preserve any early stream frame defensively (spec guarantees
				// reply precedes stream frames, but buffering prevents data loss)
				// — bounded so a hostile peer cannot stall setup with floods.
				if len(buffered) >= 16 || len(f.payload) > MaxFramePayload-bufferedBytes {
					replyErr = errors.New("too many early terminal.attach frames")
					break
				}
				buffered = append(buffered, f)
				bufferedBytes += len(f.payload)
				continue
			}
			var resp rpcResponse
			if uerr := json.Unmarshal(f.payload, &resp); uerr != nil {
				replyErr = fmt.Errorf("decode terminal.attach reply: %w", uerr)
				break
			}
			if resp.ID == nil && resp.Error != nil {
				replyErr = resp.Error
				break
			}
			if resp.ID == nil || *resp.ID != reqID {
				continue
			}
			if resp.Error != nil {
				replyErr = resp.Error
				break
			}
			if uerr := json.Unmarshal(resp.Result, &attachRes); uerr != nil {
				replyErr = fmt.Errorf("decode terminal.attach result: %w", uerr)
			}
			break
		}
	}

	close(stopWatch)
	<-watchDone
	if err := setupCtx.Err(); err != nil {
		_ = rc.Close()
		return nil, err
	}
	if dlr, ok := rc.rw.(connDeadliner); ok {
		_ = dlr.SetDeadline(time.Time{})
	}
	if writeErr != nil {
		_ = rc.Close()
		return nil, fmt.Errorf("write terminal.attach: %w", writeErr)
	}
	if replyErr != nil {
		_ = rc.Close()
		return nil, replyErr
	}
	if attachRes.Channel == 0 {
		_ = rc.Close()
		return nil, fmt.Errorf("core returned invalid attach channel 0")
	}

	writeTimeout := defaultAttachWriteTimeout
	if c.WriteTimeout > 0 && c.WriteTimeout < writeTimeout {
		writeTimeout = c.WriteTimeout
	}

	// Core 0.1.21 requires BOTH hello.features and terminal.attach result to
	// confirm automatic_input before sending kind 6, and resize_notifications
	// before relying on core→observer RESIZE frames.
	stream := &AttachStream{
		rc:                  rc,
		channel:             attachRes.Channel,
		terminal:            attachRes.Terminal,
		observe:             params.Observe,
		resizeNotifications: params.Observe && hello.HasFeature("resize_notifications") && attachRes.ResizeNotifications,
		automaticInput:      hello.HasFeature("automatic_input") && attachRes.AutomaticInput,
		writeTimeout:        writeTimeout,
		events:              make(chan AttachEvent, attachEventBufferSize),
		stopCh:              make(chan struct{}),
		done:                make(chan struct{}),
	}

	go stream.readLoop(buffered)
	return stream, nil
}

type rawFrame struct {
	channel uint32
	kind    uint8
	payload []byte
}

func (s *AttachStream) readLoop(initial []rawFrame) {
	defer close(s.done)
	defer close(s.events)
	defer func() { _ = s.rc.Close() }()

	emit := func(ev AttachEvent) bool {
		select {
		case s.events <- ev:
			return true
		case <-s.stopCh:
			return false
		}
	}

	handle := func(f rawFrame) (stop bool) {
		if f.channel != s.channel {
			return false
		}
		switch f.kind {
		case FrameData:
			if len(f.payload) == 0 {
				return false
			}
			return !emit(AttachEvent{Kind: AttachEventData, Data: f.payload})
		case FrameResize:
			if len(f.payload) < 4 {
				return false
			}
			cols := binary.LittleEndian.Uint16(f.payload[0:2])
			rows := binary.LittleEndian.Uint16(f.payload[2:4])
			return !emit(AttachEvent{Kind: AttachEventResize, Cols: cols, Rows: rows})
		case FrameClose:
			reason := parseAttachCloseReason(f.payload)
			emit(AttachEvent{Kind: AttachEventClose, CloseReason: &reason})
			return true
		default:
			return false
		}
	}

	for _, f := range initial {
		if handle(f) {
			return
		}
	}

	for {
		f, err := readFrame(s.rc.r)
		if err != nil {
			if s.userClosed.Load() {
				return
			}
			reason := AttachCloseReason{Reason: "disconnected"}
			emit(AttachEvent{Kind: AttachEventClose, CloseReason: &reason, Err: err})
			return
		}
		if handle(f) {
			return
		}
	}
}

func parseAttachCloseReason(payload []byte) AttachCloseReason {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return AttachCloseReason{Reason: "detached"}
	}
	var r AttachCloseReason
	if json.Unmarshal(trimmed, &r) == nil && (r.Reason != "" || r.ExitCode != nil || r.Signal != nil) {
		return r
	}
	return AttachCloseReason{Reason: string(trimmed)}
}

func writeFrame(w io.Writer, channel uint32, kind uint8, payload []byte) error {
	_, err := writeFrameCount(w, channel, kind, payload)
	return err
}

func writeFrameCount(w io.Writer, channel uint32, kind uint8, payload []byte) (int, error) {
	if len(payload) > MaxFramePayload {
		return 0, fmt.Errorf("frame payload %d exceeds limit %d", len(payload), MaxFramePayload)
	}
	var hdr [frameHeaderSize]byte
	binary.LittleEndian.PutUint32(hdr[0:4], channel)
	hdr[4] = kind
	binary.LittleEndian.PutUint32(hdr[5:9], uint32(len(payload)))
	n1, err := w.Write(hdr[:])
	if err != nil {
		return n1, err
	}
	if n1 != len(hdr) {
		return n1, io.ErrShortWrite
	}
	if len(payload) > 0 {
		n2, err := w.Write(payload)
		if err != nil {
			return n1 + n2, err
		}
		if n2 != len(payload) {
			return n1 + n2, io.ErrShortWrite
		}
		return n1 + n2, nil
	}
	return n1, nil
}

func readFrame(r io.Reader) (rawFrame, error) {
	var hdr [frameHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return rawFrame{}, err
	}
	ch := binary.LittleEndian.Uint32(hdr[0:4])
	kind := hdr[4]
	length := binary.LittleEndian.Uint32(hdr[5:9])
	if length > MaxFramePayload {
		return rawFrame{}, fmt.Errorf("core frame payload %d exceeds maximum %d", length, MaxFramePayload)
	}
	var payload []byte
	if length > 0 {
		payload = make([]byte, length)
		if _, err := io.ReadFull(r, payload); err != nil {
			return rawFrame{}, err
		}
	}
	return rawFrame{channel: ch, kind: kind, payload: payload}, nil
}
