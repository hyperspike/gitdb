package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Condition types of a NodeSet.
const (
	// ConditionAvailable is True while at least spec.replicas nodes are ready.
	ConditionAvailable = "Available"
	// ConditionDatabaseReachable is True while the operator can read the set's PostgreSQL.
	ConditionDatabaseReachable = "DatabaseReachable"
	// ConditionRolling is True while a node's pod is being replaced for a new version or pod
	// spec; False says why nothing rolls (UpToDate, or what a roll waits for).
	ConditionRolling = "Rolling"
)

// Condition reasons.
const (
	ReasonReadyNodes     = "ReadyNodes"
	ReasonConnected      = "Connected"
	ReasonNoCredentials  = "NoCredentials"
	ReasonDatabaseError  = "Error"
	ReasonUpToDate       = "UpToDate"
	ReasonRolling        = "Rolling"
	ReasonNodeNotReady   = "NodeNotReady"
	ReasonWaitingForGate = "WaitingForGate"
	ReasonBelowQuorum    = "BelowQuorum"
)

// NodePhase is where a node is in its lifecycle.
// +kubebuilder:validation:Enum=Active;Retiring;Lost
type NodePhase string

const (
	// NodeActive counts towards spec.replicas.
	NodeActive NodePhase = "Active"
	// NodeRetiring is draining; it is removed once no replica is left on it.
	NodeRetiring NodePhase = "Retiring"
	// NodeLost was marked dead; its replicas are being replaced, and it is removed.
	NodeLost NodePhase = "Lost"
)

// NodeSet is a set of gitdb-node pods, each with its own id, disk, login and certificates.
// Ids are <name>-<serial> and never reused: a dead node can't come back under its id
// (design §7), so a replaced node is a new one.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:shortName=gns,categories=gitdb
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 52",message="a NodeSet's name is at most 52 characters: its node ids, <name>-<serial>, are pod hostnames"
// +kubebuilder:validation:XValidation:rule="!has(self.spec.retire) || self.spec.retire.all(id, id.startsWith(self.metadata.name + '-'))",message="spec.retire names nodes of this set, <name>-<serial>"
// +kubebuilder:subresource:status
// +kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.activeNodes
// +kubebuilder:printcolumn:name="Desired",type=integer,JSONPath=`.spec.replicas`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyNodes`
// +kubebuilder:printcolumn:name="Retiring",type=integer,JSONPath=`.status.retiringNodes`
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.status.currentVersion`
// +kubebuilder:printcolumn:name="Available",type=string,JSONPath=`.status.conditions[?(@.type=="Available")].status`,priority=1
// +kubebuilder:printcolumn:name="Rolling",type=string,JSONPath=`.status.conditions[?(@.type=="Rolling")].reason`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type NodeSet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec NodeSetSpec `json:"spec"`
	// +optional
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
	// +kubebuilder:validation:MaxLength=128
	Version string `json:"version"`

	// Image is gitdb-node's image, at Version.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`
	// +kubebuilder:validation:Enum=Always;IfNotPresent;Never
	// +optional
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`
	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// ServiceName is the headless Service that gives each pod <id>.<service>.<namespace>.svc,
	// the address peers dial (control_advertise, bulk_advertise).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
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
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=63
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
	// +kubebuilder:validation:MinLength=1
	Hosts string `json:"hosts"`
	// +kubebuilder:validation:MinLength=1
	Database string `json:"database"`
	// Params are extra DSN parameters, e.g. connect_timeout=5.
	// +optional
	Params string `json:"params,omitempty"`
	// RootCA names a Secret key holding the CA that signed PostgreSQL's server certificate.
	// Unset, the PostgreSQL client certificate's issuer CA (its ca.crt) is used.
	// +optional
	RootCA *corev1.SecretKeySelector `json:"rootCA,omitempty"`
	// OperatorLogin is how the operator itself logs in to this set's database, as
	// gitdb_operator (migration 0022). Unset, it uses its own pg.dsn, if it has one: an
	// operator that runs several GitDB clusters (installed through OLM, say) needs it set.
	// +optional
	OperatorLogin *OperatorLogin `json:"operatorLogin,omitempty"`
}

// OperatorLogin names the Secret, in the NodeSet's namespace, that holds the operator's
// PostgreSQL credentials: a client certificate with CN gitdb_operator (tls.crt and tls.key,
// and ca.crt unless PostgresSpec.RootCA is set, as a cert-manager Certificate writes them), or
// a password (password), or a passfile (pgpass). The operator reads it when it connects and
// again whenever the Secret changes, so a renewed certificate is picked up.
type OperatorLogin struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	SecretName string `json:"secretName"`
	// User is the login; default gitdb_operator.
	// +optional
	User string `json:"user,omitempty"`
}

// CertificatesSpec says how each node's certificates are issued. The operator makes
// cert-manager Certificates: one for mTLS (spiffe://<trust domain>/node/<id>, design
// §11.7) and one for PostgreSQL (CN node_<id>).
type CertificatesSpec struct {
	// Issuer signs each node's mTLS certificate (and its PostgreSQL one, unless Postgres is
	// set): a CA issuer for the cluster CA.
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
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// +kubebuilder:default=Issuer
	// +kubebuilder:validation:Enum=Issuer;ClusterIssuer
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
	// +listType=set
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=253
	// +optional
	After []string `json:"after,omitempty"`
	// Quorum is write_quorum; a node rolls only while no repo has fewer healthy replicas.
	// Default 2.
	// +kubebuilder:validation:Minimum=1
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
	// +listType=map
	// +listMapKey=id
	// +optional
	Nodes []NodeStatus `json:"nodes,omitempty"`
	// Conditions: Available, DatabaseReachable and Rolling.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// NodeStatus is one node.
type NodeStatus struct {
	ID string `json:"id"`
	// Phase: Active, Retiring (draining; removed once its replicas have moved) or Lost
	// (marked dead; its replicas are being replaced, and it is removed).
	Phase NodePhase `json:"phase"`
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
