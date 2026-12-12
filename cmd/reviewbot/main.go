// reviewbot は Forgejo の webhook でレビュー依頼を受け、PR をレビューして投稿する。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/forge"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/pipeline"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/prep"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/queue"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/runner"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/webhook"
)

type config struct {
	Listen        string
	ForgejoURL    string
	ForgejoToken  string
	WebhookSecret string
	Reviewer      string
	AutoAuthors   []string
	LogLevel      slog.Level
	Prep          prep.Options
	OrcaBin       string
	Model         string
	ReviewTimeout time.Duration
}

func loadConfig() (config, error) {
	c := config{
		Listen:        getenv("REVIEWBOT_LISTEN", ":8080"),
		ForgejoURL:    getenv("REVIEWBOT_FORGEJO_URL", "https://forgejo.kaji.fyi"),
		ForgejoToken:  os.Getenv("REVIEWBOT_FORGEJO_TOKEN"),
		WebhookSecret: os.Getenv("REVIEWBOT_WEBHOOK_SECRET"),
		Reviewer:      getenv("REVIEWBOT_REVIEWER", "reviewer"),
		OrcaBin:       getenv("REVIEWBOT_ORCA_BIN", "orca"),
		Model:         os.Getenv("REVIEWBOT_MODEL"),
	}
	if err := c.LogLevel.UnmarshalText([]byte(getenv("REVIEWBOT_LOG_LEVEL", "info"))); err != nil {
		return c, fmt.Errorf("REVIEWBOT_LOG_LEVEL: %w", err)
	}
	c.AutoAuthors = splitList(os.Getenv("REVIEWBOT_AUTO_AUTHORS"))
	if v, ok := os.LookupEnv("REVIEWBOT_EXCLUDE"); ok {
		c.Prep.Exclude = splitList(v) // 空文字なら何も除外しない
	}
	var err error
	if c.Prep.MaxBytes, err = getint("REVIEWBOT_MAX_DIFF_BYTES", prep.DefaultMaxBytes); err != nil {
		return c, err
	}
	if c.Prep.MaxFiles, err = getint("REVIEWBOT_MAX_FILES", prep.DefaultMaxFiles); err != nil {
		return c, err
	}
	if c.ReviewTimeout, err = time.ParseDuration(getenv("REVIEWBOT_REVIEW_TIMEOUT", "20m")); err != nil || c.ReviewTimeout <= 0 {
		return c, fmt.Errorf("REVIEWBOT_REVIEW_TIMEOUT: 正の時間（例: 20m）を指定してください")
	}
	if c.ForgejoToken == "" {
		return c, errors.New("REVIEWBOT_FORGEJO_TOKEN is required")
	}
	if len(c.WebhookSecret) < 16 {
		return c, errors.New("REVIEWBOT_WEBHOOK_SECRET is required (16 文字以上)")
	}
	return c, nil
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func getint(key string, def int) (int, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s: 正の整数を指定してください: %q", key, v)
	}
	return n, nil
}

func excludeForLog(ex []string) string {
	if ex == nil {
		ex = prep.DefaultExclude
	}
	return strings.Join(ex, ",")
}

// splitList はカンマ区切りの値を分ける（前後の空白と空の要素は捨てる）。
func splitList(v string) []string {
	out := []string{}
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "reviewbot:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	fc := forge.NewForgejo(cfg.ForgejoURL, cfg.ForgejoToken, &http.Client{Timeout: 60 * time.Second})
	pl := pipeline.New(fc, runner.NewOrca(cfg.OrcaBin, cfg.Model, cfg.ReviewTimeout, log), log, cfg.Prep)
	pl.Reviewer = cfg.Reviewer
	q := queue.New()
	queueDone := make(chan struct{})
	go func() {
		q.Run(ctx)
		close(queueDone)
	}()

	mux := http.NewServeMux()
	mux.Handle("POST /webhook/forgejo", &webhook.ForgejoHandler{
		Secret: []byte(cfg.WebhookSecret),
		Parse: func(h string, b []byte) (webhook.Event, error) {
			return webhook.ParseForgejo(h, b, cfg.Reviewer, cfg.AutoAuthors)
		},
		Log: log,
		Enqueue: func(ev webhook.Event) {
			q.Submit(ev.Ref.Key(), func(ctx context.Context) { pl.Handle(ctx, ev) })
		},
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
	}
	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.Listen, "forgejo", cfg.ForgejoURL, "reviewer", cfg.Reviewer,
			"exclude", excludeForLog(cfg.Prep.Exclude), "max_diff_bytes", cfg.Prep.MaxBytes, "max_files", cfg.Prep.MaxFiles,
			"model", cfg.Model, "review_timeout", cfg.ReviewTimeout)
		errc <- srv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = srv.Shutdown(shutdownCtx)
	<-queueDone
	return err
}
