package config

import (
	"slices"
	"strings"
)

// Defaults holds every default from design §13, keyed by the setting's name there. It is the
// only place defaults live: fields name their setting with a `design` tag, and a test checks
// this map against the §13 table, so a change to one without the other fails CI.
var Defaults = map[string]string{
	"replication_factor":         "3",
	"write_quorum":               "2",
	"apply_timeout":              "5s",
	"read_wait":                  "2s",
	"heal_after":                 "10s",
	"reconciler_lock_poll":       "5s",
	"replace_concurrency":        "4",
	"rebalance_threshold":        "0.1",
	"incoming_sweep_interval":    "5m",
	"replica_check_interval":     "1m",
	"txn_ttl":                    "1h",
	"heartbeat_interval":         "5s",
	"heartbeat_ttl":              "30s",
	"dead_after":                 "15m",
	"breaker_failures":           "5",
	"breaker_cooldown":           "10s",
	"control_rpc_timeout":        "2s",
	"node_reconnect_backoff_max": "1s",
	"read_locality_slack":        "4",
	"prune_grace":                "14d",
	"maint_workers_per_disk":     "2",
	"maint_pack_threads":         "1",
	"max_pack_input_size":        "2 GiB",
	"mirror_max_input_size":      "20 GiB",
	"mirror_timeout":             "1h",
	"mirror_max_timeout":         "12h",
	"bulk_chunk_size":            "1 MiB",
	"tee_replica_buffer":         "8 MiB",
	"tee_drop_after":             "5s",
	"tee_buffer_budget":          "1 GiB",
	"admission_wait":             "10s",
	"min_routers":                "3",
	"drain_delay":                "10s",
	"drain_timeout":              "5m",
	"ready_pg_grace":             "5s",
	"session_token_ttl":          "10m",
	"session_key_rotation":       "24h",
	"hostkey_overlap":            "30d",
	"authz_cache_ttl":            "30s",
	"auth_failure_burst":         "50",
	"auth_failure_refill":        "1s",
	"session_ttl":                "12h",
	"token_max_ttl":              "1y",
	"federated_token_max_ttl":    "1h",
	"clock_skew":                 "60s",
	"jwks_refresh":               "15m",
	"hook_timeout":               "30s",
	"secret_scan_budget":         "20s",
	"secret_scan_max_blob":       "1 MiB",
	"secret_scan_max_paths":      "3150",
	"secret_scan_max_lines":      "350000",
	"kek_rotation":               "90d",
	"audit_retention":            "1y",
	"access_log_retention":       "90d",
	"git_access_retention":       "7d",
	"pg_backup_retention":        "30d",
	"prepare_workers_per_disk":   "4",
	"bulk_stream_window":         "16 MiB",
	"bulk_conn_window":           "64 MiB",
	"backup_interval":            "1h",
	"backup_full_interval":       "7d",
	"backup_retention":           "30d",
	"delete_grace":               "30d",
	"erasure_window":             "7d",
	"kek_snapshot_retention":     "1d",
	"read_concurrency":           "32",
	"read_timeout":               "60s",
	"archive_cache_size":         "1 GiB",
}

// PG is the PostgreSQL connection (design §4).
type PG struct {
	// A multi-host DSN with target_session_attrs=read-write follows a Patroni failover (M2).
	DSN string `key:"dsn" secret:"true" required:"true" help:"PostgreSQL DSN"`
}

// Log configures structured logging.
type Log struct {
	Level  string `key:"level" default:"info" help:"debug, info, warn or error"`
	Format string `key:"format" default:"json" help:"json or text"`
}

