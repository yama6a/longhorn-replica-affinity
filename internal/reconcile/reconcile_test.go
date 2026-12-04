package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/yama6a/longhorn-replica-affinity/internal/config"
	"github.com/yama6a/longhorn-replica-affinity/internal/index"
	"github.com/yama6a/longhorn-replica-affinity/internal/metrics"
)

const ns = "longhorn-system"

type fakeStore struct {
	volumes  []index.Volume
	replicas map[string][]string
	onDisk   map[string][]string
	shares   map[string]string
}

func (f fakeStore) AttachedVolumes() []index.Volume           { return f.volumes }
func (f fakeStore) ReplicaNodes(volume string) []string       { return f.replicas[volume] }
func (f fakeStore) ReplicaNodesOnDisk(volume string) []string { return f.onDisk[volume] }

func (f fakeStore) ShareManagerPod(volume string) (name, node string, ok bool) {
	node, ok = f.shares[volume]
	return index.ShareManagerPrefix + volume, node, ok
}

type patchRecord struct {
	Metadata struct {
		Annotations map[string]*string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		DataLocality string `json:"dataLocality"`
	} `json:"spec"`
}

func labelledPod(name string) *corev1.Pod {
	return &corev1.Pod{
		Name: name, Namespace: "media",
		Labels: map[string]string{"longhorn-replica-affinity/enabled": "true"},
	}
}

func plainPod(name string) *corev1.Pod {
	return &corev1.Pod{Name: name, Namespace: "media"}
}

// dynClient builds a fake dynamic client that records every patch against volumes.
func dynClient(t *testing.T, out *[]patchRecord) *dynamicfake.FakeDynamicClient {
	t.Helper()
	c := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{index.VolumeGVR: "VolumeList"},
	)
	c.PrependReactor("patch", "volumes", func(a k8stesting.Action) (bool, runtime.Object, error) {
		pa, ok := a.(k8stesting.PatchAction)
		if !ok {
			return false, nil, nil
		}
		var rec patchRecord
		if err := json.Unmarshal(pa.GetPatch(), &rec); err != nil {
			t.Errorf("patch is not valid json: %v", err)
		}
		*out = append(*out, rec)
		return true, &unstructured.Unstructured{}, nil
	})
	return c
}

func run(t *testing.T, store Store, pods []*corev1.Pod, tweak func(*Reconciler)) []patchRecord {
	t.Helper()
	var patches []patchRecord
	objs := make([]runtime.Object, 0, len(pods))
	for _, p := range pods {
		objs = append(objs, p)
	}
	r := &Reconciler{
		Cfg: config.Config{
			LabelKey: "longhorn-replica-affinity/enabled", LabelValue: "true",
			LonghornNamespace: ns, Dwell: time.Hour, MaxMoveBytes: 5 << 30,
			MaxBorrow: time.Hour, FlipDataLocality: true, MoveShareManager: true,
		},
		Index:   store,
		Kube:    fake.NewClientset(objs...),
		Dyn:     dynClient(t, &patches),
		Log:     zap.NewNop(),
		Metrics: metrics.New(prometheus.NewRegistry(), "test"),
	}
	if tweak != nil {
		tweak(r)
	}
	if err := r.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	return patches
}

func misplaced() index.Volume {
	return index.Volume{
		Name: "pvc-1", AttachedNode: "tc-w1", DataLocality: "disabled", AccessMode: "rwo",
		ActualSize: 700 << 20, Namespace: "media", PVCName: "plex-config", PodNames: []string{"plex-1"},
	}
}

func store(v index.Volume, replicaNodes ...string) fakeStore {
	return fakeStore{volumes: []index.Volume{v}, replicas: map[string][]string{v.Name: replicaNodes}}
}

func TestPassReturnsAPIErrors(t *testing.T) {
	t.Parallel()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{index.VolumeGVR: "VolumeList"},
	)
	dyn.PrependReactor("patch", "volumes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver down")
	})
	r := &Reconciler{
		Cfg: config.Config{
			LabelKey: "longhorn-replica-affinity/enabled", LabelValue: "true",
			LonghornNamespace: ns, Dwell: time.Hour, MaxMoveBytes: 5 << 30,
			MaxBorrow: time.Hour, FlipDataLocality: true,
		},
		Index:   store(misplaced(), "pi-cp1", "pi-cp3"),
		Kube:    fake.NewClientset(labelledPod("plex-1")),
		Dyn:     dyn,
		Log:     zap.NewNop(),
		Metrics: metrics.New(prometheus.NewRegistry(), "test"),
		since:   map[string]time.Time{"pvc-1": time.Now().Add(-2 * time.Hour)},
	}
	if err := r.pass(context.Background()); err == nil {
		t.Fatal("a failed patch must fail the pass")
	}
}

