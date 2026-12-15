package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/coder/websocket"
	"herdrem/internal/coreclient"
	"herdrem/internal/protocol"
)

// SetCoreManager attaches the herdr-core session manager to Service.
func (s *Service) SetCoreManager(mgr *coreclient.Manager) {
	s.coreMgr = mgr
}

// HasCore reports whether the herdr-core backend is enabled on this relay.
func (s *Service) HasCore() bool {
	return s.coreMgr != nil
}

// HasTUI reports whether the legacy Herdr TUI backend is enabled on this relay.
func (s *Service) HasTUI() bool {
	return s.client != nil
}

// SendCoreSessionsSnapshot pushes the current Core sessions snapshot to one WS client.
func (s *Service) SendCoreSessionsSnapshot(ctx context.Context, conn *websocket.Conn) {
	if s.coreMgr == nil {
		return
	}
	sessions, sources, spaces, rev := s.coreMgr.SnapshotWithRev()
	s.sendJSON(ctx, conn, protocol.CoreSessionsSnapshot{
		Type:     "core_sessions",
		Sessions: sessions,
		Sources:  sources,
		Spaces:   spaces,
		Rev:      rev,
	})
}

func (s *Service) handleCoreSessionsList(ctx context.Context, conn *websocket.Conn, data []byte) {
	var msg protocol.CoreSessionsList
	_ = json.Unmarshal(data, &msg)
	if s.coreMgr == nil {
		s.sendErrorKeyReq(ctx, conn, "core_sessions_list", "core backend is not enabled", "unavailable", msg.ReqID)
		return
	}
	sessions, sources, spaces, rev := s.coreMgr.SnapshotWithRev()
	s.sendJSON(ctx, conn, protocol.CoreSessionsSnapshot{
		Type:     "core_sessions",
		Sessions: sessions,
		Sources:  sources,
		Spaces:   spaces,
		Rev:      rev,
		ReqID:    msg.ReqID,
	})
}

func (s *Service) handleCoreSessionGet(ctx context.Context, conn *websocket.Conn, data []byte) {
	var msg protocol.CoreSessionGet
	if err := json.Unmarshal(data, &msg); err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_session_get", "invalid message: "+err.Error(), "invalid", "")
		return
	}
	if s.coreMgr == nil {
		s.sendErrorKeyReq(ctx, conn, "core_session_get", "core backend is not enabled", "unavailable", msg.ReqID)
		return
	}
	if !coreclient.IsCoreSessionID(msg.SessionID) {
		s.sendErrorKeyReq(ctx, conn, "core_session_get", "invalid core session_id", "invalid", msg.ReqID)
		return
	}
	view, rev, err := s.coreMgr.GetWithRev(ctx, msg.SessionID)
	if err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_session_get", err.Error(), coreErrKey(err), msg.ReqID)
		return
	}
	s.sendJSON(ctx, conn, protocol.CoreSessionDetail{
		Type:    "core_session_detail",
		Session: view,
		Rev:     rev,
		ReqID:   msg.ReqID,
	})
}