// Telemetry configures metrics, tracing and profiling (M0.3).
type Telemetry struct {
	MetricsAddr  string `key:"metrics_addr" default:":9090" help:"address of /metrics, /livez and /readyz"`
	PprofAddr    string `key:"pprof_addr" default:"127.0.0.1:6060" help:"localhost-only /debug/pprof listener; empty disables it"`
	OTLPEndpoint string `key:"otlp_endpoint" help:"OTLP/gRPC trace collector (host:port); empty disables tracing"`
	OTLPInsecure bool   `key:"otlp_insecure" help:"send spans to the collector without TLS (a collector on localhost or in compose)"`
	// TraceSampleRatio is the share of traces a service starts on its own that are kept. A
	// span with a parent follows the parent's decision, so a push sampled at the router is
	// sampled on every node and in PostgreSQL too (M4.O3).
	TraceSampleRatio float64 `key:"trace_sample_ratio" default:"0.1" help:"share of root traces sampled, 0 to 1"`
}

// TLS holds mTLS files for internal gRPC (design §10.2). The files reload when they change,
// so an issuer (cert-manager, an OpenBao agent) renews them without a restart (M4.X1).
type TLS struct {
	CAFile   string `key:"ca_file" help:"CA bundle for verifying peers"`
	CertFile string `key:"cert_file" help:"this service's certificate"`
	KeyFile  string `key:"key_file" secret:"true" secretfile:"one" help:"this service's private key"`
	// TrustDomain is the host of the spiffe://<trust domain>/<role>/<name> URI SAN that names
	// each service in its certificate.
	TrustDomain string `key:"trust_domain" default:"gitdb" help:"trust domain of the services' spiffe:// identities"`
}

// ObjectStore is the S3-compatible bucket for backups (design §9.1). Nodes get credentials
// that can only put under repos/ and pools/; the reconciler's can read and delete.
type ObjectStore struct {
	Endpoint      string `key:"endpoint" help:"S3 endpoint URL; empty means AWS"`
	Region        string `key:"region" default:"us-east-1" help:"S3 region"`
	Bucket        string `key:"bucket" help:"bucket; empty turns object storage off"`
	AccessKey     string `key:"access_key" help:"access key id; empty uses the AWS credential chain"`
	SecretKeyFile string `key:"secret_key_file" secret:"true" secretfile:"one" help:"file holding the secret access key"`
}

// Profiles are presets over Defaults, chosen with the profile setting. Each sets keys only
// where no layer (file, environment, flag) did.
var Profiles = map[string]map[string]string{
	// single-node is one node holding the only replica of every repo (M5.S1), for
	// development and small installs. One disk loss loses every push since the last backup:
	// the RPO is backup_interval. Leave it by removing the profile once there are three
	// nodes; healing raises every repo to replication_factor.
	"single-node": {"replication_factor": "1", "write_quorum": "1"},
}

// ProfileSingleNode names the single-node profile.
const ProfileSingleNode = "single-node"

// Common is shared by every service.
type Common struct {
	Instance string `key:"instance" help:"instance name for logs and metrics (default: hostname)"`
	// Profile is a preset over the defaults (see Profiles): what it sets, a setting given in
	// the file, the environment or a flag still overrides.
	Profile   string    `key:"profile" help:"settings preset: empty for a cluster, or single-node (M5.S1)"`
	PG        PG        `key:"pg"`
	Log       Log       `key:"log"`
	Telemetry Telemetry `key:"telemetry"`
	TLS       TLS       `key:"tls"`
}

