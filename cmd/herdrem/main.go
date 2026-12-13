package main

import (
	"context"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"herdrem/internal/config"
	"herdrem/internal/coreclient"
	"herdrem/internal/herdr"
	"herdrem/internal/httpserver"
	"herdrem/internal/hub"
	"herdrem/internal/poll"
	"herdrem/internal/protocol"
	"herdrem/internal/service"
	"herdrem/internal/store"
	"herdrem/internal/webpush"
	webdist "herdrem/webdist"
)

func main() {
	// Skip subcommand "serve" if present — flag.Parse stops at first non-flag arg
	var subcmd string
	rawArgs := os.Args[1:]
	if len(rawArgs) > 0 && !strings.HasPrefix(rawArgs[0], "-") {
		if rawArgs[0] == "doctor" {
			os.Exit(runDoctor(rawArgs[1:], os.Stdout))
		}
		subcmd = rawArgs[0]
		os.Args = append(os.Args[:1], rawArgs[1:]...)
	}
	_ = subcmd // "serve" is the default/only serve-mode command for now

	// Flags
	web := flag.Bool("web", false, "serve embedded SPA")
	tunnel := flag.Bool("tunnel", false, "launch cloudflared quick tunnel")
	requireHerdr := flag.Bool("require-herdr", false, "exit instead of falling back to fake client when herdr CLI is unavailable (production)")
	staticDir := flag.String("static", "", "override embedded static dir (debug)")
	envFile := flag.String("env-file", "", "load config env vars from this file (default "+config.DefaultEnvFilePath()+" when present)")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	// Dotenv-style: the file fills only variables not already in the process
	// environment, so real env (and systemd Environment=) always wins.
	loadedEnv, err := config.LoadEnvFile(*envFile, *envFile != "")
	if err != nil {
		logger.Error("env file", "err", err)
		os.Exit(1)
	}
	if loadedEnv != "" {
		logger.Info("loaded env file", "path", loadedEnv)
	}

	cfg := config.FromEnv()
	if *staticDir != "" {
		cfg.StaticDir = *staticDir
	}
	cfg.Web = *web
	cfg.Tunnel = *tunnel
	cfg.RequireHerdr = *requireHerdr

	tuiEnabled, coreEnabled, err := cfg.ValidateBackends()
	if err != nil {
		logger.Error("backend configuration error", "err", err)
		os.Exit(1)
	}

	logger.Info("starting Herdrem", "addr", cfg.Addr(), "web", cfg.Web, "tunnel", cfg.Tunnel, "data_dir", cfg.DataDir, "tui", tuiEnabled, "core", coreEnabled)

	// --tunnel requires a token — never expose an unauthenticated relay to the public internet
	if cfg.Tunnel && cfg.Token == "" {
		logger.Error("--tunnel requires HERDREM_TOKEN to be set (refusing to expose unauthenticated relay)")
		os.Exit(1)
	}

	// Fail-closed: a non-loopback bind without a token exposes an unauthenticated
	// relay (WS, terminal input, approvals, file/command access) to the network.
	if !cfg.IsLoopbackBind() && cfg.Token == "" {
		logger.Error("HERDREM_TOKEN is required when binding to a non-loopback address (refusing to expose unauthenticated relay)",
			"bind", cfg.Bind, "hint", "set HERDREM_BIND=127.0.0.1 for local-only, or set HERDREM_TOKEN")
		os.Exit(1)
	}

	// Relay auth failures return 401 with no IP lockout — brute-force
	// resistance rests entirely on token entropy. A short token is
	// online-guessable; push operators toward a generated one.
	if len(cfg.Token) > 0 && len(cfg.Token) < 16 {
		logger.Warn("HERDREM_TOKEN is short; relay auth has no failure lockout so a weak token can be guessed online",
			"hint", "generate one with: openssl rand -hex 16")
	}

	// Ensure data dir exists, owner-only: it holds session state and cached
	// pane data that other local users should not read. Chmod as well so a
	// directory created by an older release gets tightened too.
	_ = os.MkdirAll(cfg.DataDir, 0o700)
	_ = os.Chmod(cfg.DataDir, 0o700)

	// Stores
	todoStore, err := store.New(cfg.DataDir + "/todo.json")
	if err != nil {
		logger.Error("todo store init", "err", err)
	}
	prefsStore, err := store.NewPrefsStore(cfg.DataDir + "/prefs.json")
	if err != nil {
		logger.Error("prefs store init", "err", err)
	}
	historyStore, err := store.NewHistoryStore(cfg.DataDir + "/history.json")
	if err != nil {
		logger.Error("history store init", "err", err)
		historyStore = nil // clients fall back to browser-local history
	}

	// Hub
	h := hub.New(logger)

	// Optional TUI backend (skipped completely in core-only mode).
	var client herdr.Client
	var poller *poll.Poller
	var activeHosts []string
	if tuiEnabled {
		// Herdr client — real CLI when available, fake otherwise (dev).
		// In production (--require-herdr), a missing CLI is a fatal error so
		// the relay doesn't silently serve fake data.
		if cli, err := herdr.NewCLIClient(cfg.HerdrBin, logger); err != nil {
			if cfg.RequireHerdr {
				logger.Error("herdr CLI unavailable and --require-herdr is set (refusing to start with fake client)",
					"err", err, "hint", "install herdr and set HERDR_BIN, or remove --require-herdr for dev mode")
				os.Exit(1)
			}
			if coreEnabled {
				// Dual-backend mode: isolate missing TUI CLI rather than serving fake TUI data alongside real Core.
				logger.Warn("herdr CLI unavailable; TUI source disabled while Core backend remains active", "err", err)
			} else {
				logger.Warn("herdr CLI unavailable, using fake client", "err", err)
				client = &herdr.FakeClient{}
			}
		} else {
			logger.Info("using herdr CLI", "bin", cfg.HerdrBin, "hosts", cfg.Hosts())
			client = cli
		}

		// herdr version gate: every configured host must run herdr >= 0.9
		// (protocol >= 22). In TUI-only mode an incompatible host exits startup;
		// when Core is also enabled, incompatible TUI hosts are logged and skipped
		// so Core sessions stay available.
		if client != nil {
			for _, host := range cfg.Hosts() {
				st, err := client.ServerStatus(context.Background(), host)
				if err != nil {
					logger.Warn("herdr status probe failed; will retry in poll loop", "host", host, "err", err)
					activeHosts = append(activeHosts, host)
					continue
				}
				if !st.Running {
					logger.Warn("herdr server not running on host; will retry in poll loop", "host", host)
					activeHosts = append(activeHosts, host)
					continue
				}
				logger.Info("herdr server", "host", host, "version", st.Version, "protocol", st.Protocol, "socket", st.Socket)
				if st.Protocol < herdr.MinProtocol || (st.Compatible != nil && !*st.Compatible) {
					if !coreEnabled {
						logger.Error("herdr >= 0.9 (protocol >= 22) is required",
							"host", host, "version", st.Version, "protocol", st.Protocol)
						os.Exit(1)
					}
					logger.Error("herdr TUI host incompatible; isolating host while other sources continue",
						"host", host, "version", st.Version, "protocol", st.Protocol)
					continue
				}
				activeHosts = append(activeHosts, host)
			}
			if len(activeHosts) == 0 {
				client = nil
			} else {
				poller = poll.New(client, activeHosts, cfg.Kinds(), h, logger, 0)
				poller.SetStatePath(cfg.DataDir + "/poller_state.json")
				applyTiming := func(p store.Prefs) {
					poller.SetTiming(p)
				}
				if prefsStore != nil {
					applyTiming(prefsStore.Get())
					prefsStore.SetOnChange(applyTiming)
				}
				h.SetOnConnect(func() {
					poller.OnClientConnect()
					poller.TriggerPoll()
				})
			}
		}
	}

	// Optional herdr-core backend.
	var coreMgr *coreclient.Manager
	if coreEnabled {
		coreMgr = buildCoreManager(cfg, logger)
		if cfg.DataDir != "" {
			coreMgr.SetStatePath(filepath.Join(cfg.DataDir, "core_read_state.json"))
		}
		coreMgr.SetOnChange(func() {
			sessions, sources, spaces, rev := coreMgr.SnapshotWithRev()
			h.BroadcastJSON(protocol.CoreSessionsSnapshot{
				Type:     "core_sessions",
				Sessions: sessions,
				Sources:  sources,
				Spaces:   spaces,
				Rev:      rev,
			})
		})
	}

	// Optional pprof endpoint on a dedicated loopback listener. Off by default;
	// must never share the public-facing mux (the relay can be exposed via
	// tunnel, and pprof leaks memory contents and enables profiling DoS).
	// startPprof binds synchronously: a bad address or occupied port fails
	// startup rather than silently leaving a configured endpoint dead.
	var pprofSrv *http.Server
	if cfg.PPROFAddr != "" {
		var err error
		pprofSrv, err = startPprof(cfg.PPROFAddr, logger)
		if err != nil {
			logger.Error("pprof setup failed", "err", err)
			os.Exit(1)
		}
	}

	// File service (sandboxed reads/listings; merges authorized roots from TUI poller + Core manager)
	fileRoots := func(host string) []string {
		var out []string
		seen := make(map[string]bool)
		add := func(roots []string) {
			for _, r := range roots {
				if r != "" && !seen[r] {
					seen[r] = true
					out = append(out, r)
				}
			}
		}
		if poller != nil {
			add(poller.CwdRoots(host))
		}
		if coreMgr != nil {
			add(coreMgr.CwdRoots(host))
		}
		return out
	}
	fileAllowedHosts := mergeAllowedHosts(tuiEnabled, activeHosts, coreMgr)
	fileSvc := service.NewFileService(fileRoots, logger)
	fileSvc.SetScopedRoots(func(host string) []service.ScopedRoot {
		var out []service.ScopedRoot
		if poller != nil {
			for _, r := range poller.CwdRoots(host) {
				if r != "" {
					out = append(out, service.ScopedRoot{Path: r})
				}
			}
		}
		if coreMgr != nil {
			for _, cr := range coreMgr.ScopedCwdRoots(host) {
				if cr.Path != "" {
					out = append(out, service.ScopedRoot{
						Path:          cr.Path,
						ApprovedRoots: cr.ApprovedRoots,
					})
				}
			}
		}
		return out
	})
	fileSvc.SetAllowedHosts(fileAllowedHosts)
	if poller != nil || coreMgr != nil {
		fileSvc.SetGitWriteHook(func(host, dir string) {
			if poller != nil {
				poller.InvalidateGitPath(host, dir)
			}
			if coreMgr != nil {
				coreMgr.InvalidateGitPath(host, dir)
			}
		})
	}
	if poller != nil {
		poller.SetFileService(fileSvc)
	}

	// Static FS
	var staticFS fs.FS
	if cfg.Web {
		if cfg.StaticDir != "" {
			staticFS = os.DirFS(cfg.StaticDir)
			logger.Info("using static dir override", "path", cfg.StaticDir)
		} else {
			staticFS, err = fs.Sub(webdist.All, ".")
			if err != nil {
				logger.Error("embed static", "err", err)
			} else {
				logger.Info("serving embedded web")
			}
		}
	}

	// Service (command dispatch; poller routes TUI commands, coreMgr routes Core sessions)
	var paneRouter herdr.PaneRouter
	if poller != nil {
		paneRouter = poller
	}
	svc := service.New(client, paneRouter, todoStore, prefsStore, fileSvc, h, logger)
	if historyStore != nil {
		svc.SetHistory(historyStore)
	}
	if poller != nil {
		svc.SetContentSubscriber(poller)
	}
	if coreMgr != nil {
		svc.SetCoreManager(coreMgr)
	}
	// TUI command execution allowlist stays strictly scoped to TUI hosts;
	// Core File/Git host mappings (HERDREM_CORE_HOST_MAP) must never expand
	// TUI pane/session/worktree SSH authorization.
	if tuiEnabled {
		svc.SetAllowedHosts(activeHosts)
	}

	// Web Push is off until a browser on a stable origin turns it on.
	var pushNote *webpush.Notifier
	if wp, err := store.OpenWebPush(cfg.DataDir + "/webpush.json"); err != nil {
		logger.Error("webpush store", "err", err)
	} else {
		pushNote = webpush.NewNotifier(wp, func(host, id string) (herdr.Pane, bool) {
			if poller == nil {
				return herdr.Pane{}, false
			}
			want := host
			if want == "" {
				want = "local"
			}
			for _, pane := range poller.Snapshot() {
				got := pane.Host
				if got == "" {
					got = "local"
				}
				if pane.PaneID == id && got == want {
					return pane, true
				}
			}
			return herdr.Pane{}, false
		}, logger)
		if cfg.WebPushProxy != "" {
			if err := pushNote.SetProxy(cfg.WebPushProxy); err != nil {
				// A bad proxy value must not fail open to direct sends;
				// same contract as HERDREM_PPROF_ADDR / HERDREM_PORT.
				logger.Error("HERDREM_WEBPUSH_PROXY", "err", err)
				os.Exit(1)
			}
		}
	}

	if poller != nil && pushNote != nil {
		poller.SetStatusWatcher(pushNote.OnTransition)
	}

	// HTTP server (pass typed nil guard so paneSnapshotter interface is truly nil when poller is disabled)
	var srv *httpserver.Server
	if poller != nil {
		srv = httpserver.New(cfg, h, client, todoStore, svc, fileSvc, poller, staticFS, logger)
	} else {
		srv = httpserver.New(cfg, h, client, todoStore, svc, fileSvc, nil, staticFS, logger)
	}
	srv.SetWebPush(pushNote)
	portInt, err := cfg.ParsePort()
	if err != nil {
		logger.Error("invalid port", "port", cfg.Port, "err", err)
		os.Exit(1)
	}

	// Tunnel Service for dynamic port forwarding
	tunnelSvc := service.NewTunnelService(portInt, func(info protocol.TunnelInfo) {
		h.BroadcastJSON(protocol.TunnelUpdated{Type: "tunnel_updated", Tunnel: info})
	}, logger)
	tunnelSvc.SetPolicy(service.TunnelPolicy{
		AllowedPorts: cfg.AllowedTunnelPorts(),
		AllowDirect:  cfg.AllowDirectTunnel,
		MaxActive:    cfg.MaxTunnels(),
	})
	svc.SetTunnels(tunnelSvc)
	srv.SetTunnels(tunnelSvc)

	// ReadHeaderTimeout blunts Slowloris on an exposed relay; ReadTimeout is
	// intentionally unset — /ws hijacks its connection and preview/tunnel
	// responses can be long-lived. IdleTimeout reaps abandoned keep-alives.
	httpSrv := &http.Server{
		Addr:              cfg.Addr(),
		Handler:           srv.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Context for graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start hub
	go h.Run(ctx)

	// Start enabled backend loops
	if poller != nil {
		go poller.Run(ctx)
	}
	var coreDone chan struct{}
	if coreMgr != nil {
		coreDone = make(chan struct{})
		go func() {
			defer close(coreDone)
			coreMgr.Run(ctx)
		}()
	}

	// Tunnel error channel — if --tunnel is requested and cloudflared fails, cancel server
	tunnelErrCh := make(chan error, 1)
	if cfg.Tunnel {
		go startTunnel(ctx, cfg.Port, logger, tunnelErrCh)
	}

	// HTTP server error channel — listen failure must exit non-zero
	httpErrCh := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", cfg.Addr())
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			httpErrCh <- err
		}
	}()

	// Wait for signal, HTTP error, or tunnel error
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	exitCode := 0
	select {
	case <-sigCh:
		logger.Info("shutting down (signal)…")
	case err := <-httpErrCh:
		logger.Error("http server fatal error", "err", err)
		exitCode = 1
	case err := <-tunnelErrCh:
		logger.Error("tunnel fatal error", "err", err)
		exitCode = 1
	}
	cancel()
	if coreDone != nil {
		select {
		case <-coreDone:
		case <-time.After(5 * time.Second):
			logger.Warn("timed out waiting for Core subscriptions to close")
		}
	}
	_ = httpSrv.Shutdown(context.Background())
	if pprofSrv != nil {
		_ = pprofSrv.Shutdown(context.Background())
	}
	tunnelSvc.Shutdown() // terminate all cloudflared processes on exit
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

