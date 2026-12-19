package store

import (
	"context"
	"testing"

	"github.com/automagicops/haliphron/db"
)

// Migration 0034 takes roles:write from the tokens that have it and leaves them
// able to read roles; 0035 gives every existing role a revision of its own.
// Applied over rows written by the release before them.
func TestTheRoleWriteScopeBecomesReadAndEveryRoleGetsARevision(t *testing.T) {
	t.Parallel()
	conn := newEmptyDB(t)
	ctx := context.Background()
	if err := db.Migrate(ctx, conn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	for {
		v, err := db.Version(ctx, conn)
		if err != nil {
			t.Fatal(err)
		}
		if v < 34 {
			break
		}
		if err := db.Down(ctx, conn); err != nil {
			t.Fatalf("roll back %d: %v", v, err)
		}
	}
	tokens := map[string]string{
		"runs:read,roles:write":  "runs:read,roles:read",
		"roles:read,roles:write": "roles:read",
		"runs:write":             "runs:write",
	}
	ids := map[string]string{}
	for before := range tokens {
		ids[before] = newULID(t)
		mustExec(t, conn, `
			INSERT INTO api_tokens (id, name, token_sha256, kind, scopes, created_by)
			VALUES ($1, $2::text, sha256(convert_to($2::text, 'UTF8')), 'service', string_to_array($2::text, ','), 'test')`, ids[before], before)
	}
	for _, name := range []string{"coder", "planner"} {
		mustExec(t, conn, `INSERT INTO roles (id, name, spec, created_by) VALUES ($1, $2, '{"model":"m"}', 'test')`,
			newULID(t), name)
	}
	if err := db.Migrate(ctx, conn); err != nil {
		t.Fatalf("migrate over existing rows: %v", err)
	}
	for before, want := range tokens {
		var got string
		mustQuery(t, conn, `SELECT array_to_string(scopes, ',') FROM api_tokens WHERE id = $1`, ids[before]).Scan(&got)
		if got != want {
			t.Errorf("scopes %s became %s, want %s", before, got, want)
		}
	}
	var distinct int
	mustQuery(t, conn, `SELECT count(DISTINCT revision) FROM roles WHERE name IN ('coder', 'planner')`).Scan(&distinct)
	if distinct != 2 {
		t.Errorf("two roles share %d revision(s)", distinct)
	}

	// The revision follows the spec and deletion, whichever statement writes.
	revision := func() (r int64) {
		mustQuery(t, conn, `SELECT revision FROM roles WHERE name = 'coder'`).Scan(&r)
		return r
	}
	at := revision()
	mustExec(t, conn, `UPDATE roles SET updated_by = 'x', spec = '{"model":"m"}' WHERE name = 'coder'`)
	if revision() != at {
		t.Error("saving an equal spec moved the revision")
	}
	for _, change := range []string{`spec = '{"model":"n"}'`, `deleted_at = now()`} {
		mustExec(t, conn, `UPDATE roles SET `+change+` WHERE name = 'coder'`)
		if now := revision(); now == at {
			t.Errorf("%s did not move the revision", change)
		} else {
			at = now
		}
	}
}
