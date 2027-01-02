// Command checks-service answers the webhooks of a GitHub App: it runs each
// check that a pull request needs in a pod of its own, reports it in a check
// run, and sums them up in one more.
package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	ghkit "github.com/depthmark/go-ghkit"
	ghwebhook "github.com/depthmark/go-ghkit/webhook"

	"github.com/depthmark/ci-check/internal/ghclient"
	"github.com/depthmark/ci-check/internal/kube"
	"github.com/depthmark/ci-check/internal/pipeline"
	"github.com/depthmark/ci-check/internal/pool"
	"github.com/depthmark/ci-check/internal/telemetry"
	"github.com/depthmark/ci-check/internal/webhook"
)

const (
	maxWebhookBytes = 1 << 20
	startTimeout    = 30 * time.Second

	// drainTimeout is what running checks get once the service is told to
	// stop. The chart gives the pod longer, for what is left to report.
	drainTimeout = 20 * time.Second

	// flushTimeout is what the collector gets after that, for the last spans.
	flushTimeout = 3 * time.Second
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("checks-service stopped", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	starting, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()

	appID, err := strconv.ParseInt(os.Getenv("CHECKS_APP_ID"), 10, 64)
	if err != nil || appID < 1 {
		return errors.New("CHECKS_APP_ID must be the App's ID")
	}
	namespace, secrets, required := os.Getenv("CHECKS_NAMESPACE"), os.Getenv("CHECKS_SECRETS_DIR"), os.Getenv("CHECKS_REQUIRED_CHECK")
	if namespace == "" || secrets == "" || required == "" {
		return errors.New("CHECKS_NAMESPACE, CHECKS_SECRETS_DIR and CHECKS_REQUIRED_CHECK are required")
	}
	apiURL := cmp.Or(os.Getenv("CHECKS_GITHUB_API_URL"), ghkit.DefaultBaseURL+"/")

	app, err := newApp(starting, appID, filepath.Join(secrets, "private-key.pem"), apiURL, logger)
	if err != nil {
		return err
	}
	verifier, err := newVerifier(secrets)
	if err != nil {
		return err
	}
	api, err := kube.InCluster()
	if err != nil {
		return err
	}
	pools, err := pool.New(starting, api, namespace, required, logger)
	if err != nil {
		return err
	}
	tracer, endpoint := telemetry.NoTracer(), os.Getenv("CHECKS_OTLP_ENDPOINT")
	if endpoint != "" {
		if tracer, err = telemetry.Export(starting, endpoint); err != nil {
			return fmt.Errorf("CHECKS_OTLP_ENDPOINT: %w", err)
		}
	}
	gh := ghclient.New(app, apiURL)
	jobs := pipeline.New(gh, pools, required, logger, tracer)
	hook, err := webhook.New(verifier, appID, jobs.Enqueue, logger)
	if err != nil {
		return err
	}

	mux := http.NewServeMux()
	mux.Handle("/webhook", hook)
	mux.Handle("GET /metrics", pools)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	srv := &http.Server{
		Addr: ":8080", Handler: mux,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
	go pools.Run(ctx)
	served := make(chan error, 1)
	go func() { served <- srv.ListenAndServe() }()
	go webhook.Resend(ctx, gh, logger)
	for _, c := range pools.Checks() {
		if c.Pool == "" {
			logger.Warn("no pool runs this check, so it fails where it is required", "check", c.Name)
			continue
		}
		logger.Info("check ready", "check", c.Name, "reports_in", c.ReportsIn, "pool", c.Pool)
	}
	logger.Info("checks-service started", "app_id", appID, "github_api_url", apiURL, "required_check", required, "otlp_endpoint", endpoint)

	select {
	case err := <-served:
		return fmt.Errorf("serving: %w", err)
	case <-ctx.Done():
	}
	draining, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	err = srv.Shutdown(draining)
	jobs.Stop(draining)
	flushing, cancel := context.WithTimeout(context.Background(), flushTimeout)
	defer cancel()
	if err := tracer.Shutdown(flushing); err != nil {
		logger.Warn("last spans not sent", "error", err)
	}
	return err
}

// newApp signs once, so that a key that cannot stops the start and not the
// first check.
func newApp(ctx context.Context, id int64, keyFile, apiURL string, logger *slog.Logger) (*ghkit.App, error) {
	key, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, fmt.Errorf("reading the App's key: %w", err)
	}
	signer, err := ghkit.NewPEMSigner(key)
	clear(key)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", keyFile, err)
	}
	app, err := ghkit.New(ghkit.AppID(id), signer, ghkit.WithBaseURL(apiURL),
		ghkit.WithHTTPClient(&http.Client{Timeout: startTimeout}), ghkit.WithTrace(ghkit.AuditTrace(logger)))
	if err != nil {
		return nil, fmt.Errorf("CHECKS_GITHUB_API_URL %q: %w", apiURL, err)
	}
	if err := app.Prime(ctx); err != nil {
		return nil, fmt.Errorf("signing with the App's key: %w", err)
	}
	return app, nil
}

// newVerifier takes the secret GitHub signs with and, during a rotation, the
// one that replaces it.
func newVerifier(dir string) (*ghwebhook.Verifier, error) {
	var secrets [][]byte
	for _, name := range []string{"webhook-secret", "next-webhook-secret"} {
		secret, err := os.ReadFile(filepath.Join(dir, name))
		if errors.Is(err, fs.ErrNotExist) && len(secrets) == 1 {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading the webhook secret: %w", err)
		}
		secrets = append(secrets, bytes.TrimSpace(secret))
	}
	verifier, err := ghwebhook.NewVerifier(maxWebhookBytes, secrets...)
	if err != nil {
		return nil, fmt.Errorf("the webhook secret: %w", err)
	}
	return verifier, nil
}
