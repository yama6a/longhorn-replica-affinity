// Command longhorn-replica-affinity schedules pods onto nodes that already hold a
// Longhorn replica of their data.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"golang.org/x/sync/errgroup"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/yama6a/gokit/v2/jobmetrics"
	"github.com/yama6a/gokit/v2/promreg"

	"github.com/yama6a/longhorn-replica-affinity/internal/certs"
	"github.com/yama6a/longhorn-replica-affinity/internal/config"
	"github.com/yama6a/longhorn-replica-affinity/internal/index"
	"github.com/yama6a/longhorn-replica-affinity/internal/metrics"
	"github.com/yama6a/longhorn-replica-affinity/internal/reconcile"
	"github.com/yama6a/longhorn-replica-affinity/internal/webhook"
)

// version is stamped at build time with -ldflags.
var version = "dev"

const usage = `longhorn-replica-affinity %s

  webhook     serve the pod mutating admission endpoint
  reconcile   pull a replica local for pods that cannot move
  version     print the version

Configuration is by LRA_* environment variables or flags after the subcommand; see the README.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, usage, version)
		os.Exit(1)
	}
	if os.Args[1] == "version" {
		fmt.Println(version)
		return
	}

	cfg, err := config.Parse(os.Args[2:], os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "longhorn-replica-affinity:", err)
		os.Exit(1)
	}
	log := newLogger(cfg.LogLevel)
	if err := run(log, cfg); err != nil {
		log.Error("exit", zap.Error(err))
		os.Exit(1)
	}
}

func run(log *zap.Logger, cfg config.Config) error {
	reg := promreg.New()
	m := metrics.New(reg, version)

	kc, dc, err := clients()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	idx := index.New(dc, kc, cfg.LonghornNamespace, cfg.RestoreAnnotation())
	if err := idx.Run(ctx); err != nil {
		return fmt.Errorf("warm caches: %w", err)
	}
	log.Info("caches warm", zap.String("version", version), zap.String("mode", os.Args[1]))

	serve, err := task(os.Args[1], cfg, kc, dc, idx, reg, m, log)
	if err != nil {
		return err
	}

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return metrics.Serve(gctx, cfg.MetricsAddr, reg) })
	g.Go(func() error { return serve(gctx) })

	if err := g.Wait(); err != nil {
		return fmt.Errorf("run %s: %w", os.Args[1], err)
	}
	return nil
}

func clients() (kubernetes.Interface, dynamic.Interface, error) {
	restCfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, nil, fmt.Errorf("in-cluster config: %w", err)
	}
	kc, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, nil, fmt.Errorf("kube client: %w", err)
	}
	dc, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		return nil, nil, fmt.Errorf("dynamic client: %w", err)
	}
	return kc, dc, nil
}

func task(cmd string, cfg config.Config, kc kubernetes.Interface, dc dynamic.Interface,
	idx *index.Index, reg prometheus.Registerer, m *metrics.Metrics, log *zap.Logger,
) (func(context.Context) error, error) {
	switch cmd {
	case "webhook":
		s := &webhook.Server{
			Addr: cfg.ListenAddr, Certs: certSource(cfg, kc, log), Metrics: m, Log: log,
			Admitter: &webhook.Admitter{Index: idx, Weight: cfg.Weight, SkipRWX: cfg.SkipRWX, Log: log},
		}
		return s.Serve, nil
	case "reconcile":
		rec := &reconcile.Reconciler{
			Cfg: cfg, Index: idx, Dyn: dc, Kube: kc, Metrics: m, Log: log,
			Job: jobmetrics.New(reg, "lra", "reconcile"),
		}
		return rec.Run, nil
	default:
		fmt.Fprintf(os.Stderr, usage, version)
		return nil, fmt.Errorf("unknown subcommand %q", cmd)
	}
}

func certSource(cfg config.Config, kc kubernetes.Interface, log *zap.Logger) webhook.CertSource {
	if cfg.TLSMode == config.TLSModeProvided {
		return func(context.Context) ([]byte, []byte, error) {
			crt, err := os.ReadFile(cfg.CertFile) //nolint:gosec // the operator sets this path
			if err != nil {
				return nil, nil, fmt.Errorf("read %s: %w", cfg.CertFile, err)
			}
			key, err := os.ReadFile(cfg.KeyFile) //nolint:gosec // the operator sets this path
			if err != nil {
				return nil, nil, fmt.Errorf("read %s: %w", cfg.KeyFile, err)
			}
			return crt, key, nil
		}
	}

	c := certs.Config{
		Namespace:  cfg.Namespace,
		SecretName: cfg.TLSSecret,
		Service:    cfg.ServiceName,
		WebhookRef: cfg.WebhookName,
	}
	return func(ctx context.Context) ([]byte, []byte, error) {
		b, err := certs.Ensure(ctx, kc, c)
		if err != nil {
			return nil, nil, fmt.Errorf("ensure certificate: %w", err)
		}
		log.Debug("serving certificate ready", zap.String("secret", cfg.TLSSecret), zap.String("webhook", cfg.WebhookName))
		return b.TLSCert, b.TLSKey, nil
	}
}

func newLogger(level zapcore.Level) *zap.Logger {
	return zap.New(zapcore.NewCore(
		zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()),
		zapcore.AddSync(os.Stdout),
		level,
	))
}