func (s *Service) handleCoreSessionRead(ctx context.Context, conn *websocket.Conn, data []byte) {
	var msg protocol.CoreSessionRead
	if err := json.Unmarshal(data, &msg); err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_session_read", "invalid message: "+err.Error(), "invalid", "")
		return
	}
	if s.coreMgr == nil {
		s.sendErrorKeyReq(ctx, conn, "core_session_read", "core backend is not enabled", "unavailable", msg.ReqID)
		return
	}
	if !coreclient.IsCoreSessionID(msg.SessionID) {
		s.sendErrorKeyReq(ctx, conn, "core_session_read", "invalid core session_id", "invalid", msg.ReqID)
		return
	}
	lines := msg.Lines
	if lines <= 0 {
		lines = 300
	}
	res, err := s.coreMgr.Read(ctx, msg.SessionID, lines)
	if err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_session_read", err.Error(), coreErrKey(err), msg.ReqID)
		return
	}
	var approval *coreclient.ApprovalPrompt
	if route, ok := s.coreMgr.Resolve(msg.SessionID); ok &&
		!strings.EqualFold(route.View.TerminalState, "finished") &&
		strings.EqualFold(route.View.AgentState, "blocked") {
		screenText := res.Text
		if !strings.EqualFold(res.How, "screen") {
			if screenRes, serr := s.coreMgr.ReadScreen(ctx, msg.SessionID); serr == nil {
				screenText = screenRes.Text
			} else {
				screenText = ""
			}
		}
		if screenText != "" {
			approval = coreclient.InspectApproval(route.View, screenText)
		}
	}
	s.sendJSON(ctx, conn, protocol.CoreSessionContent{
		Type:      "core_session_content",
		SessionID: msg.SessionID,
		Text:      res.Text,
		How:       res.How,
		Complete:  res.Complete,
		Why:       res.Why,
		Approval:  approval,
		ReqID:     msg.ReqID,
	})
}

func (s *Service) handleCoreSessionSend(ctx context.Context, conn *websocket.Conn, data []byte) {
	var msg protocol.CoreSessionSend
	// Defined before Unmarshal so fields decoded before a late type error
	// (request_id/req_id) still reach the error reply.
	fail := func(message, key string) {
		s.sendJSON(ctx, conn, protocol.ErrorMsg{
			Type:      "error",
			Op:        "core_session_send",
			Message:   message,
			Key:       key,
			ReqID:     msg.ReqID,
			RequestID: msg.RequestID,
		})
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		fail("invalid message: "+err.Error(), "invalid")
		return
	}
	if s.coreMgr == nil {
		fail("core backend is not enabled", "unavailable")
		return
	}
	if !coreclient.IsCoreSessionID(msg.SessionID) {
		fail("invalid core session_id", "invalid")
		return
	}
	// Enforce Core input policy: Core 0.1.21 terminal.send always submits;
	// remote pre-fill (submit=false) is explicitly unsupported.
	if msg.Submit != nil && !*msg.Submit {
		fail("remote pre-fill (submit=false) is not supported for Core sessions; keep draft in PWA and submit once", "unsupported")
		return
	}
	if msg.Text == "" {
		fail("empty text; use core_session_keys for bare Enter or key presses", "invalid")
		return
	}
	res, err := s.coreMgr.Send(ctx, msg.SessionID, msg.Text, msg.Force)
	if err != nil {
		fail(err.Error(), coreErrKey(err))
		return
	}
	s.sendJSON(ctx, conn, protocol.CoreSessionAck{
		Type:      "core_session_ack",
		Op:        "core_session_send",
		SessionID: msg.SessionID,
		Started:   res.Started,
		Status:    res.Status,
		Turn:      res.Turn,
		RequestID: msg.RequestID,
		ReqID:     msg.ReqID,
	})
}

func (s *Service) handleCoreSessionKeys(ctx context.Context, conn *websocket.Conn, data []byte) {
	var msg protocol.CoreSessionKeys
	fail := func(message, key string) {
		s.sendJSON(ctx, conn, protocol.ErrorMsg{
			Type:      "error",
			Op:        "core_session_keys",
			Message:   message,
			Key:       key,
			ReqID:     msg.ReqID,
			RequestID: msg.RequestID,
		})
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		fail("invalid message: "+err.Error(), "invalid")
		return
	}
	if s.coreMgr == nil {
		fail("core backend is not enabled", "unavailable")
		return
	}
	if !coreclient.IsCoreSessionID(msg.SessionID) {
		fail("invalid core session_id", "invalid")
		return
	}
	if len(msg.Keys) == 0 || len(msg.Keys) > 32 {
		fail("keys must contain between 1 and 32 entries", "invalid")
		return
	}
	norm := make([]string, 0, len(msg.Keys))
	for _, k := range msg.Keys {
		nk := normalizeCoreKey(k)
		if nk == "" {
			fail("empty key name", "invalid")
			return
		}
		norm = append(norm, nk)
	}
	res, err := s.coreMgr.Keys(ctx, msg.SessionID, norm)
	if err != nil {
		fail(err.Error(), coreErrKey(err))
		return
	}
	s.sendJSON(ctx, conn, protocol.CoreSessionAck{
		Type:      "core_session_ack",
		Op:        "core_session_keys",
		SessionID: msg.SessionID,
		Status:    res.Status,
		Turn:      res.Turn,
		RequestID: msg.RequestID,
		ReqID:     msg.ReqID,
	})
}

