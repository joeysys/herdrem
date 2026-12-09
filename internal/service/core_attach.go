package service

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"herdrem/internal/coreclient"
	"herdrem/internal/herdr"
	"herdrem/internal/protocol"
)

const (
	maxCoreAttachesPerConn  = 4
	maxCoreAttachInputBytes = 256 << 10
	maxCoreAttachHistory    = 2000
	maxCoreAttachCols       = 1000
	maxCoreAttachRows       = 500
)

type coreAttachBinding struct {
	id               string
	sessionID        string
	mode             string // "observe" | "interactive"
	conn             *websocket.Conn
	stream           *coreclient.AttachStream
	detachedByClient atomic.Bool
	// sendMu serializes the final `detached` close behind any in-flight
	// Data/Resize write so the client never sees frames after the close.
	sendMu sync.Mutex
}

type coreAttachRegistry struct {
	mu     sync.Mutex
	byID   map[string]*coreAttachBinding
	byConn map[*websocket.Conn]map[string]*coreAttachBinding
}

func newCoreAttachRegistry() *coreAttachRegistry {
	return &coreAttachRegistry{
		byID:   make(map[string]*coreAttachBinding),
		byConn: make(map[*websocket.Conn]map[string]*coreAttachBinding),
	}
}

func (r *coreAttachRegistry) add(b *coreAttachBinding) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	perConn := r.byConn[b.conn]
	if len(perConn) >= maxCoreAttachesPerConn {
		return false
	}
	if perConn == nil {
		perConn = make(map[string]*coreAttachBinding)
		r.byConn[b.conn] = perConn
	}
	perConn[b.id] = b
	r.byID[b.id] = b
	return true
}

func (r *coreAttachRegistry) getOwned(conn *websocket.Conn, id string) (*coreAttachBinding, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.byID[id]
	if !ok || b.conn != conn {
		return nil, false
	}
	return b, true
}

func (r *coreAttachRegistry) removeOwned(conn *websocket.Conn, id string) (*coreAttachBinding, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.byID[id]
	if !ok || b.conn != conn {
		return nil, false
	}
	delete(r.byID, id)
	if m := r.byConn[conn]; m != nil {
		delete(m, id)
		if len(m) == 0 {
			delete(r.byConn, conn)
		}
	}
	return b, true
}

func (r *coreAttachRegistry) removeByID(id string) (*coreAttachBinding, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.byID[id]
	if !ok {
		return nil, false
	}
	delete(r.byID, id)
	if m := r.byConn[b.conn]; m != nil {
		delete(m, id)
		if len(m) == 0 {
			delete(r.byConn, b.conn)
		}
	}
	return b, true
}

func (r *coreAttachRegistry) closeConn(conn *websocket.Conn) {
	r.mu.Lock()
	perConn := r.byConn[conn]
	delete(r.byConn, conn)
	list := make([]*coreAttachBinding, 0, len(perConn))
	for id, b := range perConn {
		delete(r.byID, id)
		list = append(list, b)
	}
	r.mu.Unlock()
	for _, b := range list {
		b.detachedByClient.Store(true)
		_ = b.stream.Close()
	}
}

func newAttachID() string {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	return "att-" + hex.EncodeToString(raw[:])
}

func (s *Service) attachReg() *coreAttachRegistry {
	if s.coreAttaches == nil {
		s.coreAttaches = newCoreAttachRegistry()
	}
	return s.coreAttaches
}

