// Package operator is gitdb-operator's controller (M4.K1): it runs a NodeSet's nodes through
// their lifecycle on Kubernetes.
//
//   - Adding: a new id (never reused), its PostgreSQL login, two certificates, a disk and a pod.
//     The node registers itself on its first heartbeat.
//   - Retiring (scale down, or spec.retire): `node drain`, keep serving until PostgreSQL shows no
//     replica left on it, then remove the pod, mark it dead, disable its login, and delete its
//     certificates and disk. A replacement comes up at once when the set is short.
//   - Losing: a node the reconciler declared dead, whose host's Kubernetes Node is gone, or whose
//     pod can't be scheduled for spec.replaceAfter is marked dead and removed; the reconciler
//     re-replicates its repos and the operator adds a new node.
//   - Rolling: when the pod spec or version changes, one node at a time, only after the gating
//     Deployment (the reconciler) has rolled out at the version, only while every node is ready
//     and no repo is below quorum. Deployments gated after the nodes (the routers) stay paused
//     until every node runs the version.
//
// Rebalancing is not done: the reconciler has no primitive to move one replica, so a new node
// fills as repos are created and as other nodes are retired (docs/ops/kubernetes.md).
package operator

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/hyperspike/gitdb/internal/operator/api/v1alpha1"
	"github.com/hyperspike/gitdb/internal/store"
)

// DB is what the operator does in PostgreSQL (store.OperatorStore).
type DB interface {
	Nodes(ctx context.Context) ([]store.OperatorNode, error)
	BelowQuorum(ctx context.Context, quorum int, alive time.Duration) (int, error)
	SetNodeState(ctx context.Context, id, action string) (string, error)
	EnsureNodeLogin(ctx context.Context, id string) (bool, error)
	DisableNodeLogin(ctx context.Context, id string) error
	SetNodeDomain(ctx context.Context, id, zone, host string) error
}

// Reconciler reconciles NodeSets.
type Reconciler struct {
	Client client.Client
	// Reader reads the NodeSet and its disks past the informer cache, so a disk created in the
	// last pass is always seen and no serial is handed out twice. Nil uses Client.
	Reader client.Reader
	DB     DB
	Log    *slog.Logger
	// ManageLogins creates and disables node_<id> logins; off when they are provisioned
	// elsewhere (PostgreSQL before 16, or a managed database).
	ManageLogins bool
	// Alive is heartbeat_ttl: a node whose heartbeat is older doesn't count towards quorum.
	Alive time.Duration
	// Resync is how often a NodeSet is looked at with nothing changing in Kubernetes:
	// PostgreSQL (drains finishing, quorum) sends no events.
	Resync time.Duration
	Now    func() time.Time
}

// member is one node of the set, from its PVC.
type member struct {
	id     string
	serial int32
	phase  string
	pvc    *corev1.PersistentVolumeClaim
	pod    *corev1.Pod
	db     *store.OperatorNode
}

func (m *member) ready() bool {
	if m.pod == nil || m.pod.DeletionTimestamp != nil {
		return false
	}
	for _, c := range m.pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// Reconcile is one pass over a NodeSet.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var ns v1alpha1.NodeSet
	if err := r.reader().Get(ctx, req.NamespacedName, &ns); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if ns.DeletionTimestamp != nil {
		return ctrl.Result{}, nil // pods and certificates go with it; disks stay (data)
	}
	log := r.Log.With("nodeset", req.String())
	orig := ns.Status.DeepCopy()
	members, nextSerial, belowQuorum, err := r.observe(ctx, &ns)
	if err != nil {
		r.setCondition(&ns, "DatabaseReachable", metav1.ConditionFalse, "Error", err.Error())
		_ = r.writeStatus(ctx, &ns, orig, members, nextSerial, -1)
		return ctrl.Result{RequeueAfter: r.Resync}, err
	}
	r.setCondition(&ns, "DatabaseReachable", metav1.ConditionTrue, "Connected", "")

	if err := r.markLost(ctx, &ns, members, log); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.retire(ctx, &ns, members, log); err != nil {
		return ctrl.Result{}, err
	}
	// Short of replicas: add nodes.
	active := countPhase(members, PhaseActive)
	for ; active < int(ns.Spec.Replicas); active++ {
		m, err := r.add(ctx, &ns, nextSerial, log)
		if err != nil {
			return ctrl.Result{}, err
		}
		nextSerial++
		members = append(members, m)
	}
	for _, m := range members {
		if err := r.ensure(ctx, &ns, m); err != nil {
			return ctrl.Result{}, fmt.Errorf("node %s: %w", m.id, err)
		}
	}
	if err := r.finishRetired(ctx, &ns, members, log); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.roll(ctx, &ns, members, belowQuorum, log); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.writeStatus(ctx, &ns, orig, members, nextSerial, belowQuorum); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.releaseAfter(ctx, &ns, log); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: r.Resync}, nil
}

