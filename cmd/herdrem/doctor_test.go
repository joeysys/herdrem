package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"herdrem/internal/coreclient"
)

// fakeHerdr writes an executable stub that answers ServerStatus's
// `status server --json` call with the given JSON.
func fakeHerdr(t *testing.T, json string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "herdr")
	script := "#!/bin/sh\nprintf '%s' '" + json + "'\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// doctorEnv isolates the test from the real data dir and env file: a temp
// data dir means DefaultEnvFilePath points at a nonexistent file, and
// explicit env always wins over file values anyway.
func doctorEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HERDREM_DATA_DIR", t.TempDir())
	t.Setenv("HERDREM_BIND", "127.0.0.1")
	t.Setenv("HERDREM_TOKEN", "")
	t.Setenv("HERDR_REMOTES", "")
	t.Setenv("HERDREM_BACKENDS", "")
	t.Setenv("HERDREM_CORE_SOCKET", "")
	t.Setenv("HERDREM_CORE_INSTANCES", "")
}

func TestDoctor_MissingHerdrFails(t *testing.T) {
	doctorEnv(t)
	t.Setenv("HERDR_BIN", filepath.Join(t.TempDir(), "no-such-herdr"))
	var out bytes.Buffer
	code := runDoctor(nil, &out)
	if code != 1 {
		t.Fatalf("exit = %d, want 1; out:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "FAIL  herdr binary") {
		t.Errorf("no FAIL line for herdr binary; out:\n%s", out.String())
	}
}

func TestDoctor_NonLoopbackWithoutTokenFails(t *testing.T) {
	doctorEnv(t)
	t.Setenv("HERDR_BIN", fakeHerdr(t, `{"running":true,"version":"0.9.3","protocol":22}`))
	t.Setenv("HERDREM_BIND", "0.0.0.0")
	var out bytes.Buffer
	code := runDoctor(nil, &out)
	if code != 1 {
		t.Fatalf("exit = %d, want 1; out:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "FAIL  relay auth") {
		t.Errorf("no FAIL line for relay auth; out:\n%s", out.String())
	}
	if strings.Contains(out.String(), "FAIL  herdr") {
		t.Errorf("herdr checks should pass with the stub; out:\n%s", out.String())
	}
}

func TestDoctor_OldHerdrFails(t *testing.T) {
	doctorEnv(t)
	t.Setenv("HERDR_BIN", fakeHerdr(t, `{"running":true,"version":"0.8.0","protocol":21}`))
	var out bytes.Buffer
	code := runDoctor(nil, &out)
	if code != 1 {
		t.Fatalf("exit = %d, want 1; out:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "FAIL  herdr server (local)") {
		t.Errorf("no FAIL line for old herdr; out:\n%s", out.String())
	}
}

func TestDoctor_HealthySetupPasses(t *testing.T) {
	doctorEnv(t)
	t.Setenv("HERDR_BIN", fakeHerdr(t, `{"running":true,"version":"0.9.3","protocol":22}`))
	var out bytes.Buffer
	code := runDoctor(nil, &out)
	if code != 0 {
		t.Fatalf("exit = %d, want 0; out:\n%s", code, out.String())
	}
	if strings.Contains(out.String(), "FAIL") {
		t.Errorf("unexpected FAIL; out:\n%s", out.String())
	}
}

func startFakeCoreSocket(t *testing.T, hello coreclient.HelloResult) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "hc.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				r := bufio.NewReader(conn)
				for {
					line, err := r.ReadBytes('\n')
					if err != nil {
						return
					}
					var req struct {
						ID     uint64 `json:"id"`
						Method string `json:"method"`
					}
					if json.Unmarshal(line, &req) != nil {
						return
					}
					var res any
					switch req.Method {
					case "hello":
						res = hello
					case "server.status":
						res = coreclient.StatusResult{Core: hello.Core, Version: hello.Version, Live: 2}
					}
					b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
					_, _ = conn.Write(append(b, '\n'))
				}
			}(c)
		}
	}()
	return sock
}

func TestDoctor_CoreOnlySkipsTUIAndPasses(t *testing.T) {
	doctorEnv(t)
	t.Setenv("HERDREM_BACKENDS", "core")
	t.Setenv("HERDR_BIN", filepath.Join(t.TempDir(), "missing-herdr"))
	sock := startFakeCoreSocket(t, coreclient.HelloResult{
		Core:       coreclient.CoreInfo{ID: "c1", Name: "localbox"},
		Version:    "0.1.21",
		Generation: 1,
		Methods:    append([]string{"hello", "server.status"}, coreclient.RequiredMethods...),
	})
	t.Setenv("HERDREM_CORE_SOCKET", sock)

	var out bytes.Buffer
	code := runDoctor(nil, &out)
	if code != 0 {
		t.Fatalf("exit = %d, want 0; out:\n%s", code, out.String())
	}
	if strings.Contains(out.String(), "herdr binary") {
		t.Errorf("core-only doctor must skip TUI herdr binary check; out:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "PASS  herdr-core (local)") {
		t.Errorf("expected PASS for herdr-core; out:\n%s", out.String())
	}
}

func TestDoctor_CoreIncompatibleFailsAndOfflineWarns(t *testing.T) {
	doctorEnv(t)
	t.Setenv("HERDREM_BACKENDS", "core")
	t.Setenv("HERDREM_CORE_SOCKET", filepath.Join(t.TempDir(), "offline.sock"))

	var out bytes.Buffer
	code := runDoctor(nil, &out)
	if code != 0 {
		t.Fatalf("offline core should WARN (exit 0), got %d; out:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "WARN  herdr-core (local)") {
		t.Errorf("expected WARN for offline core; out:\n%s", out.String())
	}

	// Now incompatible Core (missing methods) -> FAIL
	badSock := startFakeCoreSocket(t, coreclient.HelloResult{
		Core:       coreclient.CoreInfo{ID: "c2", Name: "oldbox"},
		Version:    "0.1.0",
		Generation: 1,
		Methods:    []string{"hello"},
	})
	t.Setenv("HERDREM_CORE_SOCKET", badSock)
	out.Reset()
	code = runDoctor(nil, &out)
	if code != 1 {
		t.Fatalf("incompatible core should FAIL (exit 1), got %d; out:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "FAIL  herdr-core (local)") {
		t.Errorf("expected FAIL for incompatible core; out:\n%s", out.String())
	}
}
