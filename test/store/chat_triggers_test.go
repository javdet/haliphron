package store

import (
	"database/sql"
	"testing"
)

// chat_triggers: the claim that turns a message delivered to every replica into
// one run, and the row that remembers the reply the run owes.

func claimMessage(t *testing.T, conn *sql.DB, messageID string) bool {
	t.Helper()
	res, err := conn.Exec(`
		INSERT INTO chat_triggers (platform, message_id, channel_id, thread_id, user_id, username,
		                           next_attempt_at)
		VALUES ('mattermost', $1, 'channel', $1, 'user', 'alice', now() + interval '5 minutes')
		ON CONFLICT (tenant_id, platform, message_id) DO NOTHING`, messageID)
	if err != nil {
		t.Fatalf("claim %s: %v", messageID, err)
	}
	n, _ := res.RowsAffected()
	return n == 1
}

func TestAChatMessageCanBeClaimedOnlyOnce(t *testing.T) {
	t.Parallel()
	conn := newDB(t)

	if !claimMessage(t, conn, "post-1") {
		t.Fatal("the first claim lost")
	}
	if claimMessage(t, conn, "post-1") {
		t.Error("a second replica claimed the same message")
	}
	if !claimMessage(t, conn, "post-2") {
		t.Error("a different message could not be claimed")
	}
}

func TestASendersNameAndEmailDefaultToEmptyAndAreBounded(t *testing.T) {
	t.Parallel()
	conn := newDB(t)
	claimMessage(t, conn, "post-1")

	var name, email string
	if err := conn.QueryRow(`SELECT user_full_name, user_email FROM chat_triggers
		WHERE message_id = 'post-1'`).Scan(&name, &email); err != nil {
		t.Fatalf("read: %v", err)
	}
	if name != "" || email != "" {
		t.Errorf("a claim without a profile reads %q %q, want both empty", name, email)
	}
	if _, err := conn.Exec(`UPDATE chat_triggers SET user_full_name = repeat('a', 256),
		user_email = repeat('b', 256) WHERE message_id = 'post-1'`); err != nil {
		t.Errorf("256 characters each refused: %v", err)
	}
	for _, col := range []string{"user_full_name", "user_email"} {
		if _, err := conn.Exec(`UPDATE chat_triggers SET ` + col + ` = repeat('a', 257)
			WHERE message_id = 'post-1'`); err == nil {
			t.Errorf("%s took 257 characters", col)
		}
	}
}

func TestATriggerCannotCarryBothARunAndARefusal(t *testing.T) {
	t.Parallel()
	conn := newDB(t)
	f := seed(t, conn)
	claimMessage(t, conn, "post-1")

	if _, err := conn.Exec(`UPDATE chat_triggers SET run_id = $1 WHERE message_id = 'post-1'`, f.runID); err != nil {
		t.Fatalf("link: %v", err)
	}
	if _, err := conn.Exec(`UPDATE chat_triggers SET refusal = 'no' WHERE message_id = 'post-1'`); err == nil {
		t.Error("a message that started a run was also refused")
	}
	if _, err := conn.Exec(`UPDATE chat_triggers SET replied_at = now(), abandoned_at = now()
		WHERE message_id = 'post-1'`); err == nil {
		t.Error("a reply was both posted and given up on")
	}
}

func TestOneRunAnswersAtMostOneMessage(t *testing.T) {
	t.Parallel()
	conn := newDB(t)
	f := seed(t, conn)
	claimMessage(t, conn, "post-1")
	claimMessage(t, conn, "post-2")

	if _, err := conn.Exec(`UPDATE chat_triggers SET run_id = $1 WHERE message_id = 'post-1'`, f.runID); err != nil {
		t.Fatalf("link: %v", err)
	}
	if _, err := conn.Exec(`UPDATE chat_triggers SET run_id = $1 WHERE message_id = 'post-2'`, f.runID); err == nil {
		t.Error("one run was linked to two messages")
	}
}

