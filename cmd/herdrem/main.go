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
	"strings"
	"syscall"
	"time"

	"herdrem/internal/config"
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

	logger.Info("starting Herdrem", "addr", cfg.Addr(), "web", cfg.Web, "tunnel", cfg.Tunnel, "data_dir", cfg.DataDir)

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

	// Herdr client — real CLI when available, fake otherwise (dev).
	// In production (--require-herdr), a missing CLI is a fatal error so
	// the relay doesn't silently serve fake data.
	var client herdr.Client
	if cli, err := herdr.NewCLIClient(cfg.HerdrBin, logger); err != nil {
		if cfg.RequireHerdr {
			logger.Error("herdr CLI unavailable and --require-herdr is set (refusing to start with fake client)",
				"err", err, "hint", "install herdr and set HERDR_BIN, or remove --require-herdr for dev mode")
			os.Exit(1)
		}
		logger.Warn("herdr CLI unavailable, using fake client", "err", err)
		client = &herdr.FakeClient{}
	} else {
		logger.Info("using herdr CLI", "bin", cfg.HerdrBin, "hosts", cfg.Hosts())
		client = cli
	}

	// herdr version gate: every configured host must run herdr >= 0.9
	// (protocol >= 22) — the relay depends on `api snapshot` and
	// AgentInfo.state_change_seq. A host that answers with an insufficient
	// version is a hard failure; an unreachable host is a WARN (transient —
	// the poll loop keeps retrying it, and the snapshot path enforces the
	// protocol floor on every successful response anyway).
	for _, host := range cfg.Hosts() {
		st, err := client.ServerStatus(context.Background(), host)
		if err != nil {
			logger.Warn("herdr status probe failed; will retry in poll loop", "host", host, "err", err)
			continue
		}
		if !st.Running {
			logger.Warn("herdr server not running on host; will retry in poll loop", "host", host)
			continue
		}
		logger.Info("herdr server", "host", host, "version", st.Version, "protocol", st.Protocol, "socket", st.Socket)
		if st.Protocol < herdr.MinProtocol || (st.Compatible != nil && !*st.Compatible) {
			logger.Error("herdr >= 0.9 (protocol >= 22) is required",
				"host", host, "version", st.Version, "protocol", st.Protocol)
			os.Exit(1)
		}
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

	// Poller (per-host + kinds filter; also serves as the pane router)
	poller := poll.New(client, cfg.Hosts(), cfg.Kinds(), h, logger, 0)
	poller.SetStatePath(cfg.DataDir + "/poller_state.json")
	// Push the persisted timing prefs into the poller now and on every later
	// prefs_set — the loop retunes itself without a restart.
	applyTiming := func(p store.Prefs) {
		poller.SetTiming(p)
	}
	if prefsStore != nil {
		applyTiming(prefsStore.Get())
		prefsStore.SetOnChange(applyTiming)
	}
	// Trigger an immediate poll only after the hub has registered the client —
	// triggering earlier races registration and observes zero connected
	// clients, so catch-up enrichment would still be skipped for a cycle.
	h.SetOnConnect(func() {
		poller.OnClientConnect()
		poller.TriggerPoll()
	})

	// File service (sandboxed reads/listings; roots from the poller's panes)
	fileSvc := service.NewFileService(poller.CwdRoots, logger)
	fileSvc.SetAllowedHosts(cfg.Hosts())
	fileSvc.SetGitWriteHook(poller.InvalidateGitPath)
	poller.SetFileService(fileSvc)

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

	// Service (command dispatch; poller routes commands to the right host)
	svc := service.New(client, poller, todoStore, prefsStore, fileSvc, h, logger)
	if historyStore != nil {
		svc.SetHistory(historyStore)
	}
	svc.SetContentSubscriber(poller)
	svc.SetAllowedHosts(cfg.Hosts())

	// Web Push is off until a browser on a stable origin turns it on.
	// Status transitions from the poller (events or the snapshot fallback)
	// are the only trigger.
	var pushNote *webpush.Notifier
	if wp, err := store.OpenWebPush(cfg.DataDir + "/webpush.json"); err != nil {
		logger.Error("webpush store", "err", err)
	} else {
		pushNote = webpush.NewNotifier(wp, func(host, id string) (herdr.Pane, bool) {
			if host == "" {
				host = "local"
			}
			for _, pane := range poller.Snapshot() {
				paneHost := pane.Host
				if paneHost == "" {
					paneHost = "local"
				}
				if paneHost == host && pane.PaneID == id {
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
		poller.SetStatusWatcher(pushNote.OnTransition)
	}

	// HTTP server
	srv := httpserver.New(cfg, h, client, todoStore, svc, fileSvc, poller, staticFS, logger)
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

	// Start poller
	go poller.Run(ctx)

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
