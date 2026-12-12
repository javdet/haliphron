package lease

import (
	"testing"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"

	"github.com/automagicops/haliphron/dockerhost/state"
)

func TestACloseIsRecordedOnceAndOnlyForASession(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	cmd := clusterv1.Command{Type: clusterv1.CommandCloseSession, RunID: "01HZRUN0000000000000000000"}

	oneShot := &state.Run{}
	if Record(oneShot, cmd, now) || oneShot.IsSessionCloseRequested() {
		t.Fatal("a run without a session recorded a close")
	}

	r := &state.Run{Spec: runv1.RenderedRunSpec{Session: &runv1.SessionSpec{
		IdleTimeoutSeconds: 60, MaxLifetimeSeconds: 300, MaxTurns: 2}}}
	if !Record(r, cmd, now) || r.SessionCloseRequestedAt == nil || !r.SessionCloseRequestedAt.Equal(now) {
		t.Fatalf("the close was not recorded: %v", r.SessionCloseRequestedAt)
	}
	if Record(r, cmd, now.Add(time.Minute)) || !r.SessionCloseRequestedAt.Equal(now) {
		t.Fatal("a repeated close changed the row")
	}

	ended := &state.Run{Spec: r.Spec, Status: state.Status{Phase: runv1.PhaseSucceeded}}
	if Record(ended, cmd, now) {
		t.Fatal("a finished run recorded a close")
	}
}

func TestAMessagesCommandIsNotRecordedButCarriedOut(t *testing.T) {
	r := &state.Run{Spec: runv1.RenderedRunSpec{Session: &runv1.SessionSpec{
		IdleTimeoutSeconds: 60, MaxLifetimeSeconds: 300, MaxTurns: 2}}}
	if Record(r, clusterv1.Command{Type: clusterv1.CommandMessages, Seq: 3}, time.Now()) {
		t.Fatal("a messages command was recorded as a column write")
	}
}

func TestTheHostDeclaresSessions(t *testing.T) {
	found := false
	for _, f := range features {
		found = found || f == clusterv1.FeatureSessions
	}
	if !found {
		t.Fatalf("the host declares %v", features)
	}
	for _, f := range features {
		if f == clusterv1.FeatureEnvironments {
			t.Fatal("the host declares environments, which it does not mount")
		}
	}
}