// Router configures gitdb-router (design §2, §5, §6, §10.3, §11).
type Router struct {
	Common `key:""`

	SSHListen string `key:"ssh_listen" default:":2222"`
	// Host keys shared by every router (design §10.3), comma-separated. Without any, the
	// router serves no SSH.
	SSHHostKeyFiles string `key:"ssh_host_key_files" secretfile:"list" help:"SSH host private keys, comma-separated (ed25519, ECDSA)"`
	// Keys announced through hostkeys-00@openssh.com ahead of a rotation, not yet used to sign.
	SSHAnnounceKeyFiles string `key:"ssh_announce_key_files" secretfile:"list" help:"upcoming SSH host private keys to announce, comma-separated"`
	HTTPSListen         string `key:"https_listen" default:":8443"`
	// The git front door's certificate. Without one the router serves plain HTTP, which is
	// only for development and tests.
	HTTPSCertFile string `key:"https_cert_file" help:"TLS certificate for git over HTTPS"`
	HTTPSKeyFile  string `key:"https_key_file" secret:"true" secretfile:"one" help:"TLS key for git over HTTPS"`
	// APIListen serves the public git API (gitdb.git.v1, M5.R1) over gRPC, with the HTTPS
	// certificate. Empty serves none.
	APIListen string `key:"api_listen" default:":9443" help:"public git API (gRPC) listener; empty serves none"`
	// AccessLog is where read access records go (M4.O3). They are Confidential (design
	// §11.6) where the service log is Internal, so they get their own stream.
	AccessLog string `key:"access_log" default:"stdout" help:"read access log: stdout, stderr, a file path (appended, mode 0600) or off"`
	// GitAccess records every clone, fetch and ref advertisement, and every refusal at the git
	// front door, in git_access (M5.E2), for EventService.StreamGitAccess and ListGitAccess.
	// The reconciler keeps them for git_access_retention.
	GitAccess bool `key:"git_access" default:"true" help:"record clones, fetches and git refusals in git_access, for StreamGitAccess"`
	// GitAccessChallengeHold is how long an anonymous HTTP request answered with a challenge
	// waits for git's retry with credentials (from the same address, for the same path, on
	// this router) before it is recorded as a probe, reason anonymous.
	GitAccessChallengeHold Duration `key:"git_access_challenge_hold" default:"30s" help:"how long an anonymous git-over-HTTPS challenge waits for the retry with credentials before it is recorded as a probe"`

	ReplicationFactor int `key:"replication_factor" design:"replication_factor"`
	WriteQuorum       int `key:"write_quorum" design:"write_quorum"`

	ApplyTimeout      Duration `key:"apply_timeout" design:"apply_timeout"`
	ReadWait          Duration `key:"read_wait" design:"read_wait"`
	HeartbeatTTL      Duration `key:"heartbeat_ttl" design:"heartbeat_ttl"`
	BreakerFailures   int      `key:"breaker_failures" design:"breaker_failures"`
	BreakerCooldown   Duration `key:"breaker_cooldown" design:"breaker_cooldown"`
	ControlRPCTimeout Duration `key:"control_rpc_timeout" design:"control_rpc_timeout"`
	ReconnectMax      Duration `key:"node_reconnect_backoff_max" design:"node_reconnect_backoff_max"`
	ReadLocalitySlack int      `key:"read_locality_slack" design:"read_locality_slack"`

	MaxPackInputSize Size     `key:"max_pack_input_size" design:"max_pack_input_size"`
	HookTimeout      Duration `key:"hook_timeout" design:"hook_timeout"`
	BulkChunkSize    Size     `key:"bulk_chunk_size" design:"bulk_chunk_size"`
	TeeReplicaBuffer Size     `key:"tee_replica_buffer" design:"tee_replica_buffer"`
	TeeDropAfter     Duration `key:"tee_drop_after" design:"tee_drop_after"`
	TeeBufferBudget  Size     `key:"tee_buffer_budget" design:"tee_buffer_budget"`
	AdmissionWait    Duration `key:"admission_wait" design:"admission_wait"`
	BulkStreamWindow Size     `key:"bulk_stream_window" design:"bulk_stream_window"`
	BulkConnWindow   Size     `key:"bulk_conn_window" design:"bulk_conn_window"`

	MinRouters   int      `key:"min_routers" design:"min_routers"`
	DrainDelay   Duration `key:"drain_delay" design:"drain_delay"`
	DrainTimeout Duration `key:"drain_timeout" design:"drain_timeout"`
	ReadyPGGrace Duration `key:"ready_pg_grace" design:"ready_pg_grace"`

	SessionTokenTTL Duration `key:"session_token_ttl" design:"session_token_ttl"`
	// PlatformKEKFile unwraps router_keys (design §11.8); unset, the router has no session keys.
	PlatformKEKFile   string   `key:"platform_kek_file" secretfile:"one" help:"platform KEK key file (compose and tests; production uses Transit or KMS)"`
	AuthzCacheTTL     Duration `key:"authz_cache_ttl" design:"authz_cache_ttl"`
	AuthFailureBurst  int      `key:"auth_failure_burst" design:"auth_failure_burst"`
	AuthFailureRefill Duration `key:"auth_failure_refill" design:"auth_failure_refill"`
	SessionTTL        Duration `key:"session_ttl" design:"session_ttl"`
	// The nodes' signing keys (M6.G1), for AdminService.ListSigningKeys: the router only reads
	// their public halves, so a Transit token here needs read and list on the keys, not sign.
	SigningKeys          string   `key:"signing_keys" help:"the nodes' signing_keys, to list their public keys: file:<dir> or transit:<url>[#mount]"`
	SigningTokenFile     string   `key:"signing_token_file" secret:"true" secretfile:"one" help:"OpenBao/Vault token file for transit: signing_keys"`
	TokenMaxTTL          Duration `key:"token_max_ttl" design:"token_max_ttl"`
	FederatedTokenMaxTTL Duration `key:"federated_token_max_ttl" design:"federated_token_max_ttl"`
	ClockSkew            Duration `key:"clock_skew" design:"clock_skew"`
	JWKSRefresh          Duration `key:"jwks_refresh" design:"jwks_refresh"`
	AccessLogRetention   Duration `key:"access_log_retention" design:"access_log_retention"`

	// The forge's AuthzProviderService (M5.A1): with one, it decides authorization instead of
	// gitdb's grants, teams and ref rules.
	AuthzProviderAddr    string   `key:"authz_provider_addr" help:"AuthzProviderService gRPC target; unset uses gitdb's own grants"`
	AuthzProviderCAFile  string   `key:"authz_provider_ca_file" help:"CA for the authz provider's TLS certificate; unset dials in plaintext (unix sockets)"`
	AuthzProviderTimeout Duration `key:"authz_provider_timeout" default:"2s" help:"bound on one authz provider call"`
	AuthzProviderMaxTTL  Duration `key:"authz_provider_max_ttl" default:"5m" help:"cap on how long an authz provider answer is cached"`
	// A forge that proxies git over HTTPS (Hagane does) names its addresses here, so the
	// router takes the client's address from X-Forwarded-For: for the access log, and for
	// CheckRequest.client_ip, which a forge's IP allowlist decides on.
	TrustedProxies string `key:"trusted_proxies" help:"comma-separated CIDRs whose X-Forwarded-For git over HTTPS believes"`
}