func (r *Reconciler) reader() client.Reader {
	if r.Reader != nil {
		return r.Reader
	}
	return r.Client
}

// observe reads the set's PVCs and pods and the nodes table.
func (r *Reconciler) observe(ctx context.Context, ns *v1alpha1.NodeSet) ([]*member, int32, int, error) {
	sel := client.MatchingLabels{LabelNodeSet: ns.Name, LabelManaged: "gitdb-operator"}
	var pvcs corev1.PersistentVolumeClaimList
	if err := r.reader().List(ctx, &pvcs, client.InNamespace(ns.Namespace), sel); err != nil {
		return nil, 0, 0, err
	}
	var pods corev1.PodList
	if err := r.Client.List(ctx, &pods, client.InNamespace(ns.Namespace), sel); err != nil {
		return nil, 0, 0, err
	}
	byID := map[string]*corev1.Pod{}
	for i := range pods.Items {
		byID[pods.Items[i].Labels[LabelNodeID]] = &pods.Items[i]
	}
	next := ns.Status.NextSerial
	var members []*member
	for i := range pvcs.Items {
		pvc := &pvcs.Items[i]
		id := pvc.Labels[LabelNodeID]
		serial, ok := Serial(ns.Name, id)
		if !ok || pvc.DeletionTimestamp != nil {
			continue
		}
		next = max(next, serial+1)
		phase := PhaseActive
		switch pvc.Annotations[AnnPhase] {
		case "retiring":
			phase = PhaseRetiring
		case "lost":
			phase = PhaseLost
		}
		members = append(members, &member{id: id, serial: serial, phase: phase, pvc: pvc, pod: byID[id]})
	}
	slices.SortFunc(members, func(a, b *member) int { return cmp.Compare(a.serial, b.serial) })

	rows, err := r.DB.Nodes(ctx)
	if err != nil {
		return members, next, 0, err
	}
	for i := range rows {
		// Ids PostgreSQL knows are never reused, whatever happened to their PVCs.
		if s, ok := Serial(ns.Name, rows[i].ID); ok {
			next = max(next, s+1)
		}
		for _, m := range members {
			if m.id == rows[i].ID {
				m.db = &rows[i]
			}
		}
	}
	q := int(ns.Spec.Gates.Quorum)
	if q == 0 {
		q = 2
	}
	below, err := r.DB.BelowQuorum(ctx, q, r.Alive)
	return members, next, below, err
}

// markLost marks dead the nodes that won't come back.
func (r *Reconciler) markLost(ctx context.Context, ns *v1alpha1.NodeSet, members []*member, log *slog.Logger) error {
	for _, m := range members {
		if m.phase == PhaseLost {
			continue
		}
		reason := ""
		switch {
		case m.db != nil && m.db.State == "dead":
			reason = "dead in PostgreSQL"
		default:
			var err error
			if reason, err = r.hostGone(ctx, ns, m); err != nil {
				return err
			}
		}
		if reason == "" {
			continue
		}
		log.Warn("node lost; replacing it", "node", m.id, "reason", reason)
		if m.db != nil && m.db.State != "dead" {
			if _, err := r.DB.SetNodeState(ctx, m.id, "dead"); err != nil {
				return fmt.Errorf("node %s: mark dead: %w", m.id, err)
			}
			m.db.State = "dead"
		}
		if err := r.setPhase(ctx, m, "lost"); err != nil {
			return err
		}
		m.phase = PhaseLost
	}
	return nil
}

