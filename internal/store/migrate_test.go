package store

import (
	"io/fs"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var migrationName = regexp.MustCompile(`^(\d{4})_[a-z0-9_]+\.sql$`)

// Migrations are numbered densely from 1, SchemaVersion is the newest, and each one records
// its own number in gitdb.schema_version.
func TestMigrationsMatchSchemaVersion(t *testing.T) {
	entries, err := fs.ReadDir(Migrations(), ".")
	if err != nil {
		t.Fatal(err)
	}
	for i, e := range entries {
		m := migrationName.FindStringSubmatch(e.Name())
		if m == nil {
			t.Fatalf("migration %q is not named NNNN_name.sql", e.Name())
		}
		n, _ := strconv.Atoi(m[1])
		if n != i+1 {
			t.Fatalf("migration %q: want number %04d (dense from 0001)", e.Name(), i+1)
		}
		body, err := fs.ReadFile(Migrations(), e.Name())
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), "+goose Down") {
			t.Errorf("migration %q has a Down section; migrations are forward-only (plan §3)", e.Name())
		}
		sets := regexp.MustCompile(`(?is)gitdb\.schema_version\b.*?(?:VALUES\s*\(|SET\s+version\s*=\s*)` + strconv.Itoa(n) + `\b`)
		if !sets.Match(body) {
			t.Errorf("migration %q must set gitdb.schema_version to %d", e.Name(), n)
		}
	}
	if len(entries) != SchemaVersion {
		t.Fatalf("SchemaVersion = %d, but there are %d migrations", SchemaVersion, len(entries))
	}
}
