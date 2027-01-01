// Package v1alpha1 is the gitdb.hyperspike.io/v1alpha1 API: the NodeSet that gitdb-operator
// runs (M4.K1).
//
// +kubebuilder:object:generate=true
// +groupName=gitdb.hyperspike.io
package v1alpha1

// The CRD is config/crd/bases's; the Helm chart carries a copy.
//go:generate go tool -modfile=../../../../tools/go.mod controller-gen object crd paths=. output:crd:dir=../../../../config/crd/bases
//go:generate cp ../../../../config/crd/bases/gitdb.hyperspike.io_nodesets.yaml ../../../../deploy/helm/gitdb/crds/

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	// GroupVersion is gitdb.hyperspike.io/v1alpha1.
	GroupVersion = schema.GroupVersion{Group: "gitdb.hyperspike.io", Version: "v1alpha1"}

	// SchemeBuilder registers the group's types. It is apimachinery's, so the API package
	// depends on nothing but apimachinery and k8s.io/api.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

	// AddToScheme adds the group's types to a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

func addKnownTypes(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &NodeSet{}, &NodeSetList{})
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}