// hostGone says why a node's disk can't come back, or "".
func (r *Reconciler) hostGone(ctx context.Context, ns *v1alpha1.NodeSet, m *member) (string, error) {
	if m.pvc.Spec.VolumeName != "" {
		var pv corev1.PersistentVolume
		err := r.Client.Get(ctx, types.NamespacedName{Name: m.pvc.Spec.VolumeName}, &pv)
		switch {
		case apierrors.IsNotFound(err):
			return "its PersistentVolume is gone", nil
		case err != nil:
			return "", err
		}
		if host := pvHost(&pv); host != "" {
			var node corev1.Node
			err := r.Client.Get(ctx, types.NamespacedName{Name: host}, &node)
			if apierrors.IsNotFound(err) {
				return "its disk's Kubernetes Node " + host + " is gone", nil
			} else if err != nil {
				return "", err
			}
		}
	}
	if ns.Spec.ReplaceAfter == nil || m.pod == nil || m.pod.Status.Phase != corev1.PodPending {
		return "", nil
	}
	for _, c := range m.pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse &&
			r.Now().Sub(c.LastTransitionTime.Time) > ns.Spec.ReplaceAfter.Duration {
			return "unschedulable for over " + ns.Spec.ReplaceAfter.Duration.String() + ": " + c.Message, nil
		}
	}
	return "", nil
}

// pvHost is the host a local PersistentVolume is pinned to.
func pvHost(pv *corev1.PersistentVolume) string {
	if pv.Spec.NodeAffinity == nil || pv.Spec.NodeAffinity.Required == nil {
		return ""
	}
	for _, t := range pv.Spec.NodeAffinity.Required.NodeSelectorTerms {
		for _, e := range t.MatchExpressions {
			if e.Key == corev1.LabelHostname && e.Operator == corev1.NodeSelectorOpIn && len(e.Values) == 1 {
				return e.Values[0]
			}
		}
	}
	return ""
}

// retire starts draining the nodes spec.retire names, then the newest while there are too
// many active ones.
func (r *Reconciler) retire(ctx context.Context, ns *v1alpha1.NodeSet, members []*member, log *slog.Logger) error {
	var pick []*member
	for _, m := range members {
		if m.phase == PhaseActive && slices.Contains(ns.Spec.Retire, m.id) {
			pick = append(pick, m)
		}
	}
	extra := countPhase(members, PhaseActive) - len(pick) - int(ns.Spec.Replicas)
	for i := len(members) - 1; i >= 0 && extra > 0; i-- {
		if m := members[i]; m.phase == PhaseActive && !slices.Contains(pick, m) {
			pick = append(pick, m)
			extra--
		}
	}
	for _, m := range pick {
		log.Info("retiring node", "node", m.id)
		if m.db != nil && m.db.State == "active" {
			if _, err := r.DB.SetNodeState(ctx, m.id, "drain"); err != nil {
				return fmt.Errorf("node %s: drain: %w", m.id, err)
			}
			m.db.State = "draining"
		}
		if err := r.setPhase(ctx, m, "retiring"); err != nil {
			return err
		}
		m.phase = PhaseRetiring
	}
	return nil
}

// add creates a new node's disk; ensure does the rest.
func (r *Reconciler) add(ctx context.Context, ns *v1alpha1.NodeSet, serial int32, log *slog.Logger) (*member, error) {
	id := NodeID(ns.Name, serial)
	pvc := PVC(ns, id)
	// No owner: deleting the NodeSet must not delete data.
	if err := r.Client.Create(ctx, pvc); err != nil {
		return nil, fmt.Errorf("node %s: create disk: %w", id, err)
	}
	log.Info("adding node", "node", id)
	return &member{id: id, serial: serial, phase: PhaseActive, pvc: pvc}, nil
}

