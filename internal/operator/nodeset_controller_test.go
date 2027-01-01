package operator

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/hyperspike/gitdb/internal/operator/api/v1alpha1"
	"github.com/hyperspike/gitdb/internal/store"
)

// fakeDB is the nodes table, as far as the operator sees it.
type fakeDB struct {
	mu      sync.Mutex
	nodes   map[string]*store.OperatorNode
	below   int
	logins  map[string]bool // login → can log in
	actions []string
	domains int // SetNodeDomain calls
}

func newFakeDB() *fakeDB {
	return &fakeDB{nodes: map[string]*store.OperatorNode{}, logins: map[string]bool{}}
}

func (f *fakeDB) Nodes(context.Context) ([]store.OperatorNode, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.OperatorNode
	for _, n := range f.nodes {
		out = append(out, *n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *fakeDB) BelowQuorum(context.Context, int, time.Duration) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.below, nil
}

func (f *fakeDB) SetNodeState(_ context.Context, id, action string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.nodes[id]
	if !ok {
		return "", fmt.Errorf("no node %q", id)
	}
	prev := n.State
	n.State = map[string]string{"drain": "draining", "undrain": "active", "dead": "dead"}[action]
	f.actions = append(f.actions, action+" "+id)
	return prev, nil
}

func (f *fakeDB) EnsureNodeLogin(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, had := f.logins[store.NodeLogin(id)]
	f.logins[store.NodeLogin(id)] = true
	return !had, nil
}

func (f *fakeDB) DisableNodeLogin(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logins[store.NodeLogin(id)] = false
	return nil
}

func (f *fakeDB) SetNodeDomain(_ context.Context, id, zone, host string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n, ok := f.nodes[id]; ok {
		n.Zone, n.Host = zone, host
		f.domains++
	}
	return nil
}

// heartbeat registers a node, as its first heartbeat does.
func (f *fakeDB) heartbeat(id string, replicas int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n, ok := f.nodes[id]; ok {
		n.Replicas = replicas
		return
	}
	f.nodes[id] = &store.OperatorNode{ID: id, State: "active", Replicas: replicas}
}

func (f *fakeDB) state(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n, ok := f.nodes[id]; ok {
		return n.State
	}
	return ""
}

// fixedDB gives every NodeSet the same database.
type fixedDB struct{ db DB }

func (f fixedDB) For(context.Context, *v1alpha1.NodeSet) (DB, error) { return f.db, nil }
func (fixedDB) Forget(types.NamespacedName)                          {}

type harness struct {
	t   *testing.T
	c   client.Client
	db  *fakeDB
	r   *Reconciler
	now time.Time
}

const testNS = "gitdb"

func newHarness(t *testing.T, objs ...client.Object) *harness {
	t.Helper()
	s, err := Scheme()
	if err != nil {
		t.Fatal(err)
	}
	s.AddKnownTypeWithName(CertificateGVK, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(CertificateGVK.GroupVersion().WithKind("CertificateList"), &unstructured.UnstructuredList{})
	ns := &v1alpha1.NodeSet{
		ObjectMeta: metav1.ObjectMeta{Name: "node", Namespace: testNS, Generation: 1},
		Spec: v1alpha1.NodeSetSpec{
			Replicas: 3, Version: "1.0.0", Image: "gitdb-node:1.0.0", ServiceName: "node",
			Storage:      v1alpha1.StorageSpec{Size: resource.MustParse("10Gi")},
			Postgres:     v1alpha1.PostgresSpec{Hosts: "pg-a:5432,pg-b:5432", Database: "gitdb"},
			Certificates: v1alpha1.CertificatesSpec{Issuer: v1alpha1.IssuerRef{Name: "gitdb-ca"}},
			Gates:        v1alpha1.GatesSpec{Before: "reconciler", After: []string{"router"}},
		},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(&v1alpha1.NodeSet{}).
		WithObjects(append([]client.Object{ns}, objs...)...).Build()
	h := &harness{t: t, c: c, db: newFakeDB(), now: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)}
	h.r = &Reconciler{Client: c, DBs: fixedDB{h.db},
		ManageLogins: true, Alive: 30 * time.Second, Resync: 10 * time.Second, Now: func() time.Time { return h.now }}
	return h
}

func (h *harness) reconcile() {
	h.t.Helper()
	if _, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: testNS, Name: "node"}}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) nodeSet() *v1alpha1.NodeSet {
	h.t.Helper()
	var ns v1alpha1.NodeSet
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: "node"}, &ns); err != nil {
		h.t.Fatal(err)
	}
	return &ns
}

