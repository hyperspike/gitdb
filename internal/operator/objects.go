package operator

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/hyperspike/gitdb/internal/operator/api/v1alpha1"
	"github.com/hyperspike/gitdb/internal/store"
)

// Labels and annotations on the objects of a node.
const (
	LabelName    = "app.kubernetes.io/name"
	LabelManaged = "app.kubernetes.io/managed-by"
	LabelNodeSet = "gitdb.hyperspike.io/nodeset"
	LabelNodeID  = "gitdb.hyperspike.io/node-id"
	// AnnPhase on a node's PVC: empty while active, "retiring" or "lost".
	AnnPhase = "gitdb.hyperspike.io/phase"
	// AnnVersion on a pod (and on a gated Deployment's pod template) is the release it runs.
	AnnVersion = "gitdb.hyperspike.io/version"
	// AnnHash on a pod is the hash of the NodeSet fields it was built from.
	AnnHash = "gitdb.hyperspike.io/pod-hash"

	PhaseActive   = v1alpha1.NodeActive
	PhaseRetiring = v1alpha1.NodeRetiring
	PhaseLost     = v1alpha1.NodeLost
)

// Ports and paths in a node's pod.
const (
	ControlPort = 7001
	BulkPort    = 7002
	ReadPort    = 7003 // the public git API's reads (M5.R1)
	MetricsPort = 9090
	DataDir     = "/var/lib/gitdb/data"
	tlsDir      = "/etc/gitdb/tls"
	pgDir       = "/etc/gitdb/pg"
	pgCADir     = "/etc/gitdb/pg-ca"
	sharedDir   = "/etc/gitdb/shared"
	uid         = 10001
)

// CertificateGVK is cert-manager's Certificate. The operator writes them unstructured, so it
// doesn't link cert-manager.
var CertificateGVK = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}

// NodeID is the id of a set's serial'th node.
func NodeID(set string, serial int32) string { return set + "-" + strconv.Itoa(int(serial)) }

// Serial parses a node id of set; ok is false for an id that isn't the set's.
func Serial(set, id string) (int32, bool) {
	rest, ok := strings.CutPrefix(id, set+"-")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(rest, 10, 32)
	if err != nil || n < 0 || strconv.FormatInt(n, 10) != rest {
		return 0, false
	}
	return int32(n), true
}

func pvcName(id string) string  { return "data-" + id }
func mtlsName(id string) string { return id + "-mtls" }
func pgName(id string) string   { return id + "-pg" }

func labels(ns *v1alpha1.NodeSet, id string) map[string]string {
	return map[string]string{
		LabelName:    "gitdb-node",
		LabelManaged: "gitdb-operator",
		LabelNodeSet: ns.Name,
		LabelNodeID:  id,
	}
}

// Address is the host peers dial for a node.
func Address(ns *v1alpha1.NodeSet, id string) string {
	return fmt.Sprintf("%s.%s.%s.svc", id, ns.Spec.ServiceName, ns.Namespace)
}

// PodHash hashes what a pod is built from, less the node's own id, so that a change to the
// NodeSet's pod rolls every node.
func PodHash(ns *v1alpha1.NodeSet) string {
	b, _ := json.Marshal(struct {
		Version, Image, Pull, Service, Shared, TrustDomain string
		Env                                                []corev1.EnvVar
		Pod                                                v1alpha1.PodSpec
		PG                                                 v1alpha1.PostgresSpec
		Secrets                                            []corev1.LocalObjectReference
	}{ns.Spec.Version, ns.Spec.Image, string(ns.Spec.ImagePullPolicy), ns.Spec.ServiceName, ns.Spec.SharedSecret,
		ns.Spec.Certificates.TrustDomain, ns.Spec.Env, ns.Spec.Pod, ns.Spec.Postgres, ns.Spec.ImagePullSecrets})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// PVC is a node's data volume.
func PVC(ns *v1alpha1.NodeSet, id string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: pvcName(id), Namespace: ns.Namespace, Labels: labels(ns, id)},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: ns.Spec.Storage.StorageClassName,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: ns.Spec.Storage.Size},
			},
		},
	}
}

