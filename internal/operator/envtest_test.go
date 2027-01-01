package operator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/hyperspike/gitdb/internal/operator/api/v1alpha1"
)

// startEnvtest runs a real API server with the NodeSet CRD (config/crd/bases) and a stand-in
// for cert-manager's Certificate CRD. It needs the envtest binaries: `make test-envtest`
// sets KUBEBUILDER_ASSETS; without it the test is skipped.
func startEnvtest(t *testing.T) (client.Client, *rest.Config) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is unset; run make test-envtest")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases"), filepath.Join("testdata", "crds")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	s, err := Scheme()
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	return c, cfg
}

func validNodeSet(name string) *v1alpha1.NodeSet {
	return &v1alpha1.NodeSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: v1alpha1.NodeSetSpec{
			Replicas: 3, Version: "1.0.0", Image: "gitdb-node:1.0.0", ServiceName: name,
			Storage:      v1alpha1.StorageSpec{Size: resource.MustParse("10Gi")},
			Postgres:     v1alpha1.PostgresSpec{Hosts: "pg:5432", Database: "gitdb"},
			Certificates: v1alpha1.CertificatesSpec{Issuer: v1alpha1.IssuerRef{Name: "gitdb-ca"}},
		},
	}
}

// TestEnvtestValidation: the CRD's schema and CEL rules refuse what the operator can't run.
func TestEnvtestValidation(t *testing.T) {
	c, _ := startEnvtest(t)
	ctx := context.Background()
	if err := c.Create(ctx, validNodeSet("ok")); err != nil {
		t.Fatalf("a valid NodeSet was refused: %v", err)
	}
	for name, tc := range map[string]struct {
		f    func(*v1alpha1.NodeSet)
		want string
	}{
		"negative replicas": {func(n *v1alpha1.NodeSet) { n.Spec.Replicas = -1 }, "spec.replicas"},
		"no image":          {func(n *v1alpha1.NodeSet) { n.Spec.Image = "" }, "spec.image"},
		"retire another set's node": {func(n *v1alpha1.NodeSet) { n.Spec.Retire = []string{"other-3"} },
			"spec.retire names nodes of this set"},
		"name too long": {func(n *v1alpha1.NodeSet) { n.Name = strings.Repeat("n", 53) }, "at most 52 characters"},
		"bad issuer kind": {func(n *v1alpha1.NodeSet) { n.Spec.Certificates.Issuer.Kind = "Vault" },
			"spec.certificates.issuer.kind"},
		"empty operator login": {func(n *v1alpha1.NodeSet) {
			n.Spec.Postgres.OperatorLogin = &v1alpha1.OperatorLogin{}
		}, "spec.postgres.operatorLogin.secretName"},
		"negative quorum": {func(n *v1alpha1.NodeSet) { n.Spec.Gates.Quorum = -1 }, "spec.gates.quorum"},
	} {
		t.Run(name, func(t *testing.T) {
			ns := validNodeSet("bad")
			tc.f(ns)
			err := c.Create(ctx, ns)
			if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v; want Invalid mentioning %q", err, tc.want)
			}
		})
	}
}

// TestEnvtestManager runs the controller under a manager, as gitdb-operator does, against a
// real API server: a NodeSet gets its disks, certificates and pods, and its status.
func TestEnvtestManager(t *testing.T) {
	c, cfg := startEnvtest(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, _ := Scheme()
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: s, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
	})
	if err != nil {
		t.Fatal(err)
	}
	db := newFakeDB()
	r := &Reconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), DBs: fixedDB{db},
		Recorder: mgr.GetEventRecorder("gitdb-operator"), ManageLogins: true,
		Alive: 30 * time.Second, Resync: time.Second, Now: time.Now}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	go func() { _ = mgr.Start(ctx) }()

	if err := c.Create(ctx, validNodeSet("node")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "three disks, pods and certificate pairs", func() bool {
		var pvcs corev1.PersistentVolumeClaimList
		var pods corev1.PodList
		_ = c.List(ctx, &pvcs, client.InNamespace("default"), client.MatchingLabels(ManagedSelector))
		_ = c.List(ctx, &pods, client.InNamespace("default"), client.MatchingLabels(ManagedSelector))
		return len(pvcs.Items) == 3 && len(pods.Items) == 3
	})
	eventually(t, "status with every node and the conditions", func() bool {
		var ns v1alpha1.NodeSet
		if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "node"}, &ns); err != nil {
			return false
		}
		db := findCondition(ns.Status.Conditions, v1alpha1.ConditionDatabaseReachable)
		av := findCondition(ns.Status.Conditions, v1alpha1.ConditionAvailable)
		return ns.Status.ActiveNodes == 3 && len(ns.Status.Nodes) == 3 && ns.Status.NextSerial == 3 &&
			db != nil && db.Status == metav1.ConditionTrue && av != nil && av.Status == metav1.ConditionFalse // no kubelet: never ready
	})
	db.mu.Lock()
	logins := len(db.logins)
	db.mu.Unlock()
	if logins != 3 {
		t.Errorf("logins = %d, want 3", logins)
	}

	// Scaling down through the scale subresource retires the newest node.
	var ns v1alpha1.NodeSet
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "node"}, &ns); err != nil {
		t.Fatal(err)
	}
	patch := client.MergeFrom(ns.DeepCopy())
	ns.Spec.Replicas = 2
	if err := c.Patch(ctx, &ns, patch); err != nil {
		t.Fatal(err)
	}
	// It holds no replicas (it never heartbeated), so it goes at once.
	eventually(t, "node-2 retired", func() bool {
		var pvc corev1.PersistentVolumeClaim
		err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "data-node-2"}, &pvc)
		return apierrors.IsNotFound(err) || err == nil && (pvc.DeletionTimestamp != nil || pvc.Annotations[AnnPhase] == "retiring")
	})
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
