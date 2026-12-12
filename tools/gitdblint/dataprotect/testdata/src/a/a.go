package a

import "log/slog"

const refKey = "ref"

func telemetry(l *slog.Logger, p string) {
	l.Info("push", "repo_id", 7)   // ok
	l.Info("push", "path", p)      // want `telemetry key "path"`
	l.Info("push", refKey, p)      // want `telemetry key "ref"`
	_ = slog.String("Ref_Name", p) // want `telemetry key "Ref_Name"`
	l.With(slog.Group("g", slog.Int("txid", 1))).Info("ok")
	_ = slog.Any("repo_path", p)     // want `telemetry key "repo_path"`
	_ = map[string]string{"path": p} // ok: not a telemetry call
}

const (
	okTx       = "SELECT set_config('gitdb.org_id', $1, true)"
	okLocal    = "SET LOCAL statement_timeout = '1s'"
	okUpdate   = "UPDATE repos SET generation = generation + 1 WHERE id = $1"
	okProse    = "Set succeeded without failpoints"
	okProse2   = "set the org context first"
	badSet     = "SET search_path = public"                     // want `session-level SET is banned`
	badSecond  = "BEGIN; SET ROLE gitdb_owner"                  // want `session-level SET is banned`
	badSession = "SET SESSION search_path TO public"            // want `session-level SET is banned`
	badConfig  = "SELECT set_config('gitdb.org_id', $1, false)" // want `session-level set_config`
)