// DSN is a node's PostgreSQL DSN: its own login, with its client certificate.
func DSN(ns *v1alpha1.NodeSet, id string) string {
	q := url.Values{}
	q.Set("sslmode", "verify-full")
	q.Set("sslcert", pgDir+"/tls.crt")
	q.Set("sslkey", pgDir+"/tls.key")
	if ns.Spec.Postgres.RootCA != nil {
		q.Set("sslrootcert", pgCADir+"/"+ns.Spec.Postgres.RootCA.Key)
	} else {
		q.Set("sslrootcert", pgDir+"/ca.crt")
	}
	if strings.Contains(ns.Spec.Postgres.Hosts, ",") {
		q.Set("target_session_attrs", "read-write")
	}
	if extra, err := url.ParseQuery(ns.Spec.Postgres.Params); err == nil {
		for k, v := range extra {
			q[k] = v
		}
	}
	return (&url.URL{Scheme: "postgres", User: url.User(store.NodeLogin(id)), Host: ns.Spec.Postgres.Hosts,
		Path: "/" + ns.Spec.Postgres.Database, RawQuery: q.Encode()}).String()
}

// Pod is a node's pod.
func Pod(ns *v1alpha1.NodeSet, id string) *corev1.Pod {
	lbl := labels(ns, id)
	for k, v := range ns.Spec.Pod.Labels {
		if _, ok := lbl[k]; !ok {
			lbl[k] = v
		}
	}
	ann := map[string]string{}
	for k, v := range ns.Spec.Pod.Annotations {
		ann[k] = v
	}
	ann[AnnVersion], ann[AnnHash] = ns.Spec.Version, PodHash(ns)
	td := ns.Spec.Certificates.TrustDomain
	if td == "" {
		td = "gitdb"
	}
	addr := Address(ns, id)
	env := []corev1.EnvVar{
		{Name: "GITDB_NODE_ID", Value: id},
		{Name: "GITDB_INSTANCE", Value: id},
		{Name: "GITDB_DATA_DIR", Value: DataDir},
		{Name: "GITDB_CONTROL_LISTEN", Value: ":" + strconv.Itoa(ControlPort)},
		{Name: "GITDB_BULK_LISTEN", Value: ":" + strconv.Itoa(BulkPort)},
		{Name: "GITDB_CONTROL_ADVERTISE", Value: addr + ":" + strconv.Itoa(ControlPort)},
		{Name: "GITDB_BULK_ADVERTISE", Value: addr + ":" + strconv.Itoa(BulkPort)},
		{Name: "GITDB_READ_LISTEN", Value: ":" + strconv.Itoa(ReadPort)},
		{Name: "GITDB_READ_ADVERTISE", Value: addr + ":" + strconv.Itoa(ReadPort)},
		{Name: "GITDB_TELEMETRY_METRICS_ADDR", Value: ":" + strconv.Itoa(MetricsPort)},
		{Name: "GITDB_TLS_CA_FILE", Value: tlsDir + "/ca.crt"},
		{Name: "GITDB_TLS_CERT_FILE", Value: tlsDir + "/tls.crt"},
		{Name: "GITDB_TLS_KEY_FILE", Value: tlsDir + "/tls.key"},
		{Name: "GITDB_TLS_TRUST_DOMAIN", Value: td},
		{Name: "GITDB_PG_DSN", Value: DSN(ns, id)},
	}
	set := map[string]bool{}
	for _, e := range env {
		set[e.Name] = true
	}
	for _, e := range ns.Spec.Env {
		if !set[e.Name] {
			env = append(env, e)
		}
	}
	secretVol := func(name, secret string) corev1.Volume {
		return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: secret, DefaultMode: ptr(int32(0o440)),
		}}}
	}
	vols := []corev1.Volume{
		{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvcName(id)}}},
		secretVol("tls", mtlsName(id)),
		secretVol("pg", pgName(id)),
		{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}
	mounts := []corev1.VolumeMount{
		{Name: "data", MountPath: DataDir},
		{Name: "tls", MountPath: tlsDir, ReadOnly: true},
		{Name: "pg", MountPath: pgDir, ReadOnly: true},
		{Name: "tmp", MountPath: "/tmp"},
	}
	if ca := ns.Spec.Postgres.RootCA; ca != nil {
		v := secretVol("pg-ca", ca.Name)
		v.Secret.Items = []corev1.KeyToPath{{Key: ca.Key, Path: ca.Key}}
		vols = append(vols, v)
		mounts = append(mounts, corev1.VolumeMount{Name: "pg-ca", MountPath: pgCADir, ReadOnly: true})
	}
	if ns.Spec.SharedSecret != "" {
		vols = append(vols, secretVol("shared", ns.Spec.SharedSecret))
		mounts = append(mounts, corev1.VolumeMount{Name: "shared", MountPath: sharedDir, ReadOnly: true})
	}
	grace := ns.Spec.Pod.TerminationGracePeriodSeconds
	if grace == nil {
		grace = ptr(int64(60))
	}
	probe := func(path string, period, failures int32) *corev1.Probe {
		return &corev1.Probe{
			ProbeHandler:  corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: path, Port: intstr.FromString("metrics")}},
			PeriodSeconds: period, FailureThreshold: failures,
		}
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: id, Namespace: ns.Namespace, Labels: lbl, Annotations: ann},
		Spec: corev1.PodSpec{
			Hostname:                      id,
			Subdomain:                     ns.Spec.ServiceName,
			ServiceAccountName:            ns.Spec.Pod.ServiceAccountName,
			AutomountServiceAccountToken:  ptr(false),
			ImagePullSecrets:              ns.Spec.ImagePullSecrets,
			NodeSelector:                  ns.Spec.Pod.NodeSelector,
			Tolerations:                   ns.Spec.Pod.Tolerations,
			Affinity:                      ns.Spec.Pod.Affinity,
			PriorityClassName:             ns.Spec.Pod.PriorityClassName,
			TerminationGracePeriodSeconds: grace,
			// The operator recreates a node's pod itself, on the same disk.
			RestartPolicy: corev1.RestartPolicyAlways,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: ptr(true), RunAsUser: ptr(int64(uid)), RunAsGroup: ptr(int64(uid)),
				// Secret files group-readable by 10001, never by others (M4.X1).
				FSGroup: ptr(int64(uid)), FSGroupChangePolicy: ptr(corev1.FSGroupChangeOnRootMismatch),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name:            "node",
				Image:           ns.Spec.Image,
				ImagePullPolicy: ns.Spec.ImagePullPolicy,
				Env:             env,
				Ports: []corev1.ContainerPort{
					{Name: "control", ContainerPort: ControlPort},
					{Name: "bulk", ContainerPort: BulkPort},
					{Name: "read", ContainerPort: ReadPort},
					{Name: "metrics", ContainerPort: MetricsPort},
				},
				ReadinessProbe: probe("/readyz", 5, 2),
				LivenessProbe:  probe("/livez", 10, 6),
				Resources:      ns.Spec.Pod.Resources,
				VolumeMounts:   mounts,
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr(false),
					ReadOnlyRootFilesystem:   ptr(true),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
			}},
			Volumes: vols,
		},
	}
}