// Node configures gitdb-node (design §3, §5.1, §7.1, §8, §11.9).
type Node struct {
	Common      `key:""`
	ObjectStore ObjectStore `key:"object_store"`

	NodeID        string `key:"node_id" required:"true" help:"this node's id in the nodes table"`
	DataDir       string `key:"data_dir" required:"true" help:"directory holding the repositories"`
	ControlListen string `key:"control_listen" default:":7001" help:"control-plane gRPC listener (design §10.1)"`
	BulkListen    string `key:"bulk_listen" default:":7002" help:"bulk-plane gRPC listener (design §10.1)"`
	ReadListen    string `key:"read_listen" default:":7003" help:"public git API read listener (M5.R1); empty serves none"`
	// Addresses the router dials, when they differ from the listeners (e.g. behind NAT).
	ControlAdvertise string `key:"control_advertise"`
	BulkAdvertise    string `key:"bulk_advertise"`
	ReadAdvertise    string `key:"read_advertise"`
	// The public API's reads (M5.R1): admission, time bound, and the cgroup v2 directory their
	// git processes start in, so they can't starve Apply or upload-pack (empty: nice/ionice).
	ReadConcurrency  int      `key:"read_concurrency" design:"read_concurrency"`
	ReadTimeout      Duration `key:"read_timeout" design:"read_timeout"`
	ReadCgroup       string   `key:"read_cgroup" help:"cgroup v2 directory for the public API's git processes; empty runs them under nice"`
	ArchiveCacheSize Size     `key:"archive_cache_size" design:"archive_cache_size"`
	// Server-side signing of what API writes make (M6.G1): the keys, and what a write does
	// when they can't sign (required: fail, retryably; best_effort: write it unsigned).
	SigningKeys      string `key:"signing_keys" help:"keys that sign API writes' commits and tags: file:<dir> or transit:<url>[#mount]; empty writes them unsigned"`
	SigningTokenFile string `key:"signing_token_file" secret:"true" secretfile:"one" help:"OpenBao/Vault token file for transit: signing_keys"`
	SigningMode      string `key:"signing_mode" default:"required" help:"when signing_keys can't sign: required fails the write (retryably), best_effort writes it unsigned and counts it"`
	SigningFormat    string `key:"signing_format" default:"ssh" help:"the signatures' format: ssh (git's gpg.format=ssh) or openpgp (gpg, git's default)"`
	// Mirrors (M6.X1): admission, time bound, where they may dial (on the resolved address),
	// and where their credentials are read from.
	MirrorConcurrency      int      `key:"mirror_concurrency" default:"4" help:"mirror fetches and pushes running at once on this node; 0 turns mirrors off"`
	MirrorTimeout          Duration `key:"mirror_timeout" design:"mirror_timeout" help:"bound on one mirror fetch or push"`
	MirrorMaxTimeout       Duration `key:"mirror_max_timeout" design:"mirror_max_timeout" help:"the longest a caller may ask one mirror fetch to take"`
	MirrorMaxInputSize     Size     `key:"mirror_max_input_size" design:"mirror_max_input_size" help:"bound on one import's pack, in place of max_pack_input_size"`
	MirrorAllow            string   `key:"mirror_allow" help:"comma-separated CIDRs mirrors may reach although they're private, loopback or link-local"`
	MirrorDeny             string   `key:"mirror_deny" help:"comma-separated CIDRs mirrors may never reach; wins over mirror_allow"`
	MirrorAllowHTTP        bool     `key:"mirror_allow_http" help:"let mirrors use plain http:// (port 80, or mirror_ports)"`
	MirrorPorts            string   `key:"mirror_ports" help:"comma-separated ports mirrors may reach besides 443"`
	MirrorSecrets          string   `key:"mirror_secrets" help:"where mirror credential references are read: bao:<url> (KV v2) or file:<dir>; empty takes no credentials"`
	MirrorSecretsTokenFile string   `key:"mirror_secrets_token_file" secret:"true" secretfile:"one" help:"OpenBao/Vault token file for bao: mirror_secrets, allowed to read under mirror_secret_prefix"`
	MirrorSecretPrefix     string   `key:"mirror_secret_prefix" help:"the only path credential references may name, e.g. kv/gitdb-mirrors; required with mirror_secrets"`
	// Failure domains: replicas of a repo spread over zones, then hosts (design §7,
	// "Placement"). Empty leaves what the nodes row has, which gitdb-operator fills in on
	// Kubernetes; a node with no host known counts as a host of its own.
	Zone string `key:"zone" help:"the zone (or rack, or room) this node runs in"`
	Host string `key:"host" help:"the machine this node runs on; set it when several nodes share one"`

	HeartbeatInterval     Duration `key:"heartbeat_interval" design:"heartbeat_interval"`
	IncomingSweepInterval Duration `key:"incoming_sweep_interval" design:"incoming_sweep_interval"`
	// ReplicaCheckInterval is how often the node checks that its replicas are on disk and
	// stamps the missing ones lost (alert GitDBRepoReplicasLost).
	ReplicaCheckInterval  Duration `key:"replica_check_interval" design:"replica_check_interval"`
	ControlRPCTimeout     Duration `key:"control_rpc_timeout" design:"control_rpc_timeout"`
	ReconnectMax          Duration `key:"node_reconnect_backoff_max" design:"node_reconnect_backoff_max"`
	PrepareWorkersPerDisk int      `key:"prepare_workers_per_disk" design:"prepare_workers_per_disk"`
	MaintWorkersPerDisk   int      `key:"maint_workers_per_disk" design:"maint_workers_per_disk"`
	MaintPackThreads      int      `key:"maint_pack_threads" design:"maint_pack_threads"`
	PruneGrace            Duration `key:"prune_grace" design:"prune_grace"`
	BulkStreamWindow      Size     `key:"bulk_stream_window" design:"bulk_stream_window"`
	BulkConnWindow        Size     `key:"bulk_conn_window" design:"bulk_conn_window"`
	MaxPackInputSize      Size     `key:"max_pack_input_size" design:"max_pack_input_size"`

	// The operator's custom hook (M3.H2): a PolicyHookService gRPC target. Unset runs none.
	PolicyHookAddr   string `key:"policy_hook_addr" help:"custom policy hook gRPC target, e.g. unix:///run/gitdb-hook.sock"`
	PolicyHookCAFile string `key:"policy_hook_ca_file" help:"CA for the policy hook's TLS certificate; unset dials in plaintext"`

	// SecretFindingKeyFile holds the secret that keys finding fingerprints (design §11.9), a
	// Restricted platform key. Every node needs the same one, or fingerprints don't match.
	SecretFindingKeyFile string `key:"secret_finding_key_file" secret:"true" secretfile:"one" help:"key file for secret-finding fingerprints (HMAC); unset uses a random per-process key"`
	SecretScanDisabled   bool   `key:"secret_scan_disabled" help:"turn the built-in secret scan off"`

	SecretScanBudget   Duration `key:"secret_scan_budget" design:"secret_scan_budget"`
	SecretScanMaxBlob  Size     `key:"secret_scan_max_blob" design:"secret_scan_max_blob"`
	SecretScanMaxPaths int      `key:"secret_scan_max_paths" design:"secret_scan_max_paths"`
	SecretScanMaxLines int      `key:"secret_scan_max_lines" design:"secret_scan_max_lines"`
}