func (h *harness) update(f func(*v1alpha1.NodeSet)) {
	h.t.Helper()
	ns := h.nodeSet()
	f(ns)
	ns.Generation++
	if err := h.c.Update(context.Background(), ns); err != nil {
		h.t.Fatal(err)
	}
}

// pods returns the node ids with a pod, and marks every pod running and ready, as the
// kubelet would.
func (h *harness) pods() []string {
	h.t.Helper()
	var l corev1.PodList
	if err := h.c.List(context.Background(), &l, client.InNamespace(testNS)); err != nil {
		h.t.Fatal(err)
	}
	var ids []string
	for i := range l.Items {
		p := &l.Items[i]
		ids = append(ids, p.Name)
		if p.Status.Phase == "" {
			p.Status.Phase = corev1.PodRunning
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			if err := h.c.Status().Update(context.Background(), p); err != nil {
				h.t.Fatal(err)
			}
		}
	}
	sort.Strings(ids)
	return ids
}

func (h *harness) pvcs() map[string]string {
	h.t.Helper()
	var l corev1.PersistentVolumeClaimList
	if err := h.c.List(context.Background(), &l, client.InNamespace(testNS)); err != nil {
		h.t.Fatal(err)
	}
	out := map[string]string{}
	for _, p := range l.Items {
		out[p.Labels[LabelNodeID]] = p.Annotations[AnnPhase]
	}
	return out
}

func (h *harness) certs() []string {
	h.t.Helper()
	l := &unstructured.UnstructuredList{}
	l.SetGroupVersionKind(CertificateGVK.GroupVersion().WithKind("CertificateList"))
	if err := h.c.List(context.Background(), l, client.InNamespace(testNS)); err != nil {
		h.t.Fatal(err)
	}
	var out []string
	for _, c := range l.Items {
		out = append(out, c.GetName())
	}
	sort.Strings(out)
	return out
}

func eq(t *testing.T, what string, got, want any) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

// Up: three nodes with disks, pods, logins and certificates; they register by heartbeat.
func (h *harness) up() {
	h.t.Helper()
	h.reconcile()
	eq(h.t, "pods", h.pods(), []string{"node-0", "node-1", "node-2"})
	for _, id := range []string{"node-0", "node-1", "node-2"} {
		h.db.heartbeat(id, 5)
	}
	h.reconcile()
}