func (s *Service) handleCoreSessionRun(ctx context.Context, conn *websocket.Conn, data []byte) {
	var msg protocol.CoreSessionRun
	if err := json.Unmarshal(data, &msg); err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_session_run", "invalid message: "+err.Error(), "invalid", "")
		return
	}
	if s.coreMgr == nil {
		s.sendErrorKeyReq(ctx, conn, "core_session_run", "core backend is not enabled", "unavailable", msg.ReqID)
		return
	}

	params := coreclient.RunParams{
		Argv: msg.Argv,
		Line: strings.TrimSpace(msg.Line),
		Cwd:  strings.TrimSpace(msg.Cwd),
		Name: strings.TrimSpace(msg.Name),
		Keep: msg.Keep,
		On:   strings.TrimSpace(msg.On),
	}
	if len(params.Argv) == 0 && params.Line == "" && strings.TrimSpace(msg.Agent) != "" {
		agent := strings.ToLower(strings.TrimSpace(msg.Agent))
		if err := validateAgent(agent); err != nil {
			s.sendErrorKeyReq(ctx, conn, "core_session_run", err.Error(), "invalid", msg.ReqID)
			return
		}
		if agent != "shell" {
			params.Argv = []string{agent}
		}
	}
	if msg.SpaceID != "" || msg.TabID != "" {
		params.Labels = make(map[string]string)
		if msg.SpaceID != "" {
			params.Labels["herdr.space"] = msg.SpaceID
		}
		if msg.TabID != "" {
			params.Labels["herdr.tab"] = msg.TabID
		}
	}

	view, note, rev, err := s.coreMgr.RunTerminalWithRev(ctx, msg.InstanceID, params)
	if err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_session_run", err.Error(), coreErrKey(err), msg.ReqID)
		return
	}
	s.sendJSON(ctx, conn, protocol.CoreSessionStarted{
		Type:    "core_session_started",
		Session: view,
		Note:    note,
		Rev:     rev,
		ReqID:   msg.ReqID,
	})
}

