// Package metrics exposes the Prometheus series both subcommands publish.
package metrics

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics holds the series of the webhook and the reconciler.
type Metrics struct {
	admissions        *prometheus.CounterVec
	flips             *prometheus.CounterVec
	local             *prometheus.GaugeVec
	unfixable         *prometheus.GaugeVec
	shareManagerMoves *prometheus.CounterVec
}

// New registers every series on reg and stamps lra_build_info with version.
func New(reg prometheus.Registerer, version string) *Metrics {
	m := &Metrics{
		admissions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "lra_admissions_total",
			Help: "Pod admissions seen, by outcome.",
		}, []string{"outcome"}),
		flips: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "lra_data_locality_flips_total",
			Help: "dataLocality transitions the reconciler made, by direction.",
		}, []string{"direction"}),
		local: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "lra_volume_local",
			Help: "1 when an attached volume has a replica on its attached node (the share-manager's node for rwx), else 0. Running replicas only, except rwx, which counts replicas on disk.",
		}, []string{"namespace", "pvc", "node", "access_mode"}),
		unfixable: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "lra_volume_unfixable",
			Help: "1 when a volume is non-local and the reconciler will not move it.",
		}, []string{"namespace", "pvc", "access_mode", "reason"}),
		shareManagerMoves: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "lra_share_manager_moves_total",
			Help: "Share-manager pods deleted so Longhorn recreates them on a node holding a replica.",
		}, []string{"namespace", "pvc"}),
	}
	buildInfo := prometheus.NewGauge(prometheus.GaugeOpts{
		Name:        "lra_build_info",
		Help:        "Build metadata, always 1.",
		ConstLabels: prometheus.Labels{"version": version},
	})
	buildInfo.Set(1)
	reg.MustRegister(m.admissions, m.flips, m.local, m.unfixable, m.shareManagerMoves, buildInfo)
	return m
}

// Admission records one admission outcome.
func (m *Metrics) Admission(skipped string, injected bool) {
	switch {
	case skipped != "":
		m.admissions.WithLabelValues(skipped).Inc()
	case injected:
		m.admissions.WithLabelValues("injected").Inc()
	default:
		m.admissions.WithLabelValues("noop").Inc()
	}
}

// Flip records a dataLocality transition. direction is "borrow" or "restore".
func (m *Metrics) Flip(direction string) { m.flips.WithLabelValues(direction).Inc() }

// ResetVolumes clears the per-volume gauges so a deleted volume stops reporting.
func (m *Metrics) ResetVolumes() {
	m.local.Reset()
	m.unfixable.Reset()
}

// SetLocal publishes whether an attached volume has a replica on its attached node, which
// for rwx is the share-manager's node.
func (m *Metrics) SetLocal(namespace, pvc, node, accessMode string, isLocal bool) {
	v := 0.0
	if isLocal {
		v = 1
	}
	m.local.WithLabelValues(namespace, pvc, node, accessMode).Set(v)
}

// ShareManagerMove records one share-manager deleted to get it onto a replica node.
func (m *Metrics) ShareManagerMove(namespace, pvc string) {
	m.shareManagerMoves.WithLabelValues(namespace, pvc).Inc()
}

// SetUnfixable flags a volume the reconciler has decided it will not move.
func (m *Metrics) SetUnfixable(namespace, pvc, accessMode, reason string) {
	m.unfixable.WithLabelValues(namespace, pvc, accessMode, reason).Set(1)
}

// Serve runs the scrape endpoint for g until ctx is cancelled.
func Serve(ctx context.Context, addr string, g prometheus.Gatherer) error {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(g, promhttp.HandlerOpts{}))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })

	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()

	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("metrics: %w", err)
	}
	return nil
}
