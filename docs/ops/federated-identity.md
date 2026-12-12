# CI and workload identity

A CI job or a Kubernetes pod can reach GitDB with the OIDC token its platform already gives it, so no long-lived GitDB token sits in a CI secret (design §11.2). The platform signs a short-lived JWT; GitDB checks it against the platform's published keys and maps it to a service account through a **trust policy**.

Setting one up takes three steps, all by an admin of the org that owns the service account:

1. Trust the platform's issuer, for the org or site-wide:

   ```sh
   gitdb issuer add --oidc <issuer-url> --audience gitdb --org acme
   ```

   The router fetches `<issuer-url>/.well-known/openid-configuration` and the JWKS it names. Keys are cached and refreshed every `jwks_refresh` (15m), and a token signed by a key not seen yet triggers a refetch, at most once a minute. If the issuer is unreachable, keys already fetched keep working; only tokens signed by a new key fail, with HTTP 503 (F30).

2. Create the service account and grant it a role:

   ```sh
   gitdb service-account create acme deployer
   gitdb grant add acme --principal acme/deployer --role write --repo api
   ```

3. Add a trust policy: which tokens map to the account. Every `--claim` must match; a value with `*`, `?` or `[…]` is a glob in which `*` stays within one `/`-separated segment and a whole `**` segment spans any number. A claim that is a list matches when any element does. A policy can narrow the account further with `--max-role`, `--repo` and `--ref-pattern`.

   ```sh
   gitdb trust-policy add acme --issuer <id> --service-account deployer \
       --claim repository=acme/api --claim ref=refs/heads/main --ref-pattern 'refs/heads/main'
   ```

   If the policies of more than one service account match a token, the request is refused as ambiguous, so write claims narrow enough to pick one account.

The token's `aud` must equal the issuer's audience, and its lifetime (`exp − iat`) may not exceed `federated_token_max_ttl` (1h). Git sends the token as the HTTP password (any user name) or as a Bearer header:

```sh
git -c http.extraHeader="Authorization: Bearer $TOKEN" push https://git.example.com/acme/api.git main
```

`gitdb trust-policy list <org>` shows an org's policies; `gitdb trust-policy disable <org> <id>` cuts a policy off, and `gitdb issuer remove <id>` an issuer. Both take effect on every router within milliseconds through `NOTIFY gitdb_authz`, and in any case within `authz_cache_ttl`.

## GitHub Actions

Issuer `https://token.actions.githubusercontent.com`. The job needs `permissions: id-token: write`; it then asks the runner for a token with GitDB's audience.

```yaml
permissions:
  id-token: write
  contents: read
steps:
  - name: Push to GitDB
    run: |
      TOKEN=$(curl -sSf -H "Authorization: bearer $ACTIONS_ID_TOKEN_REQUEST_TOKEN" \
        "$ACTIONS_ID_TOKEN_REQUEST_URL&audience=gitdb" | jq -r .value)
      git -c http.extraHeader="Authorization: Bearer $TOKEN" push https://git.example.com/acme/api.git HEAD:main
```

Useful claims: `repository` (`owner/repo`), `repository_owner`, `ref` (`refs/heads/main`), `environment`, `workflow_ref`, and `sub` (`repo:owner/repo:ref:refs/heads/main`, or `repo:owner/repo:environment:prod`). Match on `repository` or `repository_owner` at least: the issuer is shared by every GitHub repository, so a policy without one trusts all of them.

## GitLab CI

Issuer `https://gitlab.com`, or your instance's URL. Declare an ID token with GitDB's audience:

```yaml
push:
  id_tokens:
    GITDB_TOKEN:
      aud: gitdb
  script:
    - git -c http.extraHeader="Authorization: Bearer $GITDB_TOKEN" push https://git.example.com/acme/api.git HEAD:main
```

Useful claims: `project_path` (`group/project`), `namespace_path`, `ref`, `ref_type` (`branch` or `tag`), `ref_protected`, and `sub` (`project_path:group/project:ref_type:branch:ref:main`). As with GitHub, always match on `project_path` or `namespace_path`. GitLab's ID tokens live as long as the job's timeout; a timeout above an hour exceeds `federated_token_max_ttl` and is refused.

## Kubernetes

Issuer: the cluster's service-account issuer (`kubectl get --raw /.well-known/openid-configuration | jq -r .issuer`). Its discovery document and JWKS must be reachable from the routers without credentials; on most managed clusters they are public, and on others `--service-account-issuer` plus the `system:service-account-issuer-discovery` binding for unauthenticated users does it.

Mount a projected token with GitDB's audience:

```yaml
spec:
  serviceAccountName: runner
  containers:
    - name: build
      volumeMounts:
        - { name: gitdb-token, mountPath: /var/run/secrets/gitdb, readOnly: true }
  volumes:
    - name: gitdb-token
      projected:
        sources:
          - serviceAccountToken: { path: token, audience: gitdb, expirationSeconds: 3600 }
```

```sh
git -c http.extraHeader="Authorization: Bearer $(cat /var/run/secrets/gitdb/token)" clone https://git.example.com/acme/api.git
```

Match on `sub` (`system:serviceaccount:<namespace>:<name>`), for example `--claim 'sub=system:serviceaccount:build:runner'`. The kubelet refreshes the file before it expires, so read it for each git command rather than once.
