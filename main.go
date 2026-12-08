// Command agentctl is a local control center for AI agents running on this
// machine: coding-agent CLIs, MCP servers, self-reporting platform agents and
// any other process talking to a model API.
package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"github.com/ntkumar/agentctl/internal/classify"
	"github.com/ntkumar/agentctl/internal/config"
	"github.com/ntkumar/agentctl/internal/monitor"
	"github.com/ntkumar/agentctl/internal/netwatch"
	"github.com/ntkumar/agentctl/internal/openshell"
	"github.com/ntkumar/agentctl/internal/pricing"
	"github.com/ntkumar/agentctl/internal/server"
	"github.com/ntkumar/agentctl/internal/usage"
)

//go:embed web
var webFS embed.FS

var version = "dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "agentctl:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cmd := "serve"
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		cmd, args = args[0], args[1:]
	}
	if cmd == "version" {
		fmt.Println(version)
		return nil
	}
	dir, err := config.Dir()
	if err != nil {
		return err
	}
	fsys := flag.NewFlagSet("agentctl "+cmd, flag.ContinueOnError)
	cfgPath := fsys.String("config", filepath.Join(dir, "config.json"), "config file")
	tokenPath := fsys.String("token-file", filepath.Join(dir, "token"), "API token file (created 0600 if missing)")
	addr := fsys.String("addr", "", "listen address (default from config, 127.0.0.1:7777)")
	procRoot := fsys.String("proc", "/proc", "procfs mount (Linux only)")
	noNet := fsys.Bool("no-net", false, "disable network-based LLM detection")
	verbose := fsys.Bool("v", false, "debug logging")
	if err := fsys.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if *addr != "" {
		cfg.Addr = *addr
	}
	token, err := config.LoadOrCreateToken(*tokenPath)
	if err != nil {
		return err
	}
	url := "http://" + cfg.Addr + "/#token=" + token

	switch cmd {
	case "url":
		fmt.Println(url)
		return nil
	case "serve":
	default:
		return fmt.Errorf("unknown command %q (serve | url | version)", cmd)
	}

	lvl := slog.LevelInfo
	if *verbose {
		lvl = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))

	if err := requireLoopback(cfg.Addr); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var nw *netwatch.Watcher
	if !*noNet && runtime.GOOS != "windows" { // no socket attribution without process discovery
		ports := netwatch.DefaultLocalPorts()
		for k, v := range cfg.LocalModelPorts {
			p, err := strconv.Atoi(k)
			if err != nil || p <= 0 || p > 65535 {
				return fmt.Errorf("config: bad local_model_ports key %q", k)
			}
			ports[p] = v
		}
		nw = netwatch.New(*procRoot, append(netwatch.DefaultEndpoints(), cfg.LLMEndpoints...), ports)
		go nw.RunResolver(ctx, 5*time.Minute)
	}

	// Listening first means a second daemon on this address stops here, before it
	// can rewrite the running one's usage history.
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }()

	// Reporting agents leave no transcript, so what their reports add is saved here.
	var reports *usage.Recorder
	var onReport func(monitor.ReportSample)
	if r, err := usage.OpenRecorder(filepath.Join(dir, "usage-reports.jsonl"), pricing.NewTable(cfg.Pricing), log); err != nil {
		log.Warn("usage history for reporting agents is off", "err", err)
	} else {
		reports = r
		onReport = func(s monitor.ReportSample) { r.Record(usage.Sample(s)) }
	}

	var sandboxes monitor.SandboxLister
	var sandboxEvery time.Duration
	var sandboxNamespace string
	var sandboxLogs monitor.LogFollower
	if o := cfg.OpenShell; o != nil {
		if runtime.GOOS == "linux" {
			sandboxes, sandboxEvery = openshell.New(openshell.Command(o.CLI, o.Env)), o.Interval.Duration
			sandboxNamespace = o.Namespace
			sandboxLogs = openshell.NewLogs(o.CLI, o.Env)
		} else {
			log.Warn("config: openshell is only supported on Linux; ignoring it")
		}
	}

	hub := monitor.NewHub(2000)
	mon, err := monitor.New(monitor.Options{
		Sandboxes:        sandboxes,
		SandboxInterval:  sandboxEvery,
		SandboxNamespace: sandboxNamespace,
		SandboxLogs:      sandboxLogs,
		OnReport:         onReport,
		ProcRoot:         *procRoot,
		Home:             home,
		Interval:         cfg.Interval.Duration,
		Classifier:       classify.New(cfg.AgentRules),
		Net:              nw,
		Prices:           pricing.NewTable(cfg.Pricing),
		IgnoreComms:      cfg.IgnoreComms,
		ExitedRetention:  cfg.ExitedRetention.Duration,
		ReportTimeout:    cfg.ReportTimeout.Duration,
		Hub:              hub,
		Log:              log,
	})
	if err != nil {
		return err
	}
	monDone := make(chan struct{})
	go func() { defer close(monDone); mon.Run(ctx) }()
	defer func() { // let it stop the processes it started
		stop()
		select {
		case <-monDone:
		case <-time.After(3 * time.Second):
		}
	}()

	ui, err := fs.Sub(webFS, "web")
	if err != nil {
		return err
	}
	api := server.New(mon, hub, token, ui, log)
	api.SetUsage(usage.New(usage.Options{Home: home, Prices: pricing.NewTable(cfg.Pricing), Log: log, Reports: reports}))
	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           api.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx }, // ends SSE streams on shutdown
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: /api/v1/stream is long-lived.
	}
	log.Info("agentctl listening", "addr", ln.Addr().String(), "version", version)
	fmt.Fprintf(os.Stderr, "\n  Open: %s\n\n", url)

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	shCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = srv.Shutdown(shCtx) // SSE handlers end via request context
	return nil
}

func requireLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("refusing to listen on non-loopback address %q: the API can signal your processes", addr)
}
