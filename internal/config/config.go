// Package config resolves runtime settings from the LRA_* environment and the command line.
package config

import (
	"flag"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap/zapcore"

	"github.com/yama6a/gokit/v2/flagenv"
)

// Certificate sources for the webhook listener.
const (
	TLSModeSelfSigned = "self-signed"
	TLSModeProvided   = "provided"
)

// Config holds every tunable for both subcommands.
type Config struct {
	LabelKey   string
	LabelValue string

	LonghornNamespace string
	Weight            int32

	SkipRWX bool

	ListenAddr  string
	MetricsAddr string
	CertFile    string
	KeyFile     string

	// TLSMode "self-signed" generates the keypair into TLSSecret and publishes its CA to WebhookName.
	// "provided" reads CertFile and KeyFile and leaves the caBundle to whatever manages them.
	TLSMode     string
	TLSSecret   string
	ServiceName string
	WebhookName string
	Namespace   string

	ReconcileInterval time.Duration
	Dwell             time.Duration
	MaxMoveBytes      int64
	MaxBorrow         time.Duration
	FlipDataLocality  bool
	MoveShareManager  bool

	LogLevel zapcore.Level
}

// RestoreAnnotation is the key under which the reconciler parks a volume's original
// dataLocality while it borrows the field. On the object, not in memory, so a restart
// mid-flip still restores the right value.
func (c Config) RestoreAnnotation() string {
	prefix, _, ok := strings.Cut(c.LabelKey, "/")
	if !ok {
		return "restore-data-locality"
	}
	return prefix + "/restore-data-locality"
}

// Parse reads the LRA_* environment, then args. An empty variable counts as unset.
func Parse(args []string, getenv func(string) string) (Config, error) {
	var c Config
	var weight int
	fs := flag.NewFlagSet("longhorn-replica-affinity", flag.ContinueOnError)
	fs.StringVar(&c.LabelKey, "label-key", "longhorn-replica-affinity/enabled", "opt-in label key")
	fs.StringVar(&c.LabelValue, "label-value", "true", "opt-in label value")
	fs.StringVar(&c.LonghornNamespace, "longhorn-namespace", "longhorn-system", "namespace of the Longhorn CRs")
	fs.IntVar(&weight, "weight", 30, "1-100, per volume a node holds")
	fs.BoolVar(&c.SkipRWX, "skip-rwx", false, "ignore RWX volumes")
	fs.StringVar(&c.ListenAddr, "listen", ":8443", "webhook TLS listener")
	fs.StringVar(&c.MetricsAddr, "metrics-listen", ":9100", "metrics listener")
	fs.StringVar(&c.CertFile, "tls-cert-file", "/tls/tls.crt", "provided mode: certificate file")
	fs.StringVar(&c.KeyFile, "tls-key-file", "/tls/tls.key", "provided mode: key file")
	fs.StringVar(&c.TLSMode, "tls-mode", TLSModeSelfSigned, TLSModeSelfSigned+" or "+TLSModeProvided)
	fs.StringVar(&c.TLSSecret, "tls-secret", "longhorn-replica-affinity-tls", "self-signed mode: Secret of the keypair")
	fs.StringVar(&c.ServiceName, "service-name", "longhorn-replica-affinity-webhook", "self-signed mode: Service the cert covers")
	fs.StringVar(&c.WebhookName, "webhook-name", "longhorn-replica-affinity", "self-signed mode: webhook configuration that gets the CA")
	fs.StringVar(&c.Namespace, "namespace", "", "self-signed mode: namespace of the pod")
	fs.DurationVar(&c.ReconcileInterval, "reconcile-interval", time.Minute, "reconciler tick")
	fs.DurationVar(&c.Dwell, "dwell", 30*time.Minute, "how long a pod sits off its data before anything moves")
	fs.Int64Var(&c.MaxMoveBytes, "max-move-bytes", 5<<30, "never move a volume larger than this")
	// Backstop: a volume Longhorn never trims back would otherwise pin best-effort on
	// forever, which is the volume-follows-pod behaviour the borrow exists to avoid.
	fs.DurationVar(&c.MaxBorrow, "max-borrow", time.Hour, "restore dataLocality after this, even with a surplus replica")
	fs.BoolVar(&c.FlipDataLocality, "flip-data-locality", true, "false makes reconcile observe only")
	fs.BoolVar(&c.MoveShareManager, "move-share-manager", true, "delete a share-manager that sits off its data")
	fs.TextVar(&c.LogLevel, "log-level", zapcore.InfoLevel, "debug, info, warn or error")

	env := flagenv.Env{
		Prefix: "LRA_",
		Lookup: func(k string) (string, bool) {
			v := getenv(k)
			return v, v != ""
		},
	}
	if err := env.Parse(fs, args); err != nil {
		return c, fmt.Errorf("config: %w", err)
	}

	// Namespace is not required here. Only the self-signed webhook needs it, and the reconciler
	// shares this config.
	if c.TLSMode != TLSModeSelfSigned && c.TLSMode != TLSModeProvided {
		return c, fmt.Errorf("LRA_TLS_MODE must be %q or %q, got %q", TLSModeSelfSigned, TLSModeProvided, c.TLSMode)
	}
	if weight < 1 || weight > 100 {
		return c, fmt.Errorf("LRA_WEIGHT must be 1-100, got %d", weight)
	}
	c.Weight = int32(weight)
	return c, nil
}