func TestDwellMustElapseBeforeBorrowing(t *testing.T) {
	t.Parallel()
	patches := run(t, store(misplaced(), "pi-cp1", "pi-cp3"), []*corev1.Pod{labelledPod("plex-1")}, nil)
	if len(patches) != 0 {
		t.Fatalf("first sighting must only start the clock, got %v", patches)
	}
}

func TestBorrowsAfterDwell(t *testing.T) {
	t.Parallel()
	patches := run(t, store(misplaced(), "pi-cp1", "pi-cp3"), []*corev1.Pod{labelledPod("plex-1")},
		func(r *Reconciler) {
			r.since = map[string]time.Time{"pvc-1": time.Now().Add(-2 * time.Hour)}
		})
	if len(patches) != 1 {
		t.Fatalf("want 1 patch, got %d", len(patches))
	}
	if patches[0].Spec.DataLocality != bestEffort {
		t.Errorf("dataLocality = %q, want %q", patches[0].Spec.DataLocality, bestEffort)
	}
	got := patches[0].Metadata.Annotations["longhorn-replica-affinity/restore-data-locality"]
	if got == nil || *got != "disabled" {
		t.Errorf("original dataLocality must be parked in the annotation, got %v", got)
	}
}

func TestNeverBorrowsForUnlabelledPod(t *testing.T) {
	t.Parallel()
	patches := run(t, store(misplaced(), "pi-cp1"), []*corev1.Pod{plainPod("plex-1")},
		func(r *Reconciler) { r.since = map[string]time.Time{"pvc-1": time.Now().Add(-2 * time.Hour)} })
	if len(patches) != 0 {
		t.Fatalf("opt-in is mandatory, got %v", patches)
	}
}

func TestNeverBorrowsOversizedVolume(t *testing.T) {
	t.Parallel()
	v := misplaced()
	v.ActualSize = 10 << 30
	patches := run(t, store(v, "pi-cp1"), []*corev1.Pod{labelledPod("plex-1")},
		func(r *Reconciler) { r.since = map[string]time.Time{"pvc-1": time.Now().Add(-2 * time.Hour)} })
	if len(patches) != 0 {
		t.Fatalf("a volume over the ceiling must never be copied, got %v", patches)
	}
}

func TestNeverBorrowsWhenLonghornAlreadyManagesLocality(t *testing.T) {
	t.Parallel()
	v := misplaced()
	v.DataLocality = bestEffort
	patches := run(t, store(v, "pi-cp1"), []*corev1.Pod{labelledPod("plex-1")},
		func(r *Reconciler) { r.since = map[string]time.Time{"pvc-1": time.Now().Add(-2 * time.Hour)} })
	if len(patches) != 0 {
		t.Fatalf("best-effort is already Longhorn's job, got %v", patches)
	}
}

func TestNeverBorrowsWhenDisabled(t *testing.T) {
	t.Parallel()
	patches := run(t, store(misplaced(), "pi-cp1"), []*corev1.Pod{labelledPod("plex-1")},
		func(r *Reconciler) {
			r.Cfg.FlipDataLocality = false
			r.since = map[string]time.Time{"pvc-1": time.Now().Add(-2 * time.Hour)}
		})
	if len(patches) != 0 {
		t.Fatalf("want no patches when flipping is off, got %v", patches)
	}
}

func TestNoBorrowWhenAlreadyLocal(t *testing.T) {
	t.Parallel()
	patches := run(t, store(misplaced(), "tc-w1", "pi-cp1"), []*corev1.Pod{labelledPod("plex-1")},
		func(r *Reconciler) { r.since = map[string]time.Time{"pvc-1": time.Now().Add(-2 * time.Hour)} })
	if len(patches) != 0 {
		t.Fatalf("volume is already local, got %v", patches)
	}
}

func TestRestoresOnceReplicaIsLocal(t *testing.T) {
	t.Parallel()
	v := misplaced()
	v.DataLocality = bestEffort
	v.Restore = "disabled"
	v.WantReplicas = 2
	patches := run(t, store(v, "tc-w1", "pi-cp1"), []*corev1.Pod{labelledPod("plex-1")}, nil)
	if len(patches) != 1 {
		t.Fatalf("want 1 restore patch, got %d", len(patches))
	}
	if patches[0].Spec.DataLocality != "disabled" {
		t.Errorf("want the parked value restored, got %q", patches[0].Spec.DataLocality)
	}
	if got, ok := patches[0].Metadata.Annotations["longhorn-replica-affinity/restore-data-locality"]; !ok || got != nil {
		t.Errorf("restore annotation must be cleared, got %v", got)
	}
}

