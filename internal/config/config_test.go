package config

import (
	"testing"
	"time"

	"go.uber.org/zap/zapcore"
)

func parse(t *testing.T, env map[string]string, args ...string) (Config, error) {
	t.Helper()
	return Parse(args, func(k string) string { return env[k] })
}

func TestDefaults(t *testing.T) {
	t.Parallel()

	c, err := parse(t, map[string]string{"LRA_WEIGHT": ""})
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		LabelKey: "longhorn-replica-affinity/enabled", LabelValue: "true", LonghornNamespace: "longhorn-system",
		Weight: 30, ListenAddr: ":8443", MetricsAddr: ":9100", CertFile: "/tls/tls.crt", KeyFile: "/tls/tls.key",
		TLSMode: TLSModeSelfSigned, TLSSecret: "longhorn-replica-affinity-tls",
		ServiceName: "longhorn-replica-affinity-webhook", WebhookName: "longhorn-replica-affinity",
		ReconcileInterval: time.Minute, Dwell: 30 * time.Minute, MaxMoveBytes: 5 << 30, MaxBorrow: time.Hour,
		FlipDataLocality: true, MoveShareManager: true, LogLevel: zapcore.InfoLevel,
	}
	if c != want {
		t.Errorf("Parse() = %+v, want %+v", c, want)
	}
}

func TestOverrides(t *testing.T) {
	t.Parallel()

	c, err := parse(t, map[string]string{
		"LRA_WEIGHT": "75", "LRA_DWELL": "5m", "LRA_SKIP_RWX": "true", "LRA_MAX_MOVE_BYTES": "1024",
		"LRA_LOG_LEVEL": "debug",
	}, "--weight", "80")
	if err != nil {
		t.Fatal(err)
	}
	if c.Weight != 80 || c.Dwell != 5*time.Minute || !c.SkipRWX || c.MaxMoveBytes != 1024 || c.LogLevel != zapcore.DebugLevel {
		t.Fatalf("overrides not applied: %+v", c)
	}
}

func TestRejected(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		env  map[string]string
	}{
		{"weight 0", map[string]string{"LRA_WEIGHT": "0"}},
		{"weight 101", map[string]string{"LRA_WEIGHT": "101"}},
		{"weight -1", map[string]string{"LRA_WEIGHT": "-1"}},
		{"weight not numeric", map[string]string{"LRA_WEIGHT": "heavy"}},
		{"bad duration", map[string]string{"LRA_DWELL": "half an hour"}},
		{"bad bool", map[string]string{"LRA_SKIP_RWX": "maybe"}},
		{"unknown TLS mode", map[string]string{"LRA_TLS_MODE": "acme"}},
		{"bad log level", map[string]string{"LRA_LOG_LEVEL": "loud"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if _, err := parse(t, tt.env); err == nil {
				t.Errorf("Parse(%v) succeeded, want an error", tt.env)
			}
		})
	}
}

func TestProvidedTLSModeNeedsNoNamespace(t *testing.T) {
	t.Parallel()

	if _, err := parse(t, map[string]string{"LRA_TLS_MODE": "provided"}); err != nil {
		t.Errorf("provided mode reads files and needs no namespace: %v", err)
	}
}

func TestRestoreAnnotation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		labelKey, want string
	}{
		{"example.com/on", "example.com/restore-data-locality"},
		{"bare", "restore-data-locality"},
	}
	for _, tt := range tests {
		if got := (Config{LabelKey: tt.labelKey}).RestoreAnnotation(); got != tt.want {
			t.Errorf("RestoreAnnotation(%q) = %q, want %q", tt.labelKey, got, tt.want)
		}
	}
}
