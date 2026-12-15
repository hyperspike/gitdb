// Package v1alpha1 is the gitdb.hyperspike.io/v1alpha1 API: the NodeSet that gitdb-operator
// runs (M4.K1).
//
// +kubebuilder:object:generate=true
// +groupName=gitdb.hyperspike.io
package v1alpha1

//go:generate go tool -modfile=../../../../tools/go.mod controller-gen object crd paths=. output:crd:dir=../../../../deploy/helm/gitdb/crds

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupVersion is gitdb.hyperspike.io/v1alpha1.
var GroupVersion = schema.GroupVersion{Group: "gitdb.hyperspike.io", Version: "v1alpha1"}

// AddToScheme adds the types to a scheme.
func AddToScheme(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &NodeSet{}, &NodeSetList{})
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}

// NodeSet is a set of gitdb-node pods, each with its own id, disk, login and certificates.
// Ids are <name>-<serial> and never reused: a dead node can't come back under its id
// (design §7), so a replaced node is a new one.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.activeNodes
// +kubebuilder:printcolumn:name="Desired",type=integer,JSONPath=`.spec.replicas`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyNodes`
// +kubebuilder:printcolumn:name="Retiring",type=integer,JSONPath=`.status.retiringNodes`
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.status.currentVersion`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type NodeSet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   NodeSetSpec   `json:"spec"`
	Status NodeSetStatus `json:"status,omitempty"`
}

// NodeSetList is a list of NodeSets.
//
// +kubebuilder:object:root=true
type NodeSetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NodeSet `json:"items"`
}

// NodeSetSpec is what the set should look like.
type NodeSetSpec struct {
	// Replicas is how many active nodes to run. Lowering it drains the newest nodes, and
	// removes each once its replicas have moved.
	// +kubebuilder:validation:Minimum=0
	Replicas int32 `json:"replicas"`

	// Version is the release the pods run (the image's version). Nodes roll to a new version
	// one at a time, only after the gating Deployment (Gates.Before) has rolled out at it, and
	// only while no repo is below quorum.
	// +kubebuilder:validation:MinLength=1
	Version string `json:"version"`

	Image           string            `json:"image"`
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`
	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// ServiceName is the headless Service that gives each pod <id>.<service>.<namespace>.svc,
	// the address peers dial (control_advertise, bulk_advertise).
	ServiceName string `json:"serviceName"`

	Storage StorageSpec `json:"storage"`

	// Postgres is how a node reaches PostgreSQL. It logs in as node_<id> (design §11.7) with
	// the client certificate from Certificates.Postgres.
	Postgres PostgresSpec `json:"postgres"`

	Certificates CertificatesSpec `json:"certificates"`

	// SharedSecret is mounted at /etc/gitdb/shared: what every node uses alike, such as the
	// object store secret key and the secret-finding key. Env refers to the files there.
	// +optional
	SharedSecret string `json:"sharedSecret,omitempty"`

	// Env is added to every node's container: GITDB_* settings (design §13). The operator
	// sets GITDB_NODE_ID, GITDB_DATA_DIR, GITDB_PG_DSN, GITDB_TLS_* and the advertise
	// addresses itself.
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// Retire names nodes to drain and remove, e.g. before their host is decommissioned. A
	// replacement is created at once, since a retiring node doesn't count towards Replicas.
	// +optional
	Retire []string `json:"retire,omitempty"`

	// ReplaceAfter is how long a node's pod may be unschedulable (its disk's host gone or
	// unusable) before the operator marks the node dead and replaces it. Unset, only a
	// deleted Kubernetes Node, or the reconciler's own dead_after, makes a node dead.
	// +optional
	ReplaceAfter *metav1.Duration `json:"replaceAfter,omitempty"`

	// +optional
	Gates GatesSpec `json:"gates,omitempty"`

	// +optional
	Pod PodSpec `json:"pod,omitempty"`
}

// StorageSpec is each node's data volume: local NVMe, under LUKS2 on the host (design §13).
type StorageSpec struct {
	// +optional
	StorageClassName *string           `json:"storageClassName,omitempty"`
	Size             resource.Quantity `json:"size"`
}