func (s *Service) handleCoreAttachOpen(ctx context.Context, conn *websocket.Conn, data []byte) {
	var msg protocol.CoreAttachOpen
	if err := json.Unmarshal(data, &msg); err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_attach_open", "invalid message: "+err.Error(), "invalid", msg.ReqID)
		return
	}
	if s.coreMgr == nil {
		s.sendErrorKeyReq(ctx, conn, "core_attach_open", "core backend is not enabled", "unavailable", msg.ReqID)
		return
	}
	if !coreclient.IsCoreSessionID(msg.SessionID) {
		s.sendErrorKeyReq(ctx, conn, "core_attach_open", "invalid core session_id", "invalid", msg.ReqID)
		return
	}

	mode := strings.ToLower(strings.TrimSpace(msg.Mode))
	if mode == "" {
		mode = "observe"
	}
	if mode != "observe" && mode != "interactive" {
		s.sendErrorKeyReq(ctx, conn, "core_attach_open", "mode must be observe or interactive", "invalid", msg.ReqID)
		return
	}

	cols := msg.Cols
	rows := msg.Rows
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	if cols > maxCoreAttachCols || rows > maxCoreAttachRows {
		s.sendErrorKeyReq(ctx, conn, "core_attach_open", "terminal dimensions out of range", "invalid", msg.ReqID)
		return
	}
	history := msg.History
	if history < 0 {
		history = 0
	}
	if history > maxCoreAttachHistory {
		history = maxCoreAttachHistory
	}

	observe := mode == "observe"
	params := coreclient.AttachParams{
		Cols:                uint16(cols),
		Rows:                uint16(rows),
		History:             uint(history),
		Observe:             observe,
		ResizeNotifications: observe,
		Resumed:             !observe && msg.Resumed,
	}

	stream, _, err := s.coreMgr.Attach(ctx, msg.SessionID, params)
	if err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_attach_open", err.Error(), coreErrKey(err), msg.ReqID)
		return
	}

	binding := &coreAttachBinding{
		id:        newAttachID(),
		sessionID: msg.SessionID,
		mode:      mode,
		conn:      conn,
		stream:    stream,
	}
	if !s.attachReg().add(binding) {
		_ = stream.Close()
		s.sendErrorKeyReq(ctx, conn, "core_attach_open", "too many concurrent attach streams on this connection", "limit", msg.ReqID)
		return
	}

	term := stream.Terminal()
	initCols := term.Cols
	initRows := term.Rows
	if initCols <= 0 {
		initCols = cols
	}
	if initRows <= 0 {
		initRows = rows
	}

	// Send `core_attach_opened` BEFORE launching the event forwarder so clients
	// always observe the attach metadata before any RESIZE or DATA frame.
	s.sendJSON(ctx, conn, protocol.CoreAttachOpened{
		Type:                "core_attach_opened",
		AttachID:            binding.id,
		SessionID:           binding.sessionID,
		Mode:                binding.mode,
		Cols:                initCols,
		Rows:                initRows,
		ResizeNotifications: stream.ResizeNotifications(),
		AutomaticInput:      stream.AutomaticInput(),
		ReqID:               msg.ReqID,
	})

	go s.forwardCoreAttachEvents(ctx, binding)
}

func (s *Service) forwardCoreAttachEvents(ctx context.Context, b *coreAttachBinding) {
	for ev := range b.stream.Events() {
		if b.detachedByClient.Load() {
			return
		}
		switch ev.Kind {
		case coreclient.AttachEventResize:
			if !s.writeBoundAttachJSON(ctx, b, protocol.CoreAttachResize{
				Type:      "core_attach_resize",
				AttachID:  b.id,
				SessionID: b.sessionID,
				Cols:      int(ev.Cols),
				Rows:      int(ev.Rows),
			}) {
				b.detachedByClient.Store(true)
				s.attachReg().removeByID(b.id)
				_ = b.stream.Close()
				return
			}

		case coreclient.AttachEventData:
			if !s.writeBoundAttachJSON(ctx, b, protocol.CoreAttachData{
				Type:      "core_attach_data",
				AttachID:  b.id,
				SessionID: b.sessionID,
				DataB64:   base64.StdEncoding.EncodeToString(ev.Data),
			}) {
				b.detachedByClient.Store(true)
				s.attachReg().removeByID(b.id)
				_ = b.stream.Close()
				return
			}
			// Replenish Core flow-control credit only after downstream WS write
			// completes so backpressure propagates naturally.
			_ = b.stream.AckCredit(uint32(len(ev.Data)))

		case coreclient.AttachEventClose:
			// Whichever closer removes the registry entry first owns the close
			// notification; a client-detach already delivered its own.
			if _, owned := s.attachReg().removeByID(b.id); !owned || b.detachedByClient.Load() {
				return
			}
			reason := "closed"
			var exitCode, sig *int
			detail := ""
			if ev.CloseReason != nil {
				if ev.CloseReason.Reason != "" {
					reason = ev.CloseReason.Reason
				}
				exitCode = ev.CloseReason.ExitCode
				sig = ev.CloseReason.Signal
			}
			if ev.Err != nil {
				detail = ev.Err.Error()
			}
			_ = s.writeAttachJSON(ctx, b.conn, protocol.CoreAttachClosed{
				Type:      "core_attach_closed",
				AttachID:  b.id,
				SessionID: b.sessionID,
				Reason:    reason,
				ExitCode:  exitCode,
				Signal:    sig,
				Detail:    detail,
			})
			return
		}
	}
}

