package coreclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestSplitCommandArgs(t *testing.T) {
	tests := []struct {
		in      string
		want    []string
		wantErr bool
	}{
		{
			in:   `hc connect`,
			want: []string{"hc", "connect"},
		},
		{
			in:   `ssh -o "ServerAliveInterval 30" -i '/path/with spaces/id_ed25519' box hc connect`,
			want: []string{"ssh", "-o", "ServerAliveInterval 30", "-i", "/path/with spaces/id_ed25519", "box", "hc", "connect"},
		},
		{
			in:   `fly ssh console -a my-app --pty=false -C "hc connect --session main"`,
			want: []string{"fly", "ssh", "console", "-a", "my-app", "--pty=false", "-C", "hc connect --session main"},
		},
		{
			in:   `ssh my\ host hc connect`,
			want: []string{"ssh", "my host", "hc", "connect"},
		},
		{
			in:      `ssh "unterminated`,
			wantErr: true,
		},
	}
	for _, tc := range tests {
		got, err := splitCommandArgs(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("splitCommandArgs(%q) expected error, got %v", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("splitCommandArgs(%q) unexpected error: %v", tc.in, err)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("splitCommandArgs(%q) = %#v, want %#v", tc.in, got, tc.want)
		}
	}
}

func TestFrameCodecRoundTripAndLimit(t *testing.T) {
	var buf bytes.Buffer
	want := []byte("hello \x1b[32mgreen\x1b[0m\r\n")
	if err := writeFrame(&buf, 7, FrameData, want); err != nil {
		t.Fatalf("writeFrame: %v", err)
	}
	got, err := readFrame(&buf)
	if err != nil {
		t.Fatalf("readFrame: %v", err)
	}
	if got.channel != 7 || got.kind != FrameData || !bytes.Equal(got.payload, want) {
		t.Fatalf("roundtrip mismatch: %+v", got)
	}

	// Oversized header must be rejected before allocating.
	var bad [frameHeaderSize]byte
	binary.LittleEndian.PutUint32(bad[0:4], 1)
	bad[4] = FrameData
	binary.LittleEndian.PutUint32(bad[5:9], MaxFramePayload+1)
	if _, err := readFrame(bytes.NewReader(bad[:])); err == nil {
		t.Fatal("expected error for oversized frame payload")
	}
}

type fakeFramedCore struct {
	sockPath string
	ln       net.Listener

	mu                 sync.Mutex
	serveWG            sync.WaitGroup
	helloFeatures      []string
	attachAutoInput    bool
	attachResizeNotifs bool
	receivedInputs     []rawFrame
	receivedResizes    [][2]uint16
	receivedFocus      []bool
	receivedCredits    []uint32
	clientClosed       bool
	onAttached         func(conn net.Conn, channel uint32, params AttachParams)
}

func startFakeFramedCore(t *testing.T, opts func(*fakeFramedCore)) *fakeFramedCore {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "core.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	fc := &fakeFramedCore{
		sockPath:           sock,
		ln:                 ln,
		helloFeatures:      []string{"framed", "attach", "resize_notifications", "automatic_input"},
		attachAutoInput:    true,
		attachResizeNotifs: true,
	}
	if opts != nil {
		opts(fc)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			fc.serveWG.Add(1)
			go func(c net.Conn) {
				defer fc.serveWG.Done()
				fc.serveConn(c)
			}(conn)
		}
	}()
	return fc
}

func (fc *fakeFramedCore) waitServeDone(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		fc.serveWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fakeFramedCore connection handler to finish")
	}
}

