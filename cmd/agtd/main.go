package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/02-OS/agt/internal/api"
	"github.com/02-OS/agt/internal/auth"
	"github.com/02-OS/agt/internal/config"
	"github.com/02-OS/agt/internal/diag"
	"github.com/02-OS/agt/internal/model"
	"github.com/02-OS/agt/internal/orch"
	"github.com/02-OS/agt/internal/policy"
	"github.com/02-OS/agt/internal/profile"
	runstate "github.com/02-OS/agt/internal/run"
	"github.com/02-OS/agt/internal/sandbox"
	"github.com/02-OS/agt/internal/store"
	"github.com/02-OS/agt/internal/telemetry"
	"github.com/02-OS/agt/internal/usage"
	"github.com/02-OS/agt/internal/version"
	"github.com/02-OS/agt/internal/workspace"
)

func main() {
	os.Exit(run())
}

func run() int {
	cfg := config.Load()
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	if err := config.ValidateListenAddr(cfg.ListenAddr); err != nil {
		slog.Error(err.Error())
		return 1
	}
	var pol *policy.File
	if path := strings.TrimSpace(os.Getenv("AGT_POLICY_FILE")); path != "" {
		loaded, err := policy.LoadFile(path)
		if err != nil {
			slog.Error("policy file", "err", err)
			return 1
		}
		pol = &loaded
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		slog.Error("data dir", "err", err)
		return 1
	}
	token, err := auth.LoadOrCreate(cfg.DataDir)
	if err != nil {
		slog.Error("local token", "err", err)
		return 1
	}
	if token == "" {
		slog.Error("local token is empty")
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	st, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		slog.Error("postgres", "err", err)
		return 1
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		slog.Error("migrate", "err", err)
		return 1
	}
	catalog := config.CatalogFrom(cfg)
	st.Redact = func(text string) string {
		return catalog.Hide(text, func(name string) string {
			if v := os.Getenv(name); v != "" {
				return v
			}
			if name == "AGT_MODEL_API_KEY" {
				return cfg.ModelAPIKey
			}
			return ""
		})
	}
	selected := config.ReadSelectedModel(cfg.DataDir)
	if selected == "" {
		selected = config.DefaultModelName
	}
	for _, item := range catalog.Public(selected, os.Getenv) {
		if item.Valid {
			continue
		}
		slog.Warn("model configuration", "name", item.Name, "problem", item.Problem)
	}
	if msg := diag.ModelConfigWarning(cfg.Provider, cfg.ModelAPIKey, cfg.ModelName, cfg.ModelBaseURL); msg != "" {
		slog.Warn(msg)
	}
	// Tests run only in this Docker runner. There is no host-process fallback.
	runner := &sandbox.Runner{Images: cfg.ProfileImages(), Namespace: sandbox.NamespaceFor(cfg.DataDir)}
	checkCtx, cancelCheck := context.WithTimeout(ctx, 20*time.Second)
	err = runner.Preflight(checkCtx)
	cancelCheck()
	if err != nil {
		slog.Error(err.Error())
		return 1
	}
	lookup := func(ctx context.Context) func(string) (runstate.State, bool, error) {
		return func(runID string) (runstate.State, bool, error) {
			if api.IsRunActive(cfg.DataDir, runID) {
				return runstate.Executing, true, nil
			}
			current, err := st.GetRun(ctx, runID)
			if errors.Is(err, store.ErrNotFound) {
				return "", false, nil
			}
			if err != nil {
				return "", false, err
			}
			return current.State, true, nil
		}
	}
	metrics := telemetry.NewMetrics()
	sweepCtx, cancelSweep := context.WithTimeout(ctx, 20*time.Second)
	if removed, err := runner.Sweep(sweepCtx, lookup(sweepCtx)); err != nil {
		slog.Warn("sandbox sweep", "err", err)
	} else {
		metrics.AddSandboxCleanups(removed)
	}
	cancelSweep()
	engine := orch.New(orch.Options{
		Store:   st,
		DataDir: cfg.DataDir,
		Prices: usage.Prices{
			InputPerMillion:  cfg.InputPerMillion,
			OutputPerMillion: cfg.OutputPerMillion,
		},
		Tel:     telemetry.New(cfg.OTLPEndpoint),
		Metrics: metrics,
		Policy:  pol,
		ModelFor: func(current store.Run) (model.Provider, error) {
			return orch.ProviderFor(current, cfg)
		},
		NewWorkspace: func(current store.Run) (workspace.Handle, error) {
			prof, err := profile.Parse(current.ProfileJSON)
			if err != nil {
				return nil, err
			}
			dir := workspace.NewDir(current.Worktree, orch.BasePath(current.Worktree), func(ctx context.Context, root string) (string, string, int, error) {
				return runner.RunProfile(ctx, root, current.ID, prof)
			})
			dir.CheckFn = func(ctx context.Context, root string, argv []string) (string, string, int, error) {
				clone := prof
				clone.Argv = append([]string(nil), argv...)
				return runner.RunProfile(ctx, root, current.ID, clone)
			}
			dir.CloseFn = func(ctx context.Context) error {
				return runner.Destroy(ctx, current.ID)
			}
			return dir, nil
		},
	})
	worker := &orch.Worker{Store: st, Run: engine.Run}
	go worker.Loop(ctx)
	if cfg.RetentionTTL > 0 {
		go retentionLoop(ctx, st, cfg.DataDir, cfg.RetentionTTL)
	}
	srv := api.New(st, cfg, token)
	srv.Metrics = metrics
	srv.VerifyExec = runner.RunProfile
	srv.VerifyCleanup = runner.Destroy
	srv.Cleanup = func(c context.Context) (int, error) {
		removed, err := runner.Sweep(c, lookup(c))
		metrics.AddSandboxCleanups(removed)
		return removed, err
	}
	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		slog.Error("listen", "err", err)
		return 1
	}
	defer ln.Close()
	boundAddr := ln.Addr().String()
	removeMarks := writeDaemonMarks(cfg.DataDir, boundAddr)
	defer removeMarks()
	httpServer := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shut)
	}()
	slog.Info("listening", "addr", boundAddr, "data_dir", cfg.DataDir, "log", filepath.Join(cfg.DataDir, "agtd.log"), "version", version.Product, "contract", version.Contract, "build", version.BuildID())
	if err := httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("http", "err", err)
		return 1
	}
	slog.Info("stopped", "addr", boundAddr)
	return 0
}

func writeDaemonMarks(dataDir, listenAddr string) func() {
	pidPath := filepath.Join(dataDir, "agtd.pid")
	addrPath := filepath.Join(dataDir, "agtd.addr")
	_ = os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600)
	_ = os.WriteFile(addrPath, []byte("http://"+listenAddr+"\n"), 0o600)
	return func() {
		_ = os.Remove(pidPath)
		_ = os.Remove(addrPath)
	}
}

func retentionLoop(ctx context.Context, st *store.Store, dataDir string, ttl time.Duration) {
	interval := ttl / 2
	if interval > time.Hour {
		interval = time.Hour
	}
	if interval < 10*time.Second {
		interval = 10 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			if report, err := api.PruneExpiredRuns(runCtx, st, dataDir, ttl, false); err != nil {
				slog.Warn("retention prune", "err", err)
			} else if report.Removed > 0 {
				slog.Info("retention pruned", "removed", report.Removed, "bytes_freed", report.BytesFreed)
			}
			cancel()
		}
	}
}
