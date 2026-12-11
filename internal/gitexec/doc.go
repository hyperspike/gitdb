// Package gitexec is the only place that runs git subprocesses. It owns their environment,
// timeouts, cgroups, stderr capture and pinned config such as core.fsync.
package gitexec