// Certificates are a node's two cert-manager Certificates: mTLS, named by its SPIFFE id
// (design §11.7), and its PostgreSQL client certificate, CN node_<id>.
func Certificates(ns *v1alpha1.NodeSet, id string) []*unstructured.Unstructured {
	td := ns.Spec.Certificates.TrustDomain
	if td == "" {
		td = "gitdb"
	}
	issuer := func(r v1alpha1.IssuerRef) map[string]any {
		kind, group := r.Kind, r.Group
		if kind == "" {
			kind = "Issuer"
		}
		if group == "" {
			group = "cert-manager.io"
		}
		return map[string]any{"name": r.Name, "kind": kind, "group": group}
	}
	pgIssuer := ns.Spec.Certificates.Issuer
	if ns.Spec.Certificates.Postgres != nil {
		pgIssuer = *ns.Spec.Certificates.Postgres
	}
	base := func(name string, spec map[string]any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(CertificateGVK)
		u.SetName(name)
		u.SetNamespace(ns.Namespace)
		u.SetLabels(labels(ns, id))
		spec["secretName"] = name
		spec["privateKey"] = map[string]any{"algorithm": "ECDSA", "size": int64(256), "rotationPolicy": "Always"}
		spec["secretTemplate"] = map[string]any{"labels": toAny(labels(ns, id))}
		if d := ns.Spec.Certificates.Duration; d != nil {
			spec["duration"] = d.Duration.String()
		}
		if d := ns.Spec.Certificates.RenewBefore; d != nil {
			spec["renewBefore"] = d.Duration.String()
		}
		u.Object["spec"] = spec
		return u
	}
	addr := Address(ns, id)
	return []*unstructured.Unstructured{
		base(mtlsName(id), map[string]any{
			"commonName": id,
			"uris":       []any{"spiffe://" + td + "/node/" + id},
			"dnsNames":   []any{addr, id + "." + ns.Spec.ServiceName},
			"usages":     []any{"server auth", "client auth", "digital signature"},
			"issuerRef":  issuer(ns.Spec.Certificates.Issuer),
		}),
		base(pgName(id), map[string]any{
			"commonName": store.NodeLogin(id),
			"usages":     []any{"client auth", "digital signature"},
			"issuerRef":  issuer(pgIssuer),
		}),
	}
}

func toAny(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func ptr[T any](v T) *T { return &v }