func TestRestoreKeepsNonDefaultOriginal(t *testing.T) {
	t.Parallel()
	// A volume whose StorageClass asked for best-effort must go back to best-effort,
	// not to disabled.
	v := misplaced()
	v.DataLocality = bestEffort
	v.Restore = bestEffort
	v.WantReplicas = 2
	patches := run(t, store(v, "tc-w1", "pi-cp1"), []*corev1.Pod{labelledPod("plex-1")}, nil)
	if len(patches) != 1 || patches[0].Spec.DataLocality != bestEffort {
		t.Fatalf("want best-effort restored, got %v", patches)
	}
}

func TestDwellResetsWhenVolumeBecomesLocal(t *testing.T) {
	t.Parallel()
	r := &Reconciler{
		Cfg: config.Config{
			LabelKey: "longhorn-replica-affinity/enabled", LabelValue: "true",
			LonghornNamespace: ns, Dwell: time.Hour, MaxMoveBytes: 5 << 30, FlipDataLocality: true,
		},
		Index:   store(misplaced(), "tc-w1"),
		Kube:    fake.NewClientset(labelledPod("plex-1")),
		Log:     zap.NewNop(),
		Metrics: metrics.New(prometheus.NewRegistry(), "test"),
	}
	var patches []patchRecord
	r.Dyn = dynClient(t, &patches)
	r.since = map[string]time.Time{"pvc-1": time.Now().Add(-2 * time.Hour)}
	if err := r.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, still := r.since["pvc-1"]; still {
		t.Fatal("dwell timer must clear once the volume is local")
	}
}

func TestNeverMovesAnRWXVolume(t *testing.T) {
	t.Parallel()
	// The share-manager moves to the data, never the reverse.
	rwx := index.Volume{
		Name: "pvc-rwx", AttachedNode: "tc-w1", DataLocality: "disabled", AccessMode: "rwx",
		ActualSize: 1 << 20, Namespace: "media", PVCName: "media-downloads",
		PodNames: []string{"qbittorrent-1"},
	}
	patches := run(t, store(rwx, "pi-cp1", "pi-cp3"), []*corev1.Pod{labelledPod("qbittorrent-1")},
		func(r *Reconciler) { r.since = map[string]time.Time{"pvc-rwx": time.Now().Add(-2 * time.Hour)} })
	if len(patches) != 0 {
		t.Fatalf("an rwx volume must never be copied, got %v", patches)
	}
}

func borrowed() index.Volume {
	v := misplaced()
	v.DataLocality = bestEffort
	v.Restore = "disabled"
	v.WantReplicas = 2
	return v
}

func TestDoesNotRestoreWhileOverReplicated(t *testing.T) {
	t.Parallel()
	// Restoring before Longhorn drops the remote replica leaves the volume at 3 of 2 for good.
	patches := run(t, store(borrowed(), "tc-w1", "pi-cp1", "pi-cp3"), []*corev1.Pod{labelledPod("plex-1")}, nil)
	if len(patches) != 0 {
		t.Fatalf("must wait for Longhorn to trim the surplus, got %v", patches)
	}
}

func TestRestoresOnceTrimmed(t *testing.T) {
	t.Parallel()
	patches := run(t, store(borrowed(), "tc-w1", "pi-cp1"), []*corev1.Pod{labelledPod("plex-1")}, nil)
	if len(patches) != 1 || patches[0].Spec.DataLocality != "disabled" {
		t.Fatalf("want a restore once back at numberOfReplicas, got %v", patches)
	}
}

func TestDoesNotRestoreWhileStillRemote(t *testing.T) {
	t.Parallel()
	// Rebuild has not produced a local replica yet.
	patches := run(t, store(borrowed(), "pi-cp1", "pi-cp3"), []*corev1.Pod{labelledPod("plex-1")}, nil)
	if len(patches) != 0 {
		t.Fatalf("no local replica yet, got %v", patches)
	}
}

func TestBackstopRestoresAfterMaxBorrow(t *testing.T) {
	t.Parallel()
	patches := run(t, store(borrowed(), "tc-w1", "pi-cp1", "pi-cp3"), []*corev1.Pod{labelledPod("plex-1")},
		func(r *Reconciler) {
			r.borrowed = map[string]time.Time{"pvc-1": time.Now().Add(-2 * time.Hour)}
		})
	if len(patches) != 1 {
		t.Fatalf("backstop should restore despite the surplus, got %v", patches)
	}
}