func TestAddNodes(t *testing.T) {
	h := newHarness(t)
	rec := events.NewFakeRecorder(16)
	h.r.Recorder = rec
	h.up()
	var added []string
	for len(rec.Events) > 0 {
		if e := <-rec.Events; strings.Contains(e, "NodeAdded") {
			added = append(added, e)
		}
	}
	eq(t, "events", added, []string{"Normal NodeAdded added node node-0", "Normal NodeAdded added node node-1", "Normal NodeAdded added node node-2"})
	eq(t, "pvcs", h.pvcs(), map[string]string{"node-0": "", "node-1": "", "node-2": ""})
	eq(t, "certs", h.certs(), []string{"node-0-mtls", "node-0-pg", "node-1-mtls", "node-1-pg", "node-2-mtls", "node-2-pg"})
	eq(t, "logins", h.db.logins, map[string]bool{"node_node-0": true, "node_node-1": true, "node_node-2": true})
	st := h.nodeSet().Status
	eq(t, "status", []any{st.NextSerial, st.ActiveNodes, st.ReadyNodes, st.CurrentVersion}, []any{3, 3, 3, "1.0.0"})

	var pod corev1.Pod
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: "node-1"}, &pod); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, e := range pod.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	eq(t, "advertise", env["GITDB_CONTROL_ADVERTISE"], "node-1.node.gitdb.svc:7001")
	eq(t, "dsn", env["GITDB_PG_DSN"], "postgres://node_node-1@pg-a:5432,pg-b:5432/gitdb?sslcert=%2Fetc%2Fgitdb%2Fpg%2Ftls.crt&sslkey=%2Fetc%2Fgitdb%2Fpg%2Ftls.key&sslmode=verify-full&sslrootcert=%2Fetc%2Fgitdb%2Fpg%2Fca.crt&target_session_attrs=read-write")
	eq(t, "hostname", pod.Spec.Hostname+"."+pod.Spec.Subdomain, "node-1.node")
	if len(pod.OwnerReferences) != 1 {
		t.Fatalf("pod owners %v", pod.OwnerReferences)
	}
	var pvc corev1.PersistentVolumeClaim
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: "data-node-1"}, &pvc); err != nil || len(pvc.OwnerReferences) != 0 {
		t.Fatalf("pvc owners %v (%v): deleting the NodeSet must keep the data", pvc.OwnerReferences, err)
	}
}

// Failure domains: once a node's pod is scheduled, its Kubernetes node and that node's zone
// label are written to the nodes row, once.
func TestPublishDomain(t *testing.T) {
	k1 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "k1", Labels: map[string]string{corev1.LabelTopologyZone: "zone-a"}}}
	k2 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "k2"}}
	h := newHarness(t, k1, k2)
	h.up()
	for id, host := range map[string]string{"node-0": "k1", "node-1": "k2", "node-2": "k1"} {
		var pod corev1.Pod
		if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: id}, &pod); err != nil {
			t.Fatal(err)
		}
		pod.Spec.NodeName = host // as the scheduler binds it
		if err := h.c.Update(context.Background(), &pod); err != nil {
			t.Fatal(err)
		}
	}
	h.reconcile()
	got := map[string]string{}
	for _, id := range []string{"node-0", "node-1", "node-2"} {
		n := h.db.nodes[id]
		got[id] = n.Zone + "/" + n.Host
	}
	eq(t, "domains", got, map[string]string{"node-0": "zone-a/k1", "node-1": "/k2", "node-2": "zone-a/k1"})
	eq(t, "status zone", h.nodeSet().Status.Nodes[0].Zone, "zone-a")
	h.reconcile()
	eq(t, "writes", h.db.domains, 3) // unchanged domains aren't written again

	k1.Labels[corev1.LabelTopologyZone] = "zone-b"
	if err := h.c.Update(context.Background(), k1); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	eq(t, "relabelled", h.db.nodes["node-0"].Zone, "zone-b")
}

// Scale down: the newest node drains, keeps serving while it holds replicas, then goes.
func TestScaleDown(t *testing.T) {
	h := newHarness(t)
	h.up()
	h.update(func(ns *v1alpha1.NodeSet) { ns.Spec.Replicas = 2 })
	h.reconcile()
	eq(t, "node-2 state", h.db.state("node-2"), "draining")
	eq(t, "pvcs", h.pvcs()["node-2"], "retiring")
	eq(t, "pods", h.pods(), []string{"node-0", "node-1", "node-2"})
	h.reconcile() // still holding replicas
	eq(t, "pods", h.pods(), []string{"node-0", "node-1", "node-2"})

	h.db.heartbeat("node-2", 0) // the reconciler moved them
	h.reconcile()
	eq(t, "pods", h.pods(), []string{"node-0", "node-1"})
	eq(t, "node-2 state until its pod is gone", h.db.state("node-2"), "draining")
	h.reconcile()
	eq(t, "node-2 state", h.db.state("node-2"), "dead")
	eq(t, "login", h.db.logins["node_node-2"], false)
	if _, ok := h.pvcs()["node-2"]; ok {
		t.Fatal("node-2's disk is still there")
	}
	eq(t, "certs", h.certs(), []string{"node-0-mtls", "node-0-pg", "node-1-mtls", "node-1-pg"})
	st := h.nodeSet().Status
	eq(t, "status", []any{st.ActiveNodes, st.RetiringNodes, st.NextSerial}, []any{2, 0, 3})

	// Scaling back up makes a new id: node-2 is dead for good.
	h.update(func(ns *v1alpha1.NodeSet) { ns.Spec.Replicas = 3 })
	h.reconcile()
	eq(t, "pods", h.pods(), []string{"node-0", "node-1", "node-3"})
}