// startPprof serves net/http/pprof handlers on a dedicated loopback listener.
// addr must be loopback-only; anything else is rejected at startup because
// exposing pprof would leak memory contents and allow profiling DoS. The
// listener is bound synchronously so a bad port/address is a startup error,
// not a silent async failure. The returned server is retained by the caller
// for graceful shutdown.
func startPprof(addr string, logger *slog.Logger) (*http.Server, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid HERDREM_PPROF_ADDR %q: %w", addr, err)
	}
	h := strings.Trim(host, "[]")
	if h != "localhost" && !net.ParseIP(h).IsLoopback() {
		return nil, fmt.Errorf("HERDREM_PPROF_ADDR must be a loopback address (got %q)", addr)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("pprof listen on %q: %w", addr, err)
	}
	go func() {
		logger.Info("pprof listening (loopback only)", "addr", addr)
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			logger.Error("pprof server failed", "err", err)
		}
	}()
	return srv, nil
}

// startTunnel launches cloudflared quick tunnel and prints the wss:// URL.
// On failure (cloudflared missing or exits), sends error to errCh so main can exit.
func startTunnel(ctx context.Context, port string, logger *slog.Logger, errCh chan<- error) {
	if _, err := exec.LookPath("cloudflared"); err != nil {
		logger.Error("cloudflared not found in PATH",
			"hint", "install: https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/downloads/")
		errCh <- fmt.Errorf("cloudflared not found: %w", err)
		return
	}
	cmd := exec.CommandContext(ctx, "cloudflared", "tunnel", "--url", "http://localhost:"+port)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	logger.Info("starting cloudflared quick tunnel")
	if err := cmd.Run(); err != nil {
		logger.Error("cloudflared exited", "err", err)
		errCh <- fmt.Errorf("cloudflared exited: %w", err)
	}
}