func TestBackstopNotTrippedEarly(t *testing.T) {
	t.Parallel()
	patches := run(t, store(borrowed(), "tc-w1", "pi-cp1", "pi-cp3"), []*corev1.Pod{labelledPod("plex-1")},
		func(r *Reconciler) {
			r.borrowed = map[string]time.Time{"pvc-1": time.Now().Add(-5 * time.Minute)}
		})
	if len(patches) != 0 {
		t.Fatalf("well inside MaxBorrow, got %v", patches)
	}
}

func TestUnknownWantReplicasDoesNotBlockRestore(t *testing.T) {
	t.Parallel()
	// A volume whose spec we could not read must not pin best-effort on forever.
	v := borrowed()
	v.WantReplicas = 0
	patches := run(t, store(v, "tc-w1", "pi-cp1", "pi-cp3"), []*corev1.Pod{labelledPod("plex-1")}, nil)
	if len(patches) != 1 {
		t.Fatalf("want a restore when the replica count is unknown, got %v", patches)
	}
}

func TestForgetsVanishedVolumes(t *testing.T) {
	t.Parallel()
	r := &Reconciler{
		Cfg:     config.Config{LonghornNamespace: ns, Dwell: time.Hour, MaxMoveBytes: 5 << 30},
		Index:   fakeStore{},
		Kube:    fake.NewClientset(),
		Log:     zap.NewNop(),
		Metrics: metrics.New(prometheus.NewRegistry(), "test"),
	}
	var patches []patchRecord
	r.Dyn = dynClient(t, &patches)
	r.since = map[string]time.Time{"gone": time.Now()}
	if err := r.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(r.since) != 0 {
		t.Fatalf("dwell state leaked for a deleted volume: %v", r.since)
	}
}

func rwxVolume() index.Volume {
	return index.Volume{
		Name: "pvc-rwx", AttachedNode: "tc-w1", DataLocality: "disabled", AccessMode: "rwx",
		ActualSize: 600 << 30, Namespace: "media", PVCName: "media-downloads",
		PodNames: []string{"qbittorrent-1"},
	}
}

// strandedStore puts the share-manager on tc-w1 while both replicas sit elsewhere.
func strandedStore() fakeStore {
	v := rwxVolume()
	return fakeStore{
		volumes: []index.Volume{v},
		onDisk:  map[string][]string{v.Name: {"pi-cp1", "pi-cp2"}},
		shares:  map[string]string{v.Name: "tc-w1"},
	}
}

// deletedPods runs one pass and returns the names of the share-manager pods it deleted.
func deletedPods(t *testing.T, store fakeStore, tweak func(*Reconciler)) []string {
	t.Helper()
	var patches []patchRecord
	kube := fake.NewClientset()
	r := &Reconciler{
		Cfg: config.Config{
			LabelKey: "longhorn-replica-affinity/enabled", LabelValue: "true",
			LonghornNamespace: ns, Dwell: time.Hour, MaxMoveBytes: 5 << 30,
			MaxBorrow: time.Hour, FlipDataLocality: true, MoveShareManager: true,
		},
		Index:   store,
		Kube:    kube,
		Dyn:     dynClient(t, &patches),
		Log:     zap.NewNop(),
		Metrics: metrics.New(prometheus.NewRegistry(), "test"),
	}
	if tweak != nil {
		tweak(r)
	}
	if err := r.pass(context.Background()); err != nil {
		t.Fatal(err)
	}

	if len(patches) != 0 {
		t.Fatalf("an rwx volume must never be copied, got %v", patches)
	}
	var out []string
	for _, a := range kube.Actions() {
		if d, ok := a.(k8stesting.DeleteAction); ok && d.GetResource().Resource == "pods" {
			out = append(out, d.GetName())
		}
	}
	return out
}

func stale() func(*Reconciler) {
	return func(r *Reconciler) { r.since = map[string]time.Time{"pvc-rwx": time.Now().Add(-2 * time.Hour)} }
}

// unfixableReason reads the lra_volume_unfixable reason label set for a pvc.
func unfixableReason(t *testing.T, g prometheus.Gatherer, pvc string) []string {
	t.Helper()
	families, err := g.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range families {
		if f.GetName() != "lra_volume_unfixable" {
			continue
		}
		for _, m := range f.GetMetric() {
			if m.GetGauge().GetValue() == 0 {
				continue
			}
			for _, l := range m.GetLabel() {
				if l.GetName() == "pvc" && l.GetValue() == pvc {
					out = append(out, labelValue(m, "reason"))
				}
			}
		}
	}
	return out
}