func (s *Service) handleCoreSessionApprove(ctx context.Context, conn *websocket.Conn, data []byte) {
	var msg protocol.CoreSessionApprove
	if err := json.Unmarshal(data, &msg); err != nil {
		s.writeRaw(ctx, conn, s.opPayload("core_session_approve", msg.RequestID, nil,
			&opError{key: "invalid", msg: "invalid message: " + err.Error()}))
		return
	}
	s.once(ctx, conn, "core_session_approve", msg.OperationID, msg.BootID, msg.RequestID, false, func() (any, error) {
		if s.coreMgr == nil {
			return nil, &opError{key: "unavailable", msg: "core backend is not enabled"}
		}
		if !coreclient.IsCoreSessionID(msg.SessionID) {
			return nil, &opError{key: "invalid", msg: "invalid core session_id"}
		}
		if strings.TrimSpace(msg.PromptID) == "" {
			return nil, &opError{key: "invalid", msg: "prompt_id is required for Core quick approval"}
		}
		if msg.OptionIndex < 0 {
			return nil, &opError{key: "invalid", msg: "invalid option_index"}
		}

		// Re-fetch authoritative session status and visible screen right before
		// sending any input so stale approvals or non-blocked sessions fail closed.
		view, err := s.coreMgr.Get(ctx, msg.SessionID)
		if err != nil {
			return nil, &opError{key: coreErrKey(err), msg: err.Error()}
		}
		if strings.EqualFold(view.TerminalState, "finished") || !strings.EqualFold(view.AgentState, "blocked") {
			return nil, &opError{key: "stale", msg: "Session is no longer waiting for approval"}
		}

		screenRes, err := s.coreMgr.ReadScreen(ctx, msg.SessionID)
		if err != nil {
			return nil, &opError{key: coreErrKey(err), msg: err.Error()}
		}
		fresh := coreclient.InspectApproval(view, screenRes.Text)
		if fresh == nil || fresh.PromptID != msg.PromptID {
			return nil, &opError{key: "stale", msg: "Prompt changed, please confirm again"}
		}
		if msg.OptionIndex >= len(fresh.Options) {
			return nil, &opError{key: "invalid", msg: "option_index out of range"}
		}

		opt := fresh.Options[msg.OptionIndex]
		var (
			status string
			turn   uint64
		)
		switch opt.Action {
		case "keys":
			if len(opt.Keys) == 0 {
				return nil, &opError{key: "invalid", msg: "empty approval key action"}
			}
			res, kerr := s.coreMgr.Keys(ctx, msg.SessionID, opt.Keys)
			if kerr != nil {
				return nil, &opError{key: coreErrKey(kerr), msg: kerr.Error()}
			}
			status = res.Status
			turn = res.Turn
		case "send":
			res, serr := s.coreMgr.Send(ctx, msg.SessionID, opt.SendText, true)
			if serr != nil {
				return nil, &opError{key: coreErrKey(serr), msg: serr.Error()}
			}
			status = res.Status
			turn = res.Turn
		default:
			return nil, &opError{key: "invalid", msg: "unsupported approval action"}
		}

		return protocol.CoreSessionAck{
			Type:      "core_session_ack",
			Op:        "core_session_approve",
			SessionID: msg.SessionID,
			Status:    status,
			Turn:      turn,
			RequestID: msg.RequestID,
			ReqID:     msg.ReqID,
		}, nil
	})
}

func normalizeCoreKey(k string) string {
	k = strings.TrimSpace(k)
	if k == "" {
		return ""
	}
	switch strings.ToLower(k) {
	case "enter", "return":
		return "enter"
	case "escape", "esc":
		return "esc"
	case "tab":
		return "tab"
	case "shift+tab", "btab", "backtab":
		return "shift+tab"
	case "backspace", "bspace":
		return "backspace"
	case "up":
		return "up"
	case "down":
		return "down"
	case "left":
		return "left"
	case "right":
		return "right"
	case "space":
		return "space"
	default:
		if strings.HasPrefix(strings.ToLower(k), "ctrl+") || strings.HasPrefix(strings.ToLower(k), "alt+") {
			return strings.ToLower(k)
		}
		return k
	}
}

func (s *Service) sendCoreSnapshotReq(ctx context.Context, conn *websocket.Conn, reqID string) {
	sessions, sources, spaces, rev := s.coreMgr.SnapshotWithRev()
	s.sendJSON(ctx, conn, protocol.CoreSessionsSnapshot{
		Type:     "core_sessions",
		Sessions: sessions,
		Sources:  sources,
		Spaces:   spaces,
		Rev:      rev,
		ReqID:    reqID,
	})
}