// writeBoundAttachJSON serializes per-binding ws writes through sendMu and
// drops them once the client detached, so no frame can overtake the close.
func (s *Service) writeBoundAttachJSON(ctx context.Context, b *coreAttachBinding, v any) bool {
	b.sendMu.Lock()
	defer b.sendMu.Unlock()
	return !b.detachedByClient.Load() && s.writeAttachJSON(ctx, b.conn, v)
}

func (s *Service) writeAttachJSON(ctx context.Context, conn *websocket.Conn, v any) bool {
	if conn == nil {
		return false
	}
	data, err := json.Marshal(v)
	if err != nil {
		return false
	}
	writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := conn.Write(writeCtx, websocket.MessageText, data); err != nil {
		return false
	}
	return true
}

func (s *Service) handleCoreAttachClose(ctx context.Context, conn *websocket.Conn, data []byte) {
	var msg protocol.CoreAttachClose
	if err := json.Unmarshal(data, &msg); err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_attach_close", "invalid message: "+err.Error(), "invalid", "")
		return
	}
	b, ok := s.attachReg().removeOwned(conn, msg.AttachID)
	if !ok {
		s.sendErrorKeyReq(ctx, conn, "core_attach_close", "unknown attach_id", "not_found", msg.ReqID)
		return
	}
	b.detachedByClient.Store(true)
	_ = b.stream.Close()
	// Serialize the detached notification behind any in-flight frame so the
	// client always observes a strict data-then-close ordering.
	b.sendMu.Lock()
	defer b.sendMu.Unlock()
	s.sendJSON(ctx, conn, protocol.CoreAttachClosed{
		Type:      "core_attach_closed",
		AttachID:  b.id,
		SessionID: b.sessionID,
		Reason:    "detached",
		ReqID:     msg.ReqID,
	})
}

func (s *Service) handleCoreAttachResize(ctx context.Context, conn *websocket.Conn, data []byte) {
	var msg protocol.CoreAttachResizeReq
	if err := json.Unmarshal(data, &msg); err != nil {
		s.sendErrorKey(ctx, conn, "core_attach_resize", "invalid message: "+err.Error(), "invalid")
		return
	}
	b, ok := s.attachReg().getOwned(conn, msg.AttachID)
	if !ok {
		s.sendErrorKey(ctx, conn, "core_attach_resize", "unknown attach_id", "not_found")
		return
	}
	if b.mode != "interactive" || b.stream.Observe() {
		s.sendErrorKey(ctx, conn, "core_attach_resize", "observe attach stream cannot resize terminal", "unsupported")
		return
	}
	if msg.Cols < 1 || msg.Cols > maxCoreAttachCols || msg.Rows < 1 || msg.Rows > maxCoreAttachRows {
		s.sendErrorKey(ctx, conn, "core_attach_resize", "terminal dimensions out of range", "invalid")
		return
	}
	if err := b.stream.Resize(uint16(msg.Cols), uint16(msg.Rows)); err != nil {
		s.sendErrorKey(ctx, conn, "core_attach_resize", err.Error(), coreErrKey(err))
	}
}

func (s *Service) handleCoreAttachFocus(ctx context.Context, conn *websocket.Conn, data []byte) {
	var msg protocol.CoreAttachFocus
	if err := json.Unmarshal(data, &msg); err != nil {
		s.sendErrorKey(ctx, conn, "core_attach_focus", "invalid message: "+err.Error(), "invalid")
		return
	}
	b, ok := s.attachReg().getOwned(conn, msg.AttachID)
	if !ok {
		s.sendErrorKey(ctx, conn, "core_attach_focus", "unknown attach_id", "not_found")
		return
	}
	if b.mode != "interactive" || b.stream.Observe() {
		s.sendErrorKey(ctx, conn, "core_attach_focus", "observe attach stream cannot claim focus", "unsupported")
		return
	}
	if err := b.stream.Focus(msg.Focused); err != nil {
		s.sendErrorKey(ctx, conn, "core_attach_focus", err.Error(), coreErrKey(err))
	}
}