func TestDeletingARunDeletesWhatItOwedAChat(t *testing.T) {
	t.Parallel()
	conn := newDB(t)
	f := seed(t, conn)
	claimMessage(t, conn, "post-1")
	if _, err := conn.Exec(`UPDATE chat_triggers SET run_id = $1 WHERE message_id = 'post-1'`, f.runID); err != nil {
		t.Fatalf("link: %v", err)
	}

	if _, err := conn.Exec(`DELETE FROM run_attempts WHERE run_id = $1`, f.runID); err != nil {
		t.Fatalf("delete attempts: %v", err)
	}
	if _, err := conn.Exec(`DELETE FROM runs WHERE id = $1`, f.runID); err != nil {
		t.Fatalf("delete run: %v", err)
	}
	var n int
	if err := conn.QueryRow(`SELECT count(*) FROM chat_triggers`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d triggers outlived their run", n)
	}
}

func TestARunAdmittedFromMattermostSaysSo(t *testing.T) {
	t.Parallel()
	conn := newDB(t)
	f := seed(t, conn)
	if _, err := conn.Exec(`UPDATE runs SET created_via = 'mattermost' WHERE id = $1`, f.runID); err != nil {
		t.Errorf("created_via refuses mattermost: %v", err)
	}
}

func TestASlackMessageIsClaimedUnderItsOwnPlatform(t *testing.T) {
	t.Parallel()
	conn := newDB(t)
	claim := func(platform string) error {
		_, err := conn.Exec(`
			INSERT INTO chat_triggers (platform, message_id, channel_id, thread_id, user_id, username,
			                           next_attempt_at)
			VALUES ($1, 'C0123ABC:1712345678.000100', 'C0123ABC', 'C0123ABC:1712345678.000100',
			        'U0456DEF', 'alice', now())`, platform)
		return err
	}
	if err := claim("slack"); err != nil {
		t.Fatalf("a Slack message could not be claimed: %v", err)
	}
	// The same identifier on another platform is another message.
	if err := claim("mattermost"); err != nil {
		t.Errorf("the key is not scoped by platform: %v", err)
	}
	if err := claim("teams"); err == nil {
		t.Error("an unknown platform was accepted")
	}
	if _, err := conn.Exec(`INSERT INTO chat_integrations (platform, updated_by) VALUES ('slack', 'test')`); err != nil {
		t.Errorf("a Slack integration could not be saved: %v", err)
	}
}

func TestAnAlertRowMayLackAThreadOnlyWhileItHasASearchWindow(t *testing.T) {
	t.Parallel()
	conn := newDB(t)
	f := seed(t, conn)

	insert := func(messageID string, window bool) error {
		_, err := conn.Exec(`
			INSERT INTO chat_triggers (platform, message_id, channel_id, thread_id, user_id, username,
			                           next_attempt_at, alert_fingerprints, thread_search_since,
			                           thread_search_until, next_search_at)
			VALUES ('mattermost', $1, 'channel', NULL, 'alert-receiver:x', 'on-call', now(),
			        '{3f2a9c}', CASE WHEN $2 THEN now() - interval '5 minutes' END,
			        CASE WHEN $2 THEN now() + interval '10 minutes' END, now())`, messageID, window)
		return err
	}
	if err := insert("alert:"+f.runID, true); err != nil {
		t.Fatalf("an alert row with a search window and no thread was refused: %v", err)
	}
	if err := insert("alert:other", false); err == nil {
		t.Error("a row with neither a thread nor a search window was accepted")
	}
	if _, err := conn.Exec(`UPDATE chat_triggers SET thread_search_until = NULL
		WHERE message_id = $1`, "alert:"+f.runID); err == nil {
		t.Error("an alert row lost its window while its thread was still unknown")
	}
	if _, err := conn.Exec(`UPDATE chat_triggers SET thread_id = 'post-1', thread_found_at = now()
		WHERE message_id = $1`, "alert:"+f.runID); err != nil {
		t.Errorf("an alert row could not be given its thread: %v", err)
	}
}