func labelValue(m *dto.Metric, name string) string {
	for _, l := range m.GetLabel() {
		if l.GetName() == name {
			return l.GetValue()
		}
	}
	return ""
}

func TestShareManagerMovedOnceStranded(t *testing.T) {
	t.Parallel()
	// Stranded off its replicas for longer than the dwell, so it gets deleted.
	got := deletedPods(t, strandedStore(), stale())
	if len(got) != 1 || got[0] != "share-manager-pvc-rwx" {
		t.Fatalf("want the share-manager deleted once, got %v", got)
	}
}

func TestShareManagerNotMovedWithinDwell(t *testing.T) {
	t.Parallel()
	if got := deletedPods(t, strandedStore(), nil); len(got) != 0 {
		t.Fatalf("first sighting must only start the clock, got %v", got)
	}
}

func TestShareManagerNotMovedWhenAlreadyOnAReplicaNode(t *testing.T) {
	t.Parallel()
	s := strandedStore()
	s.shares["pvc-rwx"] = "pi-cp2"
	if got := deletedPods(t, s, stale()); len(got) != 0 {
		t.Fatalf("already on its data, got %v", got)
	}
}

func TestShareManagerNotMovedWhenReplicasAreStoppedButLocal(t *testing.T) {
	t.Parallel()
	// The running view is empty during the detach cycle, so the on-disk view decides.
	s := strandedStore()
	s.shares["pvc-rwx"] = "pi-cp1"
	s.replicas = map[string][]string{"pvc-rwx": {}}
	if got := deletedPods(t, s, stale()); len(got) != 0 {
		t.Fatalf("a stopped replica still holds the data, got %v", got)
	}
}

func TestShareManagerMovedAtMostOncePerMaxBorrow(t *testing.T) {
	t.Parallel()
	reg := prometheus.NewRegistry()
	got := deletedPods(t, strandedStore(), func(r *Reconciler) {
		r.Metrics = metrics.New(reg, "test")
		r.since = map[string]time.Time{"pvc-rwx": time.Now().Add(-2 * time.Hour)}
		r.moved = map[string]time.Time{"pvc-rwx": time.Now().Add(-5 * time.Minute)}
	})
	if len(got) != 0 {
		t.Fatalf("a second delete inside MaxBorrow would be an outage loop, got %v", got)
	}
	if reasons := unfixableReason(t, reg, "media-downloads"); len(reasons) != 1 || reasons[0] != "rwx-share-manager-moves" {
		t.Fatalf("want it reported unfixable while the cooldown holds, got %v", reasons)
	}
}

func TestShareManagerMovedAgainAfterMaxBorrow(t *testing.T) {
	t.Parallel()
	got := deletedPods(t, strandedStore(), func(r *Reconciler) {
		r.since = map[string]time.Time{"pvc-rwx": time.Now().Add(-2 * time.Hour)}
		r.moved = map[string]time.Time{"pvc-rwx": time.Now().Add(-3 * time.Hour)}
	})
	if len(got) != 1 {
		t.Fatalf("the cooldown has expired, got %v", got)
	}
}

func TestShareManagerNotMovedWhenKnobIsOff(t *testing.T) {
	t.Parallel()
	reg := prometheus.NewRegistry()
	got := deletedPods(t, strandedStore(), func(r *Reconciler) {
		r.Metrics = metrics.New(reg, "test")
		r.Cfg.MoveShareManager = false
		r.since = map[string]time.Time{"pvc-rwx": time.Now().Add(-2 * time.Hour)}
	})
	if len(got) != 0 {
		t.Fatalf("LRA_MOVE_SHARE_MANAGER=false must only report, got %v", got)
	}
	if reasons := unfixableReason(t, reg, "media-downloads"); len(reasons) != 1 || reasons[0] != "rwx-share-manager-moves" {
		t.Fatalf("want the old reporting behaviour, got %v", reasons)
	}
}

func TestShareManagerCooldownForgottenWithTheVolume(t *testing.T) {
	t.Parallel()
	r := &Reconciler{
		Cfg:     config.Config{LonghornNamespace: ns, Dwell: time.Hour, MoveShareManager: true},
		Index:   fakeStore{},
		Kube:    fake.NewClientset(),
		Log:     zap.NewNop(),
		Metrics: metrics.New(prometheus.NewRegistry(), "test"),
	}
	var patches []patchRecord
	r.Dyn = dynClient(t, &patches)
	r.moved = map[string]time.Time{"gone": time.Now()}
	if err := r.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(r.moved) != 0 {
		t.Fatalf("cooldown state leaked for a deleted volume: %v", r.moved)
	}
}