// ensure gives an active or retiring node its login, certificates and pod.
func (r *Reconciler) ensure(ctx context.Context, ns *v1alpha1.NodeSet, m *member) error {
	if m.phase == PhaseLost {
		return nil
	}
	if r.ManageLogins {
		if _, err := r.DB.EnsureNodeLogin(ctx, m.id); err != nil {
			return fmt.Errorf("login: %w", err)
		}
	}
	for _, c := range Certificates(ns, m.id) {
		if err := r.apply(ctx, ns, c); err != nil {
			return fmt.Errorf("certificate %s: %w", c.GetName(), err)
		}
	}
	if m.pod != nil {
		if m.pod.DeletionTimestamp == nil && (m.pod.Status.Phase == corev1.PodFailed || m.pod.Status.Phase == corev1.PodSucceeded) {
			// Evicted or otherwise finished: make room for a new one.
			return client.IgnoreNotFound(r.Client.Delete(ctx, m.pod))
		}
		return r.publishDomain(ctx, m)
	}
	if m.phase == PhaseRetiring && m.db != nil && m.db.Replicas == 0 {
		return nil // done; finishRetired removes it
	}
	pod := Pod(ns, m.id)
	if err := controllerutil.SetControllerReference(ns, pod, r.Client.Scheme()); err != nil {
		return err
	}
	if err := r.Client.Create(ctx, pod); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create pod: %w", err)
	}
	m.pod = pod
	return nil
}

// publishDomain writes where a node runs into its nodes row, for the reconciler to spread
// replicas by (design §7, "Placement"): its pod's Kubernetes node as the host, and that
// node's topology.kubernetes.io/zone label as the zone. A local disk pins the pod to its host,
// so this changes only when a node is first scheduled or its Kubernetes node is relabelled.
func (r *Reconciler) publishDomain(ctx context.Context, m *member) error {
	host := m.pod.Spec.NodeName
	if host == "" || m.db == nil || m.db.State == "dead" {
		return nil
	}
	var kn corev1.Node
	if err := r.Client.Get(ctx, types.NamespacedName{Name: host}, &kn); err != nil {
		return client.IgnoreNotFound(err) // gone: markLost's business
	}
	zone := kn.Labels[corev1.LabelTopologyZone]
	if m.db.Zone == zone && m.db.Host == host {
		return nil
	}
	if err := r.DB.SetNodeDomain(ctx, m.id, zone, host); err != nil {
		return fmt.Errorf("failure domain: %w", err)
	}
	m.db.Zone, m.db.Host = zone, host
	return nil
}

// apply creates or updates a certificate's spec.
func (r *Reconciler) apply(ctx context.Context, ns *v1alpha1.NodeSet, want *unstructured.Unstructured) error {
	if err := controllerutil.SetControllerReference(ns, want, r.Client.Scheme()); err != nil {
		return err
	}
	have := &unstructured.Unstructured{}
	have.SetGroupVersionKind(want.GroupVersionKind())
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(want), have)
	if apierrors.IsNotFound(err) {
		return r.Client.Create(ctx, want)
	} else if err != nil {
		return err
	}
	if equalJSON(have.Object["spec"], want.Object["spec"]) {
		return nil
	}
	have.Object["spec"] = want.Object["spec"]
	return r.Client.Update(ctx, have)
}