func (s *Service) handleCoreSpaceCreate(ctx context.Context, conn *websocket.Conn, data []byte) {
	var msg protocol.CoreSpaceCreate
	if err := json.Unmarshal(data, &msg); err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_space_create", "invalid message: "+err.Error(), "invalid", "")
		return
	}
	if s.coreMgr == nil {
		s.sendErrorKeyReq(ctx, conn, "core_space_create", "core backend is not enabled", "unavailable", msg.ReqID)
		return
	}
	created, _, err := s.coreMgr.CreateSpace(ctx, msg.InstanceID, msg.MachineID, msg.Label, msg.Cwd)
	if err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_space_create", err.Error(), coreErrKey(err), msg.ReqID)
		return
	}
	sessions, sources, spaces, rev := s.coreMgr.SnapshotWithRev()
	s.sendJSON(ctx, conn, protocol.CoreSessionsSnapshot{
		Type:           "core_sessions",
		Sessions:       sessions,
		Sources:        sources,
		Spaces:         spaces,
		Rev:            rev,
		ReqID:          msg.ReqID,
		CreatedSpaceID: created.ID,
	})
}

func (s *Service) handleCoreSpaceRename(ctx context.Context, conn *websocket.Conn, data []byte) {
	var msg protocol.CoreSpaceRename
	if err := json.Unmarshal(data, &msg); err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_space_rename", "invalid message: "+err.Error(), "invalid", "")
		return
	}
	if s.coreMgr == nil {
		s.sendErrorKeyReq(ctx, conn, "core_space_rename", "core backend is not enabled", "unavailable", msg.ReqID)
		return
	}
	if _, err := s.coreMgr.RenameSpace(ctx, msg.InstanceID, msg.MachineID, msg.SpaceID, msg.Label); err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_space_rename", err.Error(), coreErrKey(err), msg.ReqID)
		return
	}
	s.sendCoreSnapshotReq(ctx, conn, msg.ReqID)
}

func (s *Service) handleCoreSpaceReorder(ctx context.Context, conn *websocket.Conn, data []byte) {
	var msg protocol.CoreSpaceReorder
	if err := json.Unmarshal(data, &msg); err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_space_reorder", "invalid message: "+err.Error(), "invalid", "")
		return
	}
	if s.coreMgr == nil {
		s.sendErrorKeyReq(ctx, conn, "core_space_reorder", "core backend is not enabled", "unavailable", msg.ReqID)
		return
	}
	if _, err := s.coreMgr.ReorderSpace(ctx, msg.InstanceID, msg.MachineID, msg.SpaceID, msg.InsertIndex); err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_space_reorder", err.Error(), coreErrKey(err), msg.ReqID)
		return
	}
	s.sendCoreSnapshotReq(ctx, conn, msg.ReqID)
}

func (s *Service) handleCoreSpaceDelete(ctx context.Context, conn *websocket.Conn, data []byte) {
	var msg protocol.CoreSpaceDelete
	if err := json.Unmarshal(data, &msg); err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_space_delete", "invalid message: "+err.Error(), "invalid", "")
		return
	}
	if s.coreMgr == nil {
		s.sendErrorKeyReq(ctx, conn, "core_space_delete", "core backend is not enabled", "unavailable", msg.ReqID)
		return
	}
	if _, err := s.coreMgr.DeleteSpace(ctx, msg.InstanceID, msg.MachineID, msg.SpaceID); err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_space_delete", err.Error(), coreErrKey(err), msg.ReqID)
		return
	}
	s.sendCoreSnapshotReq(ctx, conn, msg.ReqID)
}

func (s *Service) handleCoreSessionMoveSpace(ctx context.Context, conn *websocket.Conn, data []byte) {
	var msg protocol.CoreSessionMoveSpace
	if err := json.Unmarshal(data, &msg); err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_session_move_space", "invalid message: "+err.Error(), "invalid", "")
		return
	}
	if s.coreMgr == nil {
		s.sendErrorKeyReq(ctx, conn, "core_session_move_space", "core backend is not enabled", "unavailable", msg.ReqID)
		return
	}
	if !coreclient.IsCoreSessionID(msg.SessionID) {
		s.sendErrorKeyReq(ctx, conn, "core_session_move_space", "invalid core session_id", "invalid", msg.ReqID)
		return
	}
	if _, err := s.coreMgr.MoveSessionToSpace(ctx, msg.SessionID, msg.SpaceID); err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_session_move_space", err.Error(), coreErrKey(err), msg.ReqID)
		return
	}
	s.sendCoreSnapshotReq(ctx, conn, msg.ReqID)
}