func buildCoreClient(ic config.CoreInstanceConfig) *coreclient.Client {
	if ic.StdioCmd != "" {
		return coreclient.NewClient(coreclient.NewStdioTransport(ic.StdioCmd, false))
	}
	return coreclient.NewClient(coreclient.NewUnixTransport(ic.Socket))
}

func buildCoreManager(cfg config.Config, logger *slog.Logger) *coreclient.Manager {
	roots := cfg.CoreAllowedRoots()
	hostMap := cfg.CoreMachineHostMap()
	var instances []*coreclient.Instance
	for _, ic := range cfg.CoreConfigs() {
		cli := buildCoreClient(ic)
		logger.Info("configuring herdr-core instance", "id", ic.ID, "address", cli.Transport().Address())
		instances = append(instances, coreclient.NewInstance(coreclient.InstanceOptions{
			ID:             ic.ID,
			Client:         cli,
			AllowedRoots:   roots,
			MachineHostMap: hostMap,
			Logger:         logger,
		}))
	}
	return coreclient.NewManager(instances)
}

func mergeAllowedHosts(tuiEnabled bool, tuiHosts []string, coreMgr *coreclient.Manager) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(list []string) {
		for _, h := range list {
			if h != "" && !seen[h] {
				seen[h] = true
				out = append(out, h)
			}
		}
	}
	if tuiEnabled {
		add(tuiHosts)
	}
	if coreMgr != nil {
		add(coreMgr.AllowedHosts())
	}
	return out
}