// finishRetired removes retiring nodes that hold no replicas, and lost nodes.
func (r *Reconciler) finishRetired(ctx context.Context, ns *v1alpha1.NodeSet, members []*member, log *slog.Logger) error {
	for _, m := range members {
		switch {
		case m.phase == PhaseLost:
		case m.phase == PhaseRetiring && (m.db == nil || m.db.Replicas == 0):
		default:
			continue
		}
		if m.pod != nil {
			if m.pod.DeletionTimestamp == nil {
				if err := client.IgnoreNotFound(r.Client.Delete(ctx, m.pod)); err != nil {
					return err
				}
			}
			continue // removed once the pod is gone, so it can't heartbeat after `dead`
		}
		if m.db != nil && m.db.State != "dead" {
			if _, err := r.DB.SetNodeState(ctx, m.id, "dead"); err != nil {
				return fmt.Errorf("node %s: mark dead: %w", m.id, err)
			}
		}
		if r.ManageLogins {
			if err := r.DB.DisableNodeLogin(ctx, m.id); err != nil {
				return fmt.Errorf("node %s: disable login: %w", m.id, err)
			}
		}
		for _, c := range Certificates(ns, m.id) {
			if err := client.IgnoreNotFound(r.Client.Delete(ctx, c)); err != nil {
				return err
			}
			sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: c.GetName(), Namespace: ns.Namespace}}
			if err := client.IgnoreNotFound(r.Client.Delete(ctx, sec)); err != nil {
				return err
			}
		}
		if err := client.IgnoreNotFound(r.Client.Delete(ctx, m.pvc)); err != nil {
			return err
		}
		log.Info("node removed", "node", m.id, "phase", m.phase)
		m.phase = "" // gone
	}
	return nil
}

// roll replaces one outdated active pod, when the gates allow.
func (r *Reconciler) roll(ctx context.Context, ns *v1alpha1.NodeSet, members []*member, belowQuorum int, log *slog.Logger) error {
	hash := PodHash(ns)
	var outdated *member
	for _, m := range members {
		if m.phase != PhaseActive {
			continue
		}
		if m.pod == nil || m.pod.DeletionTimestamp != nil || !m.ready() {
			r.setCondition(ns, "Rolling", metav1.ConditionFalse, "NodeNotReady", m.id+" is not ready")
			return nil
		}
		if outdated == nil && m.pod.Annotations[AnnHash] != hash {
			outdated = m
		}
	}
	if outdated == nil {
		r.setCondition(ns, "Rolling", metav1.ConditionFalse, "UpToDate", "")
		return nil
	}
	if ok, why, err := r.beforeRolledOut(ctx, ns); err != nil {
		return err
	} else if !ok {
		r.setCondition(ns, "Rolling", metav1.ConditionFalse, "WaitingForGate", why)
		return nil
	}
	if belowQuorum != 0 {
		r.setCondition(ns, "Rolling", metav1.ConditionFalse, "BelowQuorum", fmt.Sprintf("%d repos below quorum", belowQuorum))
		return nil
	}
	log.Info("rolling node", "node", outdated.id, "from", outdated.pod.Annotations[AnnVersion], "to", ns.Spec.Version)
	r.setCondition(ns, "Rolling", metav1.ConditionTrue, "Rolling", outdated.id)
	return client.IgnoreNotFound(r.Client.Delete(ctx, outdated.pod))
}

// beforeRolledOut says whether spec.gates.before has rolled out at the set's version.
func (r *Reconciler) beforeRolledOut(ctx context.Context, ns *v1alpha1.NodeSet) (bool, string, error) {
	if ns.Spec.Gates.Before == "" {
		return true, "", nil
	}
	var d appsv1.Deployment
	err := r.Client.Get(ctx, types.NamespacedName{Namespace: ns.Namespace, Name: ns.Spec.Gates.Before}, &d)
	if apierrors.IsNotFound(err) {
		return false, "deployment " + ns.Spec.Gates.Before + " not found", nil
	} else if err != nil {
		return false, "", err
	}
	if v := d.Spec.Template.Annotations[AnnVersion]; v != ns.Spec.Version {
		return false, fmt.Sprintf("%s is at version %q", d.Name, v), nil
	}
	if !rolledOut(&d) {
		return false, d.Name + " is rolling out", nil
	}
	return true, "", nil
}

func rolledOut(d *appsv1.Deployment) bool {
	want := int32(1)
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	s := d.Status
	return s.ObservedGeneration >= d.Generation && s.UpdatedReplicas == want && s.Replicas == want && s.AvailableReplicas == want
}

