# Front door rehearsal on Kubernetes with Cilium, 2026-12-13

M4.D1's Kubernetes target, `scripts/frontdoor-k8s.sh`. The setup:
- **Cluster:** minikube, 2 nodes, cri-o, Kubernetes 1.37.3, no kube-proxy.
- **Cilium 1.20.5:** kube-proxy replacement with Maglev and DSR (IP options), plus LB IPAM and the BGP control plane.
- **Fabric:** FRR 10.4.1 in AS 64512, with ECMP on the 5-tuple.
- **Routers:** three, from [deploy/kubernetes/router.yaml](../../deploy/kubernetes/router.yaml), in front of the compose cluster. `drain_delay` is 10s and `drain_timeout` 2m.
- **Load:** `TestFrontDoorDrain` from a client on FRR's side.
  - Four cloners alternate HTTPS and SSH, fetching a 64 MiB repo at a policed 40 Mbit/s (about a minute per clone).
  - Four pushers push small commits.
  - No connection may fail. A backend refusal that tells the client to retry is counted as rejected.

All on one laptop (Docker Desktop, 10 CPUs, 8 GiB), next to the compose cluster.

## Runs

| Run | Router build | Clone failures (HTTPS / SSH) | What it showed |
|---|---|---|---|
| 1 | 060fb91 | 2 / 2 hung | SSH clones hung 30 min; HTTPS resets. No router logs kept yet; pushes failed with node RPC timeouts (load, not the front door) |
| 2 | + `client_addr`, logs kept | 3 / 4 | Every reset within seconds of a router's `drained`, none at `draining`: slow clones cut when the drained router exited |
| 3 | + lingering close | 0 / 1 | One SSH clone "closed by remote host" when its router finished draining: the SSH server closed before the client disconnected |
| 4 | + SSH clients disconnect themselves | 0 / 0 | Pass, but the pod deletion hit a pod already terminating from the rollout |
| 5 | same, script waits for old pods | 0 / 0 | Pass, below |
| 6 | 7882ec3, rebuilt from the commit | 0 / 0 | Pass on the committed code, below: 22 / 22 clones, 8280 pushes ok, 14 rejected, 213 / 213 access records with the client address, no `drain_timeout` |
| 7 | 2026-12-14, with D2's changes: a probe on a new connection every second, a `matchall` rate limit, the median-clone check | 0 / 0 | Pass: 22 / 22 clones (median 67s), 6784 pushes ok, 36 rejected, 720 / 720 probes, 1572 / 1572 access records with the client address, no `drain_timeout` |

## Run 5

| t (UTC) | event |
|---|---|
| +30s (14:44:29) | rolling restart of the routers |
| +38s (14:44:37) | new routers ready |
| +71s (14:45:10) | old routers drained |
| +91s (14:45:30) | delete pod gitdb-router-dcfcd75b8-9mrbd |
| +133s (14:46:12) | pod drained, replacement ready |
| +153s (14:46:32) | drain node gitdb-fd-m02 |
| +204s (14:47:23) | node drained |
| +273s (14:48:32) | uncordoned, routers spread again |
| +293s (14:48:52) | restart the Cilium agents |
| +314s (14:49:13) | Cilium agents back |

Load: `{"clones_https_failed":0,"clones_https_max_s":78,"clones_https_ok":22,"clones_https_rejected":0,"clones_ssh_failed":0,"clones_ssh_max_s":87,"clones_ssh_ok":21,"clones_ssh_rejected":0,"failed":false,"pushes_failed":0,"pushes_max_s":21,"pushes_ok":6308,"pushes_rejected":32,"seconds":755,"size":67108864}` (exit 0)

Client address: 228 of 228 read access records carry the client's own address (10.62.0.240).

