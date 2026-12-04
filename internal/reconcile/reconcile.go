// Package reconcile moves data to the pod in the one case the webhook cannot help: a pod
// pinned by a hard constraint, on a node with no replica of its volume.
package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.uber.org/zap"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/yama6a/gokit/v2/jobmetrics"

	"github.com/yama6a/longhorn-replica-affinity/internal/config"
	"github.com/yama6a/longhorn-replica-affinity/internal/index"
	"github.com/yama6a/longhorn-replica-affinity/internal/metrics"
)

// bestEffort is the only dataLocality that makes Longhorn rebuild a replica onto the
// pod's node.
const bestEffort = "best-effort"

// Store is the slice of the index the reconciler needs, as an interface so the decision
// logic is testable without informers.
type Store interface {
	AttachedVolumes() []index.Volume
	ReplicaNodes(volume string) []string
	ReplicaNodesOnDisk(volume string) []string
	ShareManagerPod(volume string) (name, node string, ok bool)
}

// Reconciler borrows a volume's dataLocality long enough to pull one replica local, then
// puts it back.
type Reconciler struct {
	Cfg     config.Config
	Index   Store
	Dyn     dynamic.Interface
	Kube    kubernetes.Interface
	Metrics *metrics.Metrics
	Job     *jobmetrics.Job
	Log     *zap.Logger

	since    map[string]time.Time
	borrowed map[string]time.Time // when each in-flight borrow started, for the backstop
	moved    map[string]time.Time // when each share-manager was last deleted, for the cooldown
	now      func() time.Time     // swapped in tests to step over the dwell window
}

