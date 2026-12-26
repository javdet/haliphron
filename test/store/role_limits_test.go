package store

import (
	"testing"
)

// Role limits (0028): the claims of the schema itself. What a limit reaches is
// app's and is tested in test/backend; here it is only that a limit, once
// recorded on a run, stays what it was, and that the tables never hold a limit
// that means nothing or one that admin could lift itself.

func TestARunsRoleLimitIsImmutableAndNeverEmpty(t *testing.T) {
	t.Parallel()
	conn := newDB(t)
	f := seed(t, conn)

	if _, err := conn.Exec(`UPDATE runs SET allowed_roles = ARRAY['reviewer'] WHERE id = $1`, f.runID); err == nil {
		t.Error("a run's role limit was set after admission")
	}
	if _, err := conn.Exec(`UPDATE runs SET priority = priority + 1 WHERE id = $1`, f.runID); err != nil {
		t.Errorf("an update that leaves the role limit alone was refused: %v", err)
	}

	insert := `
		INSERT INTO runs (id, created_by, created_via, spec, prompt, prompt_sha256,
		                  agent, model, timeout_seconds, depth, role_name, allowed_roles)
		VALUES ($1, 'test', 'api', $2::jsonb, 'p', sha256('p'::bytea),
		        'claude-code', 'anthropic/claude-opus-5', 3600, 0, 'reviewer', $3::text[])`
	if _, err := conn.Exec(insert, newULID(t), minimalSpec, "{}"); err == nil {
		t.Error("a run was admitted under a role limit of no roles")
	}
	limited := newULID(t)
	if _, err := conn.Exec(insert, limited, minimalSpec, "{reviewer}"); err != nil {
		t.Fatalf("a run with a role limit was refused: %v", err)
	}
	if _, err := conn.Exec(`UPDATE runs SET allowed_roles = NULL WHERE id = $1`, limited); err == nil {
		t.Error("a run's role limit was lifted after admission")
	}
}

func TestATokenLimitedToRolesIsNeverAdminAndNeverLimitedToNothing(t *testing.T) {
	t.Parallel()
	conn := newDB(t)

	insert := `
		INSERT INTO api_tokens (id, name, kind, token_sha256, scopes, allowed_roles, created_by)
		VALUES ($1, 'team', 'service', sha256($4::bytea), $2::text[], $3::text[], 'test')`
	for _, tc := range []struct {
		scopes, roles string
		ok            bool
	}{
		{"{runs:read,runs:write}", "{reviewer}", true},
		{"{runs:read}", "", true},
		{"{admin}", "", true},
		{"{admin}", "{reviewer}", false},
		{"{runs:read}", "{}", false},
	} {
		var roles any
		if tc.roles != "" {
			roles = tc.roles
		}
		id := newULID(t)
		_, err := conn.Exec(insert, id, tc.scopes, roles, []byte(id))
		if tc.ok && err != nil {
			t.Errorf("scopes %s, roles %q: refused: %v", tc.scopes, tc.roles, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("scopes %s, roles %q: accepted", tc.scopes, tc.roles)
		}
	}
}

func TestARunsStartLimitIsImmutableAndMayBeEmpty(t *testing.T) {
	t.Parallel()
	conn := newDB(t)
	f := seed(t, conn)

	insert := `
		INSERT INTO runs (id, created_by, created_via, spec, prompt, prompt_sha256,
		                  agent, model, timeout_seconds, depth, role_name, startable_roles)
		VALUES ($1, 'test', 'api', $2::jsonb, 'p', sha256('p'::bytea),
		        'claude-code', 'anthropic/claude-opus-5', 3600, 0, 'reviewer', '{}')`
	closed := newULID(t)
	if _, err := conn.Exec(insert, closed, minimalSpec); err != nil {
		t.Fatalf("a run that may start nothing was refused: %v", err)
	}
	for _, id := range []any{f.runID, closed} {
		if _, err := conn.Exec(`UPDATE runs SET startable_roles = ARRAY['sre'] WHERE id = $1`, id); err == nil {
			t.Error("what a run may start was widened after admission")
		}
		if _, err := conn.Exec(`UPDATE runs SET priority = priority + 1 WHERE id = $1`, id); err != nil {
			t.Errorf("an update that leaves the limit alone was refused: %v", err)
		}
	}
	if _, err := conn.Exec(`UPDATE runs SET startable_roles = NULL WHERE id = $1`, closed); err == nil {
		t.Error("the limit was lifted after admission")
	}
}