// Reconciler configures gitdb-reconciler (design §7, §8, §9, §11.8, §11.10).
type Reconciler struct {
	Common      `key:""`
	ObjectStore ObjectStore `key:"object_store"`
	// KEKStore holds the per-org KEKs (design §11.8): file:<dir>, transit:<url>[#<mount>] or
	// kms:<region>[#<alias prefix>]; empty turns backups off.
	KEKStore     string `key:"kek_store" help:"per-org KEK store for backups: file:<dir>, transit:<url>[#mount] or kms:<region>[#alias-prefix]; empty turns backups off"`
	KEKTokenFile string `key:"kek_token_file" secret:"true" secretfile:"one" help:"OpenBao/Vault token file for a transit: kek_store"`

	ReplicationFactor  int      `key:"replication_factor" design:"replication_factor"`
	WriteQuorum        int      `key:"write_quorum" design:"write_quorum"`
	HealAfter          Duration `key:"heal_after" design:"heal_after"`
	LockPoll           Duration `key:"reconciler_lock_poll" design:"reconciler_lock_poll"`
	ReplaceConcurrency int      `key:"replace_concurrency" design:"replace_concurrency"`
	// RebalanceThreshold is how far above the cluster's mean disk use, as a share of its
	// capacity, a node must be before the reconciler moves replicas off it; 0 turns space moves
	// off.
	RebalanceThreshold float64  `key:"rebalance_threshold" design:"rebalance_threshold"`
	TxnTTL             Duration `key:"txn_ttl" design:"txn_ttl"`
	HeartbeatTTL       Duration `key:"heartbeat_ttl" design:"heartbeat_ttl"`
	DeadAfter          Duration `key:"dead_after" design:"dead_after"`
	PruneGrace         Duration `key:"prune_grace" design:"prune_grace"`
	ControlRPCTimeout  Duration `key:"control_rpc_timeout" design:"control_rpc_timeout"`
	ReconnectMax       Duration `key:"node_reconnect_backoff_max" design:"node_reconnect_backoff_max"`
	SessionKeyRotation Duration `key:"session_key_rotation" design:"session_key_rotation"`
	// PlatformKEKFile wraps router_keys (design §11.8); unset, keys are not rotated.
	PlatformKEKFile    string   `key:"platform_kek_file" secretfile:"one" help:"platform KEK key file (compose and tests; production uses Transit or KMS)"`
	HostkeyOverlap     Duration `key:"hostkey_overlap" design:"hostkey_overlap"`
	KEKRotation        Duration `key:"kek_rotation" design:"kek_rotation"`
	BackupInterval     Duration `key:"backup_interval" design:"backup_interval"`
	BackupFullInterval Duration `key:"backup_full_interval" design:"backup_full_interval"`
	BackupRetention    Duration `key:"backup_retention" design:"backup_retention"`
	// DeleteGrace is how long a deleted repo is kept whole, and can be restored, before its
	// replicas are purged (M6.D1). It may not exceed backup_retention.
	DeleteGrace Duration `key:"delete_grace" design:"delete_grace"`
	// ErasureWindow is the published bound for erasing a tenant from live systems (design
	// §11.10). KEKSnapshotRetention is how long the KEK store keeps its own snapshots (Raft
	// snapshots, KMS backups): a destroyed KEK survives in them that long, so it must be
	// shorter than the window. The reconciler refuses to start otherwise.
	ErasureWindow        Duration `key:"erasure_window" design:"erasure_window"`
	KEKSnapshotRetention Duration `key:"kek_snapshot_retention" design:"kek_snapshot_retention"`
	AuditRetention       Duration `key:"audit_retention" design:"audit_retention"`
	PGBackupRetention    Duration `key:"pg_backup_retention" design:"pg_backup_retention"`
	// GitAccessRetention is how long git_access keeps a record (M5.E2). A forge consuming
	// StreamGitAccess keeps its own copy, so this only has to cover its downtime.
	GitAccessRetention Duration `key:"git_access_retention" design:"git_access_retention" help:"how long git_access keeps clone, fetch and refusal records"`
}

