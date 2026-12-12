// Package auth authenticates git clients and authorizes them on repos (design §11.2–§11.4):
// the token format, HTTP credential parsing, and cached lookups of credentials and effective
// roles. PostgreSQL is reached through the Store interface.
package auth
