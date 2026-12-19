// Command server runs the capy2api gateway: an OpenAI-compatible API in front
// of a pool of Capy desktop accounts.
package main

import (
	"context"
	"flag"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"capy2api/internal/capyauth"
	"capy2api/internal/channel"
	"capy2api/internal/config"
	"capy2api/internal/devicetunnel"
	"capy2api/internal/panel"
	"capy2api/internal/pool"
	"capy2api/internal/reqlog"
	"capy2api/internal/server"
	"capy2api/internal/store"
	"capy2api/internal/upstream"
)

var appVersion = "0.1.0"

func main() {
	configPath := flag.String("config", "config.json", "path to config.json")
	flag.Parse()

	cfg, generated, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	_ = generated

	// Mirror the standard logger into an in-memory ring so the panel can show
	// recent activity without shelling into the host. stderr stays attached:
	// journald is still the durable record.
	logRing := panel.NewRing(1000)
	log.SetOutput(io.MultiWriter(os.Stderr, logRing))

	// Per-request metrics are always on; the JSONL archive is opt-in.
	reqLog := reqlog.New(reqlog.Config{
		Dir:           filepath.Join(cfg.DataDir, "logs"),
		Enabled:       cfg.Log.Archive,
		RetentionDays: cfg.Log.RetentionDays,
		MaxBytes:      int64(cfg.Log.MaxMB) << 20,
	})
	defer reqLog.Close()

	st, err := store.Open(cfg.AuthDir)
	if err != nil {
		log.Fatalf("open auth dir: %v", err)
	}

	p := pool.New(cfg)
	if err := p.Sync(st); err != nil {
		log.Fatalf("sync pool: %v", err)
	}

	authMgr := capyauth.NewManager(cfg)
	client := upstream.NewClient(cfg)
	srv := server.New(cfg, p, authMgr, client)
	srv.SetRequestLog(reqLog)

	// Hold a device tunnel per account that has one, so Capy considers those
	// devices online and will run threads on them.
	tunnels := devicetunnel.NewManager(cfg)
	srv.SetTunnels(tunnels)
	accounts, _ := st.List()
	tunnels.Start(context.Background(), accounts)
	defer tunnels.Stop()
	if cfg.DeviceTunnel.Enabled {
		log.Printf("device tunnel: enabled (allow_bash=%v, worktree_base=%s)",
			cfg.DeviceTunnel.AllowBash, cfg.DeviceTunnel.WorktreeBase)
	}

	// The panel writes config back to the path we loaded it from, so a policy
	// change survives a restart. With -config="" that pointer is nil and the
	// panel serves config read-only rather than pretending to save.
	abs, _ := filepath.Abs(*configPath)
	var saveCfg func(*config.Config) error
	if *configPath != "" {
		saveCfg = func(c *config.Config) error { return c.Save(abs) }
	}
	panelUI := panel.New(panel.Deps{
		Tunnels:    tunnels,
		Logs:       logRing,
		RequestLog: reqLog,
		APIKey:     cfg.APIKey,
		Store:      st,
		Pool:       p,
		Auth:       authMgr,
		Client:     client,
		Cfg:        cfg,
		ConfigPath: abs,
		SaveConfig: saveCfg,
	})

	mux := http.NewServeMux()
	srv.Routes(mux)
	panelUI.Routes(mux)

	// Chat channels: Feishu events arrive on a callback route, Telegram is a
	// long-poll bot. Both go through the same completion path as the API.
	channels := channel.New(cfg, func(ctx context.Context, model, sessionKey, system, user string) (string, error) {
		return srv.ChatText(ctx, model, sessionKey, system, user)
	})
	channels.Start(context.Background())
	if cfg.Channels.Feishu.Enabled {
		mux.HandleFunc("POST /channels/feishu/event", channels.FeishuHandler)
	}
	if cfg.Channels.Telegram.Enabled {
		log.Printf("channel: telegram bot enabled")
	}
	if cfg.Channels.Feishu.Enabled {
		log.Printf("channel: feishu events on POST /channels/feishu/event")
	}

	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 30 * time.Second,
		ReadTimeout:       cfg.Server.ReadTimeout.Std(),
		IdleTimeout:       120 * time.Second,
		// No global WriteTimeout: long SSE streams would be killed.
	}

	log.Printf("capy2api %s listening on %s (config=%s, auths=%s, accounts=%d)",
		appVersion, cfg.Listen, abs, cfg.AuthDir, p.Count())

	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
	log.Printf("shutting down")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
}