// PostgresSpec is the node's DSN, less the login and certificate files the operator adds.
type PostgresSpec struct {
	// Hosts is host:port[,host:port...]; with several, target_session_attrs=read-write
	// follows a failover (M2.P1).
	Hosts    string `json:"hosts"`
	Database string `json:"database"`
	// Params are extra DSN parameters, e.g. connect_timeout=5.
	// +optional
	Params string `json:"params,omitempty"`
	// RootCA names a Secret key holding the CA that signed PostgreSQL's server certificate.
	// Unset, the PostgreSQL client certificate's issuer CA (its ca.crt) is used.
	// +optional
	RootCA *corev1.SecretKeySelector `json:"rootCA,omitempty"`
}

// CertificatesSpec says how each node's certificates are issued. The operator makes
// cert-manager Certificates: one for mTLS (spiffe://<trust domain>/node/<id>, design
// §11.7) and one for PostgreSQL (CN node_<id>).
type CertificatesSpec struct {
	Issuer IssuerRef `json:"issuer"`
	// Postgres is the issuer of the PostgreSQL client certificate; unset uses Issuer.
	// +optional
	Postgres *IssuerRef `json:"postgres,omitempty"`
	// TrustDomain is GITDB_TLS_TRUST_DOMAIN's; default gitdb.
	// +optional
	TrustDomain string `json:"trustDomain,omitempty"`
	// +optional
	Duration *metav1.Duration `json:"duration,omitempty"`
	// +optional
	RenewBefore *metav1.Duration `json:"renewBefore,omitempty"`
}

// IssuerRef is a cert-manager issuer.
type IssuerRef struct {
	Name string `json:"name"`
	// +kubebuilder:default=Issuer
	// +optional
	Kind string `json:"kind,omitempty"`
	// +kubebuilder:default=cert-manager.io
	// +optional
	Group string `json:"group,omitempty"`
}

// GatesSpec orders a rolling upgrade: reconciler, nodes, routers (docs/ops/nodes-and-routers.md).
type GatesSpec struct {
	// Before is a Deployment that must have rolled out at Version before any node rolls
	// (the reconciler).
	// +optional
	Before string `json:"before,omitempty"`
	// After are Deployments held paused until every node runs Version (the routers): routers
	// call every node RPC, so they go last. The operator unpauses them.
	// +optional
	After []string `json:"after,omitempty"`
	// Quorum is write_quorum; a node rolls only while no repo has fewer healthy replicas.
	// Default 2.
	// +optional
	Quorum int32 `json:"quorum,omitempty"`
}

// PodSpec is what the operator copies into each node's pod.
type PodSpec struct {
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`
	// +optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`
	// +optional
	PriorityClassName string `json:"priorityClassName,omitempty"`
	// +optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`
	// TerminationGracePeriodSeconds: default 60.
	// +optional
	TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds,omitempty"`
}

// NodeSetStatus is what the operator last saw.
type NodeSetStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// NextSerial is the next id's serial. Serials only grow.
	// +optional
	NextSerial int32 `json:"nextSerial,omitempty"`
	// +optional
	ActiveNodes int32 `json:"activeNodes"`
	// +optional
	ReadyNodes int32 `json:"readyNodes"`
	// +optional
	RetiringNodes int32 `json:"retiringNodes"`
	// UpdatedNodes run Spec.Version.
	// +optional
	UpdatedNodes int32 `json:"updatedNodes"`
	// CurrentVersion is the version every active node runs, once they all do.
	// +optional
	CurrentVersion string `json:"currentVersion,omitempty"`
	// BelowQuorum is the repos below write quorum at the last look.
	// +optional
	BelowQuorum int32 `json:"belowQuorum"`
	// +optional
	Nodes []NodeStatus `json:"nodes,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// NodeStatus is one node.
type NodeStatus struct {
	ID string `json:"id"`
	// Phase: Active, Retiring (draining; removed once its replicas have moved) or Lost
	// (marked dead; its replicas are being replaced, and it is removed).
	Phase string `json:"phase"`
	// State is the node's row in PostgreSQL: active, draining or dead, or empty before its
	// first heartbeat.
	// +optional
	State string `json:"state,omitempty"`
	// +optional
	Ready bool `json:"ready"`
	// +optional
	Version string `json:"version,omitempty"`
	// +optional
	Replicas int32 `json:"replicas"`
	// +optional
	Host string `json:"host,omitempty"`
	// Zone is the host's topology.kubernetes.io/zone, as published for placement.
	// +optional
	Zone string `json:"zone,omitempty"`
}
