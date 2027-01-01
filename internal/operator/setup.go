package operator

// The operator's RBAC, from the +kubebuilder:rbac markers on Reconcile: config/rbac/role.yaml,
// and the Helm chart's copy, whose rules its Role or ClusterRole takes.
//go:generate go tool -modfile=../../tools/go.mod controller-gen rbac:roleName=gitdb-operator paths=. output:rbac:dir=../../config/rbac
//go:generate cp ../../config/rbac/role.yaml ../../deploy/helm/gitdb/files/operator-role.yaml

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/hyperspike/gitdb/internal/operator/api/v1alpha1"
)

// Scheme has the Kubernetes types and NodeSet.
func Scheme() (*runtime.Scheme, error) {
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		return nil, err
	}
	if err := v1alpha1.AddToScheme(s); err != nil {
		return nil, err
	}
	return s, nil
}

// ManagedSelector selects what the operator creates: the caches of pods and PVCs hold only
// those (app.kubernetes.io/managed-by=gitdb-operator).
var ManagedSelector = map[string]string{LabelManaged: "gitdb-operator"}

// SetupWithManager registers the controller. A pass runs when a NodeSet's spec changes, when
// a pod or disk of its nodes changes, when a Deployment it gates changes, and when a
// Kubernetes Node or PersistentVolume goes away (a lost host). PostgreSQL sends no events, so
// every NodeSet is also looked at every Resync.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		// Status writes don't start another pass.
		For(&v1alpha1.NodeSet{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&corev1.Pod{}).
		// Disks have no owner, so deleting a NodeSet keeps them: map them by label.
		Watches(&corev1.PersistentVolumeClaim{}, handler.EnqueueRequestsFromMapFunc(byNodeSetLabel)).
		Watches(&appsv1.Deployment{}, handler.EnqueueRequestsFromMapFunc(r.gating)).
		// Only a Node's labels (its zone) and its removal matter: cache its metadata only.
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.all),
			builder.OnlyMetadata, builder.WithPredicates(gone, predicate.LabelChangedPredicate{})).
		Watches(&corev1.PersistentVolume{}, handler.EnqueueRequestsFromMapFunc(r.claimedBy),
			builder.WithPredicates(gone)).
		WithOptions(controller.Options{MaxConcurrentReconciles: max(r.MaxConcurrentReconciles, 1)}).
		Named("nodeset").
		Complete(r)
}

// gone lets through only deletions.
var gone = predicate.Funcs{
	CreateFunc:  func(event.CreateEvent) bool { return false },
	UpdateFunc:  func(event.UpdateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return true },
	GenericFunc: func(event.GenericEvent) bool { return false },
}

func byNodeSetLabel(_ context.Context, o client.Object) []reconcile.Request {
	name := o.GetLabels()[LabelNodeSet]
	if name == "" || o.GetLabels()[LabelManaged] != "gitdb-operator" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: o.GetNamespace(), Name: name}}}
}

// gating maps a Deployment to the NodeSets of its namespace that gate on it.
func (r *Reconciler) gating(ctx context.Context, o client.Object) []reconcile.Request {
	var list v1alpha1.NodeSetList
	if err := r.Client.List(ctx, &list, client.InNamespace(o.GetNamespace())); err != nil {
		return nil
	}
	var out []reconcile.Request
	for _, ns := range list.Items {
		g := ns.Spec.Gates
		if g.Before == o.GetName() || slices.Contains(g.After, o.GetName()) {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&ns)})
		}
	}
	return out
}

// claimedBy maps a PersistentVolume to the NodeSets of its claim's namespace.
func (r *Reconciler) claimedBy(ctx context.Context, o client.Object) []reconcile.Request {
	pv, ok := o.(*corev1.PersistentVolume)
	if !ok || pv.Spec.ClaimRef == nil {
		return nil
	}
	return r.list(ctx, client.InNamespace(pv.Spec.ClaimRef.Namespace))
}

// all maps anything to every NodeSet.
func (r *Reconciler) all(ctx context.Context, _ client.Object) []reconcile.Request {
	return r.list(ctx)
}

func (r *Reconciler) list(ctx context.Context, opts ...client.ListOption) []reconcile.Request {
	var list v1alpha1.NodeSetList
	if err := r.Client.List(ctx, &list, opts...); err != nil {
		return nil
	}
	out := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
	}
	return out
}

// equalJSON compares two values as their JSON, which is what the API server stores.
func equalJSON(a, b any) bool {
	ja, err1 := json.Marshal(a)
	jb, err2 := json.Marshal(b)
	if err1 != nil || err2 != nil {
		return reflect.DeepEqual(a, b)
	}
	var va, vb any
	_ = json.Unmarshal(ja, &va)
	_ = json.Unmarshal(jb, &vb)
	return reflect.DeepEqual(va, vb)
}