func (s *Service) handleCoreAttachInput(ctx context.Context, conn *websocket.Conn, data []byte) {
	var msg protocol.CoreAttachInput
	if err := json.Unmarshal(data, &msg); err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_attach_input", "invalid message: "+err.Error(), "invalid", "")
		return
	}
	fail := func(message, key string) {
		s.sendJSON(ctx, conn, protocol.ErrorMsg{
			Type:      "error",
			Op:        "core_attach_input",
			Message:   message,
			Key:       key,
			ReqID:     msg.ReqID,
			RequestID: msg.RequestID,
		})
	}
	if s.coreMgr == nil {
		fail("core backend is not enabled", "unavailable")
		return
	}
	b, ok := s.attachReg().getOwned(conn, msg.AttachID)
	if !ok {
		fail("unknown attach_id", "not_found")
		return
	}
	if b.mode != "interactive" || b.stream.Observe() {
		fail("observe attach stream is read-only", "unsupported")
		return
	}

	hasRaw := msg.DataB64 != ""
	hasText := msg.Text != ""
	if hasRaw == hasText {
		fail("provide exactly one of data_b64 or text", "invalid")
		return
	}

	isSecret := msg.Secret || strings.TrimSpace(msg.ExpectTail) != ""
	if msg.Secret {
		if !hasText {
			fail("secret input requires text payload", "invalid")
			return
		}
		if strings.TrimSpace(msg.ExpectTail) == "" {
			fail("expect_tail is required for secret input", "invalid")
			return
		}
		if msg.Paste || msg.Automatic {
			fail("secret input cannot use bracketed paste or automatic_input", "invalid")
			return
		}
		if strings.ContainsAny(msg.Text, "\r\n") {
			fail("secret input must be a single line", "invalid")
			return
		}
	}

	// Prompt guard for secret / expect_tail input: re-read the visible screen
	// right before writing any bytes to the PTY.
	if strings.TrimSpace(msg.ExpectTail) != "" {
		screenRes, err := s.coreMgr.ReadScreen(ctx, b.sessionID)
		if err != nil {
			fail("Prompt could not be verified, not sent", "unavailable")
			return
		}
		if herdr.NormalizeTail(msg.ExpectTail) != herdr.LastNonEmptyLine(screenRes.Text) {
			fail("Prompt changed, not sent", "stale")
			return
		}
	}

	var payload []byte
	if hasRaw {
		if msg.Paste || msg.Submit {
			fail("data_b64 cannot be combined with paste or submit", "invalid")
			return
		}
		raw, err := base64.StdEncoding.DecodeString(msg.DataB64)
		if err != nil {
			fail("invalid base64 data_b64", "invalid")
			return
		}
		if len(raw) == 0 || len(raw) > maxCoreAttachInputBytes {
			fail("input payload size out of range", "invalid")
			return
		}
		payload = raw
	} else {
		if msg.Automatic {
			fail("automatic_input requires data_b64", "invalid")
			return
		}
		if len(msg.Text) > maxCoreAttachInputBytes {
			fail("input text too large", "invalid")
			return
		}
		text := msg.Text
		if !msg.Submit && strings.ContainsAny(text, "\r\n") {
			fail("Multi-line pre-fill is not supported. Edit the local draft and use Send to submit it.", "unsupported")
			return
		}
		if msg.Paste {
			text = bracketedPaste(text)
		}
		if msg.Submit {
			text += "\r"
		}
		payload = []byte(text)
	}

	var sendErr error
	if msg.Automatic {
		sendErr = b.stream.SendAutomaticInput(payload)
	} else {
		sendErr = b.stream.SendInput(payload)
	}
	if sendErr != nil {
		if isSecret {
			if errors.Is(sendErr, coreclient.ErrUncertainOutcome) {
				fail("Send unconfirmed, stream closed", coreErrKey(sendErr))
			} else {
				fail("Send failed, not delivered", coreErrKey(sendErr))
			}
		} else {
			fail(sendErr.Error(), coreErrKey(sendErr))
		}
		return
	}

	if msg.RequestID != "" || msg.ReqID != "" {
		s.sendJSON(ctx, conn, protocol.CoreSessionAck{
			Type:      "core_session_ack",
			Op:        "core_attach_input",
			SessionID: b.sessionID,
			RequestID: msg.RequestID,
			ReqID:     msg.ReqID,
		})
	}
}