// Operator configures gitdb-operator, the Kubernetes operator for node lifecycle (M4.K1). It
// logs into PostgreSQL as gitdb_operator (migration 0022); tls.* is unused.
type Operator struct {
	Common `key:""`

	// Namespace limits the operator to some namespaces' NodeSets: one, or several separated by
	// commas (OLM's olm.targetNamespaces). Empty watches all.
	Namespace string `key:"namespace" help:"namespaces whose NodeSets to run, comma-separated; empty means every namespace"`
	// LeaderElection lets several replicas run with one active, through a Lease.
	LeaderElection bool `key:"leader_election" help:"elect a leader through a Lease, for more than one replica"`
	// ManageNodeLogins creates node_<id> logins and disables retired ones. Off when they are
	// provisioned outside the operator (PostgreSQL before 16, or a managed database).
	ManageNodeLogins bool     `key:"manage_node_logins" default:"true" help:"create and disable the nodes' PostgreSQL logins"`
	Resync           Duration `key:"resync" default:"15s" help:"how often each NodeSet is looked at when nothing in Kubernetes changes"`
	// Concurrency is how many NodeSets are reconciled at once.
	Concurrency int `key:"concurrency" default:"1" help:"how many NodeSets to reconcile at once"`

	HeartbeatTTL Duration `key:"heartbeat_ttl" design:"heartbeat_ttl"`
}

// OptionalKeys are the Common settings the operator may go without: pg.dsn is needed only for NodeSets without spec.postgres.operatorLogin. An
// operator that runs several GitDB clusters (an OLM install) has none of its own.
func (*Operator) OptionalKeys() []string { return []string{"pg.dsn"} }

// Namespaces are the namespaces Namespace lists; none means every namespace.
func (o *Operator) Namespaces() []string {
	var out []string
	for _, n := range strings.Split(o.Namespace, ",") {
		if n = strings.TrimSpace(n); n != "" && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}