// releaseAfter unpauses spec.gates.after once every node runs their version.
func (r *Reconciler) releaseAfter(ctx context.Context, ns *v1alpha1.NodeSet, log *slog.Logger) error {
	if ns.Status.CurrentVersion == "" {
		return nil
	}
	for _, name := range ns.Spec.Gates.After {
		var d appsv1.Deployment
		err := r.Client.Get(ctx, types.NamespacedName{Namespace: ns.Namespace, Name: name}, &d)
		if apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
			return err
		}
		if !d.Spec.Paused || d.Spec.Template.Annotations[AnnVersion] != ns.Status.CurrentVersion {
			continue
		}
		log.Info("nodes run the release; unpausing", "deployment", name, "version", ns.Status.CurrentVersion)
		patch := client.MergeFrom(d.DeepCopy())
		d.Spec.Paused = false
		if err := r.Client.Patch(ctx, &d, patch); err != nil {
			return err
		}
	}
	return nil
}

func (r *Reconciler) setPhase(ctx context.Context, m *member, phase string) error {
	patch := client.MergeFrom(m.pvc.DeepCopy())
	if m.pvc.Annotations == nil {
		m.pvc.Annotations = map[string]string{}
	}
	m.pvc.Annotations[AnnPhase] = phase
	return r.Client.Patch(ctx, m.pvc, patch)
}

func (r *Reconciler) writeStatus(ctx context.Context, ns *v1alpha1.NodeSet, before *v1alpha1.NodeSetStatus, members []*member, next int32, below int) error {
	st := &ns.Status
	st.ObservedGeneration, st.NextSerial = ns.Generation, next
	st.ActiveNodes, st.ReadyNodes, st.RetiringNodes, st.UpdatedNodes = 0, 0, 0, 0
	if below >= 0 {
		st.BelowQuorum = int32(below) // #nosec G115 -- a count of repos
	}
	st.Nodes = st.Nodes[:0]
	hash := PodHash(ns)
	for _, m := range members {
		if m.phase == "" {
			continue
		}
		s := v1alpha1.NodeStatus{ID: m.id, Phase: m.phase, Ready: m.ready()}
		if m.db != nil {
			s.State, s.Replicas, s.Zone = m.db.State, int32(m.db.Replicas), m.db.Zone // #nosec G115
		}
		if m.pod != nil {
			s.Version, s.Host = m.pod.Annotations[AnnVersion], m.pod.Spec.NodeName
		}
		switch m.phase {
		case PhaseActive:
			st.ActiveNodes++
			if s.Ready {
				st.ReadyNodes++
			}
			if m.pod != nil && m.pod.Annotations[AnnHash] == hash && s.Ready {
				st.UpdatedNodes++
			}
		case PhaseRetiring:
			st.RetiringNodes++
		}
		st.Nodes = append(st.Nodes, s)
	}
	if st.ActiveNodes == ns.Spec.Replicas && st.UpdatedNodes == st.ActiveNodes {
		st.CurrentVersion = ns.Spec.Version
	} else if st.CurrentVersion == ns.Spec.Version {
		st.CurrentVersion = "" // a new pod spec at the same version is still rolling
	}
	avail := metav1.ConditionFalse
	if st.ReadyNodes >= ns.Spec.Replicas {
		avail = metav1.ConditionTrue
	}
	r.setCondition(ns, "Available", avail, "ReadyNodes", fmt.Sprintf("%d of %d nodes ready", st.ReadyNodes, ns.Spec.Replicas))
	if equalJSON(before, st) {
		return nil
	}
	err := r.Client.Status().Update(ctx, ns)
	if apierrors.IsConflict(err) {
		return nil // the next pass writes it
	}
	return err
}

func (r *Reconciler) setCondition(ns *v1alpha1.NodeSet, typ string, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&ns.Status.Conditions, metav1.Condition{
		Type: typ, Status: status, Reason: reason, Message: msg, ObservedGeneration: ns.Generation,
	})
}

func countPhase(members []*member, phase string) int {
	n := 0
	for _, m := range members {
		if m.phase == phase {
			n++
		}
	}
	return n
}