func (fc *fakeFramedCore) serveConn(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	line, err := readLineLimited(r, maxRPCLineBytes)
	if err != nil {
		return
	}
	var helloReq struct {
		ID     uint64 `json:"id"`
		Method string `json:"method"`
		Params struct {
			Framed bool `json:"framed"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &helloReq) != nil || helloReq.Method != "hello" {
		return
	}

	fc.mu.Lock()
	feats := append([]string(nil), fc.helloFeatures...)
	fc.mu.Unlock()

	methods := append(append([]string(nil), RequiredMethods...), "terminal.attach")
	helloResp, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      helloReq.ID,
		"result": HelloResult{
			Core:       CoreInfo{ID: "c1", Name: "test-core"},
			Version:    "0.1.21",
			Generation: SupportedGeneration,
			Framed:     helloReq.Params.Framed,
			Methods:    methods,
			Features:   feats,
		},
	})
	_, _ = conn.Write(append(helloResp, '\n'))
	if !helloReq.Params.Framed {
		return
	}

	// Framed mode loop.
	var activeCh uint32
	for {
		f, err := readFrame(r)
		if err != nil {
			return
		}
		if f.channel == 0 && f.kind == FrameData {
			var req struct {
				ID     uint64       `json:"id"`
				Method string       `json:"method"`
				Params AttachParams `json:"params"`
			}
			if json.Unmarshal(f.payload, &req) != nil || req.Method != "terminal.attach" {
				continue
			}
			activeCh = 3
			fc.mu.Lock()
			autoIn := fc.attachAutoInput
			resNotif := req.Params.Observe && req.Params.ResizeNotifications && fc.attachResizeNotifs
			hook := fc.onAttached
			fc.mu.Unlock()

			cols, rows := int(req.Params.Cols), int(req.Params.Rows)
			if req.Params.Observe {
				cols, rows = 120, 40 // observer keeps terminal's existing size
			}
			reply, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": AttachResult{
					Channel: activeCh,
					Terminal: Terminal{
						Address: req.Params.Terminal,
						State:   "live",
						Cols:    cols,
						Rows:    rows,
					},
					ResizeNotifications: resNotif,
					AutomaticInput:      autoIn,
				},
			})
			_ = writeFrame(conn, 0, FrameData, reply)
			if hook != nil {
				go hook(conn, activeCh, req.Params)
			}
			continue
		}
		if f.channel != activeCh {
			continue
		}
		switch f.kind {
		case FrameData, FrameAutomaticInput:
			fc.mu.Lock()
			fc.receivedInputs = append(fc.receivedInputs, f)
			fc.mu.Unlock()
		case FrameResize:
			if len(f.payload) >= 4 {
				cols := binary.LittleEndian.Uint16(f.payload[0:2])
				rows := binary.LittleEndian.Uint16(f.payload[2:4])
				fc.mu.Lock()
				fc.receivedResizes = append(fc.receivedResizes, [2]uint16{cols, rows})
				fc.mu.Unlock()
			}
		case FrameFocus:
			if len(f.payload) >= 1 {
				fc.mu.Lock()
				fc.receivedFocus = append(fc.receivedFocus, f.payload[0] != 0)
				fc.mu.Unlock()
			}
		case FrameCredit:
			if len(f.payload) >= 4 {
				n := binary.LittleEndian.Uint32(f.payload[0:4])
				fc.mu.Lock()
				fc.receivedCredits = append(fc.receivedCredits, n)
				fc.mu.Unlock()
			}
		case FrameClose:
			fc.mu.Lock()
			fc.clientClosed = true
			fc.mu.Unlock()
			_ = writeFrame(conn, activeCh, FrameClose, nil)
			return
		}
	}
}

func TestAttachInteractive_ControlFramesAndAutoInputNegotiation(t *testing.T) {
	fc := startFakeFramedCore(t, func(f *fakeFramedCore) {
		f.onAttached = func(conn net.Conn, ch uint32, _ AttachParams) {
			_ = writeFrame(conn, ch, FrameData, []byte("\x1b[2Jhello interactive"))
		}
	})

	cli := NewClient(NewUnixTransport(fc.sockPath))
	stream, err := cli.Attach(context.Background(), AttachParams{
		Terminal: "t1",
		Cols:     90,
		Rows:     30,
		History:  100,
		Observe:  false,
	})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	defer stream.Close()

	if stream.Observe() || !stream.AutomaticInput() || stream.ResizeNotifications() {
		t.Fatalf("unexpected stream flags: observe=%v auto=%v resizeNotif=%v",
			stream.Observe(), stream.AutomaticInput(), stream.ResizeNotifications())
	}

	ev := <-stream.Events()
	if ev.Kind != AttachEventData || string(ev.Data) != "\x1b[2Jhello interactive" {
		t.Fatalf("first event = %+v", ev)
	}
	if err := stream.AckCredit(uint32(len(ev.Data))); err != nil {
		t.Fatalf("AckCredit: %v", err)
	}
	if err := stream.Resize(100, 35); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	if err := stream.Focus(true); err != nil {
		t.Fatalf("Focus: %v", err)
	}
	if err := stream.SendInput([]byte("ls\r")); err != nil {
		t.Fatalf("SendInput: %v", err)
	}
	if err := stream.SendAutomaticInput([]byte("\x1b[?1;2c")); err != nil {
		t.Fatalf("SendAutomaticInput: %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	fc.waitServeDone(t)

	fc.mu.Lock()
	defer fc.mu.Unlock()
	if !fc.clientClosed {
		t.Fatal("expected CLOSE frame to reach Core")
	}
	if len(fc.receivedCredits) != 1 || fc.receivedCredits[0] != uint32(len(ev.Data)) {
		t.Fatalf("credits = %v", fc.receivedCredits)
	}
	if len(fc.receivedResizes) != 1 || fc.receivedResizes[0] != [2]uint16{100, 35} {
		t.Fatalf("resizes = %v", fc.receivedResizes)
	}
	if len(fc.receivedFocus) != 1 || !fc.receivedFocus[0] {
		t.Fatalf("focus = %v", fc.receivedFocus)
	}
	if len(fc.receivedInputs) != 2 {
		t.Fatalf("inputs = %d, want 2", len(fc.receivedInputs))
	}
	if fc.receivedInputs[0].kind != FrameData || string(fc.receivedInputs[0].payload) != "ls\r" {
		t.Fatalf("input[0] = %+v", fc.receivedInputs[0])
	}
	if fc.receivedInputs[1].kind != FrameAutomaticInput || string(fc.receivedInputs[1].payload) != "\x1b[?1;2c" {
		t.Fatalf("input[1] = %+v, want FrameAutomaticInput", fc.receivedInputs[1])
	}
}

func TestAttachAutomaticInputFallsBackToDataWhenUnconfirmed(t *testing.T) {
	fc := startFakeFramedCore(t, func(f *fakeFramedCore) {
		// hello advertises automatic_input, but terminal.attach path returns false.
		f.attachAutoInput = false
	})

	cli := NewClient(NewUnixTransport(fc.sockPath))
	stream, err := cli.Attach(context.Background(), AttachParams{Terminal: "t1", Cols: 80, Rows: 24})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if stream.AutomaticInput() {
		t.Fatal("AutomaticInput must require BOTH hello and attach confirmation")
	}
	if err := stream.SendAutomaticInput([]byte("\x1b[1;1R")); err != nil {
		t.Fatalf("SendAutomaticInput: %v", err)
	}
	_ = stream.Close()
	fc.waitServeDone(t)

	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.receivedInputs) != 1 || fc.receivedInputs[0].kind != FrameData {
		t.Fatalf("expected fallback to FrameData, got %+v", fc.receivedInputs)
	}
}

func TestAttachObserve_ResizeBeforePaintAndWriteGuards(t *testing.T) {
	fc := startFakeFramedCore(t, func(f *fakeFramedCore) {
		f.onAttached = func(conn net.Conn, ch uint32, _ AttachParams) {
			var rb [4]byte
			binary.LittleEndian.PutUint16(rb[0:2], 120)
			binary.LittleEndian.PutUint16(rb[2:4], 40)
			_ = writeFrame(conn, ch, FrameResize, rb[:])
			_ = writeFrame(conn, ch, FrameData, []byte("\x18\x1b[2Jobserver paint"))
			_ = writeFrame(conn, ch, FrameClose, []byte(`{"reason":"exited","exit_code":0,"signal":null}`))
		}
	})

	cli := NewClient(NewUnixTransport(fc.sockPath))
	stream, err := cli.Attach(context.Background(), AttachParams{
		Terminal:            "t2",
		Cols:                40,
		Rows:                12,
		Observe:             true,
		ResizeNotifications: true,
	})
	if err != nil {
		t.Fatalf("Attach observe: %v", err)
	}
	defer stream.Close()

	if !stream.Observe() || !stream.ResizeNotifications() {
		t.Fatalf("unexpected observe flags: observe=%v resizeNotif=%v", stream.Observe(), stream.ResizeNotifications())
	}

	// Observe stream must fail closed on all mutations.
	if !errors.Is(stream.SendInput([]byte("x")), ErrObserveOnly) {
		t.Fatal("SendInput must reject observe stream")
	}
	if !errors.Is(stream.SendAutomaticInput([]byte("x")), ErrObserveOnly) {
		t.Fatal("SendAutomaticInput must reject observe stream")
	}
	if !errors.Is(stream.Resize(50, 20), ErrObserveOnly) {
		t.Fatal("Resize must reject observe stream")
	}
	if !errors.Is(stream.Focus(true), ErrObserveOnly) {
		t.Fatal("Focus must reject observe stream")
	}

	ev1 := <-stream.Events()
	ev2 := <-stream.Events()
	ev3 := <-stream.Events()
	if ev1.Kind != AttachEventResize || ev1.Cols != 120 || ev1.Rows != 40 {
		t.Fatalf("ev1 = %+v, want Resize 120x40", ev1)
	}
	if ev2.Kind != AttachEventData || string(ev2.Data) != "\x18\x1b[2Jobserver paint" {
		t.Fatalf("ev2 = %+v, want Data", ev2)
	}
	if ev3.Kind != AttachEventClose || ev3.CloseReason == nil || ev3.CloseReason.Reason != "exited" || ev3.CloseReason.ExitCode == nil || *ev3.CloseReason.ExitCode != 0 {
		t.Fatalf("ev3 = %+v, want Close exited(0)", ev3)
	}
}

func TestAttachCloseDoesNotDeadlockWhenEventsBufferFull(t *testing.T) {
	fc := startFakeFramedCore(t, func(f *fakeFramedCore) {
		f.onAttached = func(conn net.Conn, ch uint32, _ AttachParams) {
			for i := 0; i < attachEventBufferSize+20; i++ {
				if err := writeFrame(conn, ch, FrameData, []byte("chunk")); err != nil {
					return
				}
			}
		}
	})

	cli := NewClient(NewUnixTransport(fc.sockPath))
	stream, err := cli.Attach(context.Background(), AttachParams{Terminal: "t3", Cols: 80, Rows: 24, Observe: true})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	// Give readLoop time to fill the channel completely without draining it.
	time.Sleep(50 * time.Millisecond)

	done := make(chan struct{})
	go func() {
		_ = stream.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("AttachStream.Close deadlocked with full events channel")
	}
}