Router drains (UTC; a pod's last connection closed at `drained`):

| pod | draining | drained | drain_timeout reached |
|---|---|---|---|
| gitdb-router-7887ffbd6-bhjzt | 14:44:31 | 14:45:08 | 0 |
| gitdb-router-7887ffbd6-f75f7 | 14:44:34 | 14:44:44 | 0 |
| gitdb-router-7887ffbd6-tlsqq | 14:44:37 | 14:44:47 | 0 |
| gitdb-router-dcfcd75b8-9lsnz | 14:46:32 | 14:46:42 | 0 |
| gitdb-router-dcfcd75b8-9mrbd | 14:45:30 | 14:46:11 | 0 |
| gitdb-router-dcfcd75b8-nxb7z | 14:47:30 | 14:48:25 | 0 |
| gitdb-router-dcfcd75b8-rfcr6 | 14:47:26 | 14:48:31 | 0 |
| gitdb-router-dcfcd75b8-xhw9w | 14:46:38 | 14:47:22 | 0 |
| gitdb-router-dcfcd75b8-z477g | 14:47:28 | 14:48:29 | 0 |

The 32 rejected pushes were refusals from behind the routers ("1 of 3 replicas current, 2 needed": node RPCs timing out on the overloaded laptop), delivered over connections that held. Drains took 10s (no long connection on the router) to 65s (a clone finishing at the policed rate), all well within `drain_timeout`.

## Run 6

The same test with the router image rebuilt from 7882ec3.

| t (UTC) | event |
|---|---|
| +30s (18:12:25) | rolling restart of the routers |
| +36s (18:12:31) | new routers ready |
| +74s (18:13:09) | old routers drained |
| +94s (18:13:29) | delete pod gitdb-router-b59954778-ghq6f |
| +105s (18:13:40) | pod drained, replacement ready |
| +125s (18:14:00) | drain node gitdb-fd-m02 |
| +149s (18:14:24) | node drained |
| +214s (18:15:29) | uncordoned, routers spread again |
| +234s (18:15:49) | restart the Cilium agents |
| +247s (18:16:02) | Cilium agents back |

Load: `{"clones_https_failed":0,"clones_https_max_s":73,"clones_https_ok":22,"clones_https_rejected":0,"clones_ssh_failed":0,"clones_ssh_max_s":75,"clones_ssh_ok":22,"clones_ssh_rejected":0,"failed":false,"pushes_failed":0,"pushes_max_s":5,"pushes_ok":8280,"pushes_rejected":14,"seconds":757,"size":67108864}` (exit 0)

Client address: 213 of 213 read access records carry the client's own address (10.62.0.240).

Router drains (from each pod's log):

| pod | draining | drained | drain_timeout reached |
|---|---|---|---|
| gitdb-router-6b95db87dc-9mfqh | 18:12:27 | 18:13:04 | 0 |
| gitdb-router-6b95db87dc-n2fls | 18:12:31 | 18:13:08 | 0 |
| gitdb-router-6b95db87dc-ttpvp | 18:12:29 | 18:12:39 | 0 |
| gitdb-router-7759968d67-bxkwb | 18:11:40 | 18:11:50 | 0 |
| gitdb-router-7759968d67-dxx6f | 18:11:45 | 18:11:55 | 0 |
| gitdb-router-7759968d67-jgzbp | 18:11:43 | 18:11:53 | 0 |
| gitdb-router-b59954778-d5nqb | 18:14:30 | 18:15:27 | 0 |
| gitdb-router-b59954778-ghq6f | 18:13:30 | 18:13:40 | 0 |
| gitdb-router-b59954778-lf7n9 | 18:14:06 | 18:14:23 | 0 |
| gitdb-router-b59954778-mm6jg | 18:14:26 | 18:14:36 | 0 |
| gitdb-router-b59954778-tpw69 | 18:14:01 | 18:14:11 | 0 |
| gitdb-router-b59954778-xqglk | 18:14:28 | 18:15:28 | 0 |

## Run 7

The same test on 2026-12-14 with M4.D2's changes to it (see the [F27 results](f27-2026-12-14-minikube.md)).

| t (UTC) | event |
|---|---|
| +30s (13:35:30) | rolling restart of the routers |
| +37s (13:35:37) | new routers ready |
| +73s (13:36:13) | old routers drained |
| +93s (13:36:33) | delete pod gitdb-router-cfcc7cf54-dwz7d |
| +103s (13:36:43) | pod drained, replacement ready |
| +124s (13:37:04) | drain node gitdb-fd-m02 |
| +147s (13:37:27) | node drained |
| +222s (13:38:42) | uncordoned, routers spread again |
| +242s (13:39:02) | restart the Cilium agents |
| +256s (13:39:16) | Cilium agents back |

Load: `{"clones_https_failed":0,"clones_https_max_s":72,"clones_https_ok":22,"clones_https_rejected":0,"clones_median_s":67,"clones_ssh_failed":0,"clones_ssh_max_s":74,"clones_ssh_ok":22,"clones_ssh_rejected":0,"failed":false,"first_fail_s":-1,"last_fail_s":-1,"probes_failed":0,"probes_max_s":0,"probes_ok":720,"probes_rejected":0,"pushes_failed":0,"pushes_max_s":2,"pushes_ok":6784,"pushes_rejected":36,"recovery_max_s":0,"seconds":755,"size":67108864,"started_unix":1797255299,"unrecovered":0}` (exit 0)

Client address: 1572 of 1572 read access records carry the client's own address (10.62.0.240).

Router drains (from each pod's log):

| pod | draining | drained | drain_timeout reached |
|---|---|---|---|
| gitdb-router-6f7f7576db-87n6m | 13:35:32 | 13:36:07 | 0 |
| gitdb-router-6f7f7576db-hkhpg | 13:35:34 | 13:36:11 | 0 |
| gitdb-router-6f7f7576db-sbk8m | 13:35:37 | 13:36:09 | 0 |
| gitdb-router-cfcc7cf54-6kczj | 13:37:29 | 13:38:22 | 0 |
| gitdb-router-cfcc7cf54-9w2gf | 13:37:31 | 13:38:24 | 0 |
| gitdb-router-cfcc7cf54-dwz7d | 13:36:33 | 13:36:43 | 0 |
| gitdb-router-cfcc7cf54-gxzkt | 13:37:10 | 13:37:26 | 0 |
| gitdb-router-cfcc7cf54-mncg5 | 13:37:04 | 13:37:16 | 0 |
| gitdb-router-cfcc7cf54-zp87b | 13:37:33 | 13:38:40 | 0 |
