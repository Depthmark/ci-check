// Command pool-operator keeps the pools of warm check pods filled and their
// network closed. It listens on nothing: its logs and the status of each
// SandboxPool say what it does.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/depthmark/ci-check/internal/kube"
	"github.com/depthmark/ci-check/internal/operator"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("startup refused", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := operator.ConfigFromEnv(os.Getenv)
	if err != nil {
		return err
	}
	api, err := kube.InCluster()
	if err != nil {
		return err
	}
	logger.Info("pool-operator started", "namespace", cfg.Namespace, "network_policy", cfg.NetworkPolicy)
	operator.New(cfg, api, logger).Run(ctx)
	logger.Info("pool-operator stopped")
	return nil
}
