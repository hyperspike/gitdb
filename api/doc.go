// Package api is gitdb's public contract for a forge, as its own Go module so that
// importing it brings in only gRPC and protobuf (M5).
//
//   - gen/gitdb/git/v1: the public git API the routers serve (reads, views, writes, events);
//   - gen/gitdb/admin/v1: AdminService, orgs, repos and users, as the REST admin API;
//   - gen/gitdb/authz/v1: AuthzProvider, which the forge serves and gitdb asks (M5.A1);
//   - gen/gitdb/hook/v1: PolicyHook, which a policy service serves and gitdb asks (M3.H2);
//   - client: a thin dialer for the public API, with credentials and acting-for.
//
// The code under gen is generated from proto/ (make generate) and versioned with buf
// breaking checks; everything else in gitdb, the node protocol included, stays internal.
package api
