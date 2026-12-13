package store

import "testing"

func TestQueryName(t *testing.T) {
	for sql, want := range map[string]string{
		"-- name: Heartbeat :one\nUPDATE nodes SET ...": "Heartbeat",
		"  SELECT gitdb.current_org()":                  "SELECT",
		"-- a comment\ninsert into refs values ($1)":    "INSERT",
		"WITH x AS (SELECT 1) SELECT * FROM x":          "WITH",
		"select set_config($1, $2, true);":              "SELECT",
		"":                                              "query",
	} {
		if got := QueryName(sql); got != want {
			t.Errorf("QueryName(%q) = %q, want %q", sql, got, want)
		}
	}
}