func (s *Service) handleCoreSessionMarkRead(ctx context.Context, conn *websocket.Conn, data []byte) {
	var msg protocol.CoreSessionMarkRead
	if err := json.Unmarshal(data, &msg); err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_session_mark_read", "invalid message: "+err.Error(), "invalid", "")
		return
	}
	if s.coreMgr == nil {
		s.sendErrorKeyReq(ctx, conn, "core_session_mark_read", "core backend is not enabled", "unavailable", msg.ReqID)
		return
	}
	if !coreclient.IsCoreSessionID(msg.SessionID) {
		s.sendErrorKeyReq(ctx, conn, "core_session_mark_read", "invalid core session_id", "invalid", msg.ReqID)
		return
	}
	if !s.coreMgr.MarkRead(msg.SessionID) {
		s.sendErrorKeyReq(ctx, conn, "core_session_mark_read", "session is not a completed agent", "invalid", msg.ReqID)
		return
	}
	if msg.ReqID != "" {
		s.sendCoreSnapshotReq(ctx, conn, msg.ReqID)
	}
}

func (s *Service) handleCoreSessionRemove(ctx context.Context, conn *websocket.Conn, data []byte) {
	var msg protocol.CoreSessionRemove
	if err := json.Unmarshal(data, &msg); err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_session_remove", "invalid message: "+err.Error(), "invalid", "")
		return
	}
	if s.coreMgr == nil {
		s.sendErrorKeyReq(ctx, conn, "core_session_remove", "core backend is not enabled", "unavailable", msg.ReqID)
		return
	}
	if !coreclient.IsCoreSessionID(msg.SessionID) {
		s.sendErrorKeyReq(ctx, conn, "core_session_remove", "invalid core session_id", "invalid", msg.ReqID)
		return
	}
	if err := s.coreMgr.Remove(ctx, msg.SessionID); err != nil {
		s.sendErrorKeyReq(ctx, conn, "core_session_remove", err.Error(), coreErrKey(err), msg.ReqID)
		return
	}
	if msg.ReqID != "" {
		s.sendCoreSnapshotReq(ctx, conn, msg.ReqID)
	}
}

func coreErrKey(err error) string {
	switch {
	case errors.Is(err, coreclient.ErrUncertainOutcome):
		return "uncertain"
	case errors.Is(err, coreclient.ErrOffline):
		return "offline"
	case errors.Is(err, coreclient.ErrIncompatible):
		return "incompatible"
	case errors.Is(err, coreclient.ErrObserveOnly),
		errors.Is(err, coreclient.ErrSpaceReadOnly),
		errors.Is(err, coreclient.ErrSpaceUnsupported):
		return "unsupported"
	case errors.Is(err, coreclient.ErrSpaceNotEmpty),
		errors.Is(err, coreclient.ErrTerminalLive):
		return "conflict"
	case errors.Is(err, coreclient.ErrSpaceNotFound):
		return "not_found"
	case errors.Is(err, coreclient.ErrSpaceInvalid):
		return "invalid"
	}
	var rpcErr *coreclient.RPCError
	if errors.As(err, &rpcErr) {
		switch rpcErr.Kind() {
		case "not_found":
			return "not_found"
		case "invalid_params":
			return "invalid"
		case "blocked":
			return "blocked"
		case "finished":
			return "finished"
		case "live":
			return "conflict"
		case "needs_framed":
			return "incompatible"
		case "unavailable":
			return "unavailable"
		}
	}
	if strings.Contains(err.Error(), "outside approved core roots") {
		return "permission"
	}
	if strings.Contains(err.Error(), "unknown core session") {
		return "not_found"
	}
	return "error"
}