// Retire: a named node drains while its replacement comes up.
func TestRetire(t *testing.T) {
	h := newHarness(t)
	h.up()
	h.update(func(ns *v1alpha1.NodeSet) { ns.Spec.Retire = []string{"node-0"} })
	h.reconcile()
	eq(t, "node-0 state", h.db.state("node-0"), "draining")
	eq(t, "pods", h.pods(), []string{"node-0", "node-1", "node-2", "node-3"})
	h.db.heartbeat("node-3", 0)
	h.db.heartbeat("node-0", 0)
	h.reconcile()
	h.reconcile()
	eq(t, "pods", h.pods(), []string{"node-1", "node-2", "node-3"})
	eq(t, "node-0 state", h.db.state("node-0"), "dead")
}

// Lost: a node the reconciler declared dead, and one whose host is gone, are replaced.
func TestLost(t *testing.T) {
	host := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "host-b"}}
	h := newHarness(t, host)
	h.up()
	h.db.mu.Lock()
	h.db.nodes["node-0"].State = "dead"
	h.db.mu.Unlock()
	h.reconcile()
	eq(t, "pvc phase", h.pvcs()["node-0"], "lost")
	h.reconcile()
	eq(t, "pods", h.pods(), []string{"node-1", "node-2", "node-3"})
	if _, ok := h.pvcs()["node-0"]; ok {
		t.Fatal("node-0's disk is still there")
	}

	// node-1's disk is a local PV on host-b, which is then deleted from the cluster.
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "local-b"},
		Spec: corev1.PersistentVolumeSpec{NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{
				Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpIn, Values: []string{"host-b"},
			}}}},
		}}},
	}
	if err := h.c.Create(context.Background(), pv); err != nil {
		t.Fatal(err)
	}
	var pvc corev1.PersistentVolumeClaim
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: "data-node-1"}, &pvc); err != nil {
		t.Fatal(err)
	}
	pvc.Spec.VolumeName = "local-b"
	if err := h.c.Update(context.Background(), &pvc); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	eq(t, "node-1 phase", h.pvcs()["node-1"], "") // host still there
	if err := h.c.Delete(context.Background(), host); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	eq(t, "node-1 state", h.db.state("node-1"), "dead")
	h.reconcile()
	eq(t, "pods", h.pods(), []string{"node-2", "node-3", "node-4"})
}

// An unschedulable pod is replaced after replaceAfter, not before.
func TestReplaceAfter(t *testing.T) {
	h := newHarness(t)
	h.up()
	h.update(func(ns *v1alpha1.NodeSet) { ns.Spec.ReplaceAfter = &metav1.Duration{Duration: 10 * time.Minute} })
	var pod corev1.Pod
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: "node-2"}, &pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Phase = corev1.PodPending
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
		LastTransitionTime: metav1.NewTime(h.now), Message: "volume node affinity conflict"}}
	if err := h.c.Status().Update(context.Background(), &pod); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(5 * time.Minute)
	h.reconcile()
	eq(t, "node-2 state", h.db.state("node-2"), "active")
	h.now = h.now.Add(6 * time.Minute)
	h.reconcile()
	eq(t, "node-2 state", h.db.state("node-2"), "dead")
}