// Run reconciles on a ticker until ctx is cancelled.
func (r *Reconciler) Run(ctx context.Context) error {
	r.init()
	t := time.NewTicker(r.Cfg.ReconcileInterval)
	defer t.Stop()
	for {
		start := time.Now()
		r.Job.Observe(start, r.pass(ctx))
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

func (r *Reconciler) init() {
	if r.since == nil {
		r.since = map[string]time.Time{}
	}
	if r.borrowed == nil {
		r.borrowed = map[string]time.Time{}
	}
	if r.moved == nil {
		r.moved = map[string]time.Time{}
	}
	if r.now == nil {
		r.now = time.Now
	}
}

// pass reconciles every attached volume once. It returns the API errors it met, joined.
func (r *Reconciler) pass(ctx context.Context) error {
	r.init()
	r.Metrics.ResetVolumes()
	seen := map[string]struct{}{}
	var errs []error

	for _, v := range r.Index.AttachedVolumes() {
		seen[v.Name] = struct{}{}
		if err := r.volume(ctx, v); err != nil {
			r.Log.Error("reconcile volume", zap.String("volume", v.Name), zap.Error(err))
			errs = append(errs, err)
		}
	}

	for _, m := range []map[string]time.Time{r.since, r.moved} {
		for name := range m {
			if _, ok := seen[name]; !ok {
				delete(m, name)
			}
		}
	}
	return errors.Join(errs...)
}

func (r *Reconciler) volume(ctx context.Context, v index.Volume) error {
	nodes := r.Index.ReplicaNodes(v.Name)
	if v.RWX() {
		// Longhorn stops every replica while it recreates a share-manager, so the
		// running-only view would drop this gauge to 0 for those seconds.
		nodes = r.Index.ReplicaNodesOnDisk(v.Name)
	}
	// For rwx the attached node is the share-manager's, so this measures the hop from
	// the share-manager to its replicas, which every consumer of the volume pays.
	isLocal := slices.Contains(nodes, v.AttachedNode)
	r.Metrics.SetLocal(v.Namespace, v.PVCName, v.AttachedNode, v.AccessMode, isLocal)

	switch {
	case v.RWX():
		return r.considerShareManagerMove(ctx, v)
	case v.Restore != "":
		delete(r.since, v.Name)
		return r.considerRestore(ctx, v, isLocal, len(nodes))
	case isLocal:
		delete(r.since, v.Name)
		return nil
	default:
		return r.considerBorrow(ctx, v)
	}
}

// considerShareManagerMove deletes a share-manager stranded off its replicas, so the webhook places
// the new one on a replica node. The delete stalls every NFS mount, hence the dwell and the cooldown.
func (r *Reconciler) considerShareManagerMove(ctx context.Context, v index.Volume) error {
	pod, node, nodes, stranded := r.strandedShareManager(v)
	if !stranded {
		delete(r.since, v.Name)
		return nil
	}
	if !r.moveDue(v) {
		return nil
	}

	err := r.Kube.CoreV1().Pods(r.Cfg.LonghornNamespace).Delete(ctx, pod, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete share-manager %s: %w", pod, err)
	}
	r.moved[v.Name] = r.now()
	delete(r.since, v.Name)
	r.Metrics.ShareManagerMove(v.Namespace, v.PVCName)
	r.Log.Info("deleting share-manager so Longhorn recreates it on a node holding a replica",
		zap.String("volume", v.Name), zap.String("pvc", v.Namespace+"/"+v.PVCName),
		zap.String("node", node), zap.Strings("replica_nodes", nodes))
	return nil
}

func (r *Reconciler) strandedShareManager(v index.Volume) (pod, node string, nodes []string, ok bool) {
	pod, node, found := r.Index.ShareManagerPod(v.Name)
	if !found {
		return "", "", nil, false // mid-recreation: nothing to judge and nothing to delete
	}
	nodes = r.Index.ReplicaNodesOnDisk(v.Name)
	if len(nodes) == 0 || slices.Contains(nodes, node) {
		return "", "", nil, false
	}
	return pod, node, nodes, true
}

func (r *Reconciler) moveDue(v index.Volume) bool {
	if !r.Cfg.MoveShareManager {
		r.Metrics.SetUnfixable(v.Namespace, v.PVCName, v.AccessMode, "rwx-share-manager-moves")
		return false
	}

	first, started := r.since[v.Name]
	if !started {
		r.since[v.Name] = r.now()
		return false
	}
	if r.now().Sub(first) < r.Cfg.Dwell {
		return false
	}

	// One delete per MaxBorrow, or a volume whose replica nodes the scheduler refuses loses
	// its share-manager on every pass.
	if last, ever := r.moved[v.Name]; ever && r.now().Sub(last) < r.Cfg.MaxBorrow {
		r.Metrics.SetUnfixable(v.Namespace, v.PVCName, v.AccessMode, "rwx-share-manager-moves")
		return false
	}
	return true
}

func (r *Reconciler) considerBorrow(ctx context.Context, v index.Volume) error {
	ok, err := r.borrowable(ctx, v)
	if !ok {
		return err
	}

	first, ok := r.since[v.Name]
	if !ok {
		r.since[v.Name] = r.now()
		return nil
	}
	if r.now().Sub(first) < r.Cfg.Dwell {
		return nil
	}

	if err := r.patch(ctx, v.Name, bestEffort, v.DataLocality); err != nil {
		return fmt.Errorf("borrow dataLocality: %w", err)
	}
	r.borrowed[v.Name] = r.now()
	r.Metrics.Flip("borrow")
	r.Log.Info("borrowing dataLocality to pull a replica local",
		zap.String("volume", v.Name), zap.String("pvc", v.Namespace+"/"+v.PVCName),
		zap.String("node", v.AttachedNode), zap.Int64("bytes", v.ActualSize),
		zap.String("restore_to", v.DataLocality))
	return nil
}

func (r *Reconciler) borrowable(ctx context.Context, v index.Volume) (bool, error) {
	if !r.Cfg.FlipDataLocality || v.Restore != "" {
		return false, nil // already borrowed, Longhorn is mid-rebuild
	}

	// Never copy an rwx volume. pass moves its share-manager instead.
	if v.RWX() {
		return false, nil
	}

	opted, err := r.optedIn(ctx, v)
	if err != nil {
		return false, fmt.Errorf("check opt-in: %w", err)
	}
	if !opted {
		return false, nil
	}

	if v.DataLocality != "disabled" {
		// Already best-effort or strict-local, so Longhorn owns the outcome.
		r.Metrics.SetUnfixable(v.Namespace, v.PVCName, v.AccessMode, "longhorn-managed")
		return false, nil
	}
	if v.ActualSize > r.Cfg.MaxMoveBytes {
		r.Metrics.SetUnfixable(v.Namespace, v.PVCName, v.AccessMode, "too-large")
		return false, nil
	}
	return true, nil
}

// considerRestore ends a borrow only after Longhorn drops the surplus remote replica. Restoring
// earlier leaves the volume over-replicated for good, because dataLocality disabled never trims.
func (r *Reconciler) considerRestore(ctx context.Context, v index.Volume, isLocal bool, have int) error {
	held := time.Duration(0)
	if started, ok := r.borrowed[v.Name]; ok {
		held = r.now().Sub(started)
	}
	overReplicated := v.WantReplicas > 0 && have > v.WantReplicas

	switch {
	case isLocal && !overReplicated:
	case held > r.Cfg.MaxBorrow:
		// Give up waiting rather than leave best-effort on: that would drag a copy on
		// every future reschedule, which is worse than one surplus replica.
		r.Log.Warn("borrow held too long, restoring anyway",
			zap.String("volume", v.Name), zap.String("pvc", v.Namespace+"/"+v.PVCName),
			zap.Bool("local", isLocal), zap.Int("replicas", have),
			zap.Int("want", v.WantReplicas), zap.Duration("held", held))
	default:
		return nil // still rebuilding, or Longhorn has not trimmed the surplus yet
	}

	if err := r.patch(ctx, v.Name, v.Restore, ""); err != nil {
		return fmt.Errorf("restore dataLocality: %w", err)
	}
	delete(r.borrowed, v.Name)
	r.Metrics.Flip("restore")
	r.Log.Info("replica is local and replica count is back to normal, dataLocality restored",
		zap.String("volume", v.Name), zap.String("pvc", v.Namespace+"/"+v.PVCName),
		zap.String("value", v.Restore))
	return nil
}

// patch sets spec.dataLocality. A non-empty restore parks the previous value in the annotation,
// and an empty one clears it.
func (r *Reconciler) patch(ctx context.Context, name, locality, restore string) error {
	ann := map[string]any{r.Cfg.RestoreAnnotation(): nil}
	if restore != "" {
		ann[r.Cfg.RestoreAnnotation()] = restore
	}
	body, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"annotations": ann},
		"spec":     map[string]any{"dataLocality": locality},
	})
	if err != nil {
		return fmt.Errorf("marshal patch: %w", err)
	}
	_, err = r.Dyn.Resource(index.VolumeGVR).Namespace(r.Cfg.LonghornNamespace).
		Patch(ctx, name, types.MergePatchType, body, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("patch volume %s: %w", name, err)
	}
	return nil
}

// optedIn reports whether any pod consuming the volume carries the opt-in label. A
// labelled pod still off its data means the preference lost to something hard.
func (r *Reconciler) optedIn(ctx context.Context, v index.Volume) (bool, error) {
	if v.Namespace == "" || len(v.PodNames) == 0 {
		return false, nil
	}
	for _, name := range v.PodNames {
		pod, err := r.Kube.CoreV1().Pods(v.Namespace).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("get pod %s/%s: %w", v.Namespace, name, err)
		}
		if pod.Labels[r.Cfg.LabelKey] == r.Cfg.LabelValue {
			return true, nil
		}
	}
	return false, nil
}