func deployment(name, version string, paused bool, rolled bool) *appsv1.Deployment {
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS, Generation: 1},
		Spec: appsv1.DeploymentSpec{Replicas: ptr(int32(2)), Paused: paused,
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{AnnVersion: version}}}},
	}
	if rolled {
		d.Status = appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 2, UpdatedReplicas: 2, AvailableReplicas: 2}
	}
	return d
}

// Rolling: one node at a time, after the reconciler, while nothing is below quorum; the routers
// stay paused until every node runs the release.
func TestRollingUpgrade(t *testing.T) {
	h := newHarness(t, deployment("reconciler", "1.0.0", false, true), deployment("router", "1.0.0", true, false))
	h.up()
	router := func() *appsv1.Deployment {
		var d appsv1.Deployment
		if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: "router"}, &d); err != nil {
			t.Fatal(err)
		}
		return &d
	}
	eq(t, "router paused after install", router().Spec.Paused, false)

	// helm upgrade: everything at 1.1.0, the router paused again.
	h.update(func(ns *v1alpha1.NodeSet) { ns.Spec.Version, ns.Spec.Image = "1.1.0", "gitdb-node:1.1.0" })
	rec := deployment("reconciler", "1.1.0", false, false)
	rec.Generation = 2
	rt := router()
	rt.Spec.Paused, rt.Spec.Template.Annotations[AnnVersion] = true, "1.1.0"
	for _, o := range []client.Object{rec, rt} {
		cur := &appsv1.Deployment{}
		_ = h.c.Get(context.Background(), client.ObjectKeyFromObject(o), cur)
		o.SetResourceVersion(cur.ResourceVersion)
		if err := h.c.Update(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	h.reconcile()
	eq(t, "pods while the reconciler rolls", h.pods(), []string{"node-0", "node-1", "node-2"})
	eq(t, "rolling", reason(h.nodeSet(), "Rolling"), "WaitingForGate")

	rec.Status = appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 2, AvailableReplicas: 2}
	if err := h.c.Status().Update(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	h.db.below = 1
	h.reconcile()
	eq(t, "rolling", reason(h.nodeSet(), "Rolling"), "BelowQuorum")

	h.db.below = 0
	versions := func() []string {
		var l corev1.PodList
		_ = h.c.List(context.Background(), &l, client.InNamespace(testNS))
		var v []string
		for _, p := range l.Items {
			v = append(v, p.Name+"@"+p.Annotations[AnnVersion])
		}
		sort.Strings(v)
		return v
	}
	for i := range 3 {
		h.reconcile() // deletes one outdated pod
		eq(t, "pods mid-roll", len(h.pods()), 2)
		eq(t, "router paused mid-roll", router().Spec.Paused, true)
		h.reconcile() // recreates it
		h.pods()
		if i < 2 && slices.Contains(versions(), "node-2@1.1.0") {
			t.Fatalf("rolled out of order: %v", versions())
		}
	}
	h.reconcile()
	eq(t, "versions", versions(), []string{"node-0@1.1.0", "node-1@1.1.0", "node-2@1.1.0"})
	eq(t, "current version", h.nodeSet().Status.CurrentVersion, "1.1.0")
	eq(t, "router paused", router().Spec.Paused, false)
}

func reason(ns *v1alpha1.NodeSet, typ string) string {
	for _, c := range ns.Status.Conditions {
		if c.Type == typ {
			return c.Reason
		}
	}
	return ""
}

func TestSerial(t *testing.T) {
	for id, want := range map[string]int32{"node-0": 0, "node-12": 12, "node-01": -1, "node-": -1, "nodes-1": -1, "node-x": -1, "node-1-2": -1} {
		got, ok := Serial("node", id)
		if (want < 0) == ok || (ok && got != want) {
			t.Errorf("Serial(%q) = %d, %v", id, got, ok)
		}
	}
}
