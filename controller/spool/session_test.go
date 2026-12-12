package spool

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// The session area holds a session's traffic in both directions: the person's
// messages, read back by the pod, and the pod's turns, forwarded to the
// backend. It must keep both out of the artifact path, return messages in seq
// order, and hold a turn until it is dropped explicitly.

func turn(attempt, n int32) SpooledTurn {
	return SpooledTurn{RunID: testRun, Epoch: 3, Report: runv1.TurnReport{
		RunID: testRun, Attempt: attempt, Turn: n,
		Reply: runv1.TurnReply{Text: "answer", State: runv1.TurnNeedsInput},
	}}
}

func TestMessagesAreReadBackAboveWhatThePodHoldsInSeqOrder(t *testing.T) {
	s := open(t)
	for _, seq := range []int64{12, 3, 1, 2} {
		if err := s.WriteMessage(testRun, runv1.SessionMessage{Seq: seq, Text: "m"}); err != nil {
			t.Fatalf("write %d: %v", seq, err)
		}
	}
	got, err := s.Messages(testRun, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	var seqs []int64
	for _, m := range got {
		seqs = append(seqs, m.Seq)
	}
	if len(seqs) != 3 || seqs[0] != 2 || seqs[1] != 3 || seqs[2] != 12 {
		t.Fatalf("got seqs %v, want [2 3 12]", seqs)
	}
	limited, err := s.Messages(testRun, 0, 2)
	if err != nil || len(limited) != 2 || limited[1].Seq != 2 {
		t.Fatalf("a limited read returned %+v, %v", limited, err)
	}
	none, err := s.Messages("01J8X4K2ZQ7YB3M9F0R5W6T8CE", 0, 16)
	if err != nil || none == nil || len(none) != 0 {
		t.Fatalf("a run with no messages read as %v, %v", none, err)
	}
}

func TestAMessageFetchedTwiceKeepsItsFirstCopy(t *testing.T) {
	s := open(t)
	if err := s.WriteMessage(testRun, runv1.SessionMessage{Seq: 1, Text: "first"}); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteMessage(testRun, runv1.SessionMessage{Seq: 1, Text: "second"}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Messages(testRun, 0, 0)
	if len(got) != 1 || got[0].Text != "first" {
		t.Fatalf("got %+v", got)
	}
}

func TestSessionTrafficIsNeverPendingAsAnArtifact(t *testing.T) {
	s := open(t)
	if err := s.WriteMessage(testRun, runv1.SessionMessage{Seq: 1, Text: "m"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteTurn(turn(1, 1)); err != nil {
		t.Fatal(err)
	}
	pending, err := s.Pending()
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending artifacts: %+v, %v", pending, err)
	}
	if s.Spent(testRun) != 0 {
		t.Fatal("session traffic spent the artifact budget")
	}
}

func TestTurnsArePendingInAttemptAndTurnOrderUntilDropped(t *testing.T) {
	s := open(t)
	for _, tr := range []SpooledTurn{turn(2, 1), turn(1, 10), turn(1, 2)} {
		existed, err := s.WriteTurn(tr)
		if err != nil || existed {
			t.Fatalf("write %d/%d: existed=%v err=%v", tr.Report.Attempt, tr.Report.Turn, existed, err)
		}
	}
	existed, err := s.WriteTurn(turn(1, 2))
	if err != nil || !existed {
		t.Fatalf("a repeated turn was not recognised: existed=%v err=%v", existed, err)
	}

	pending, err := s.PendingTurns()
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, p := range pending {
		order = append(order, fmt.Sprintf("%d/%d", p.Report.Attempt, p.Report.Turn))
		if p.Epoch != 3 {
			t.Errorf("the epoch was lost: %d", p.Epoch)
		}
	}
	if strings.Join(order, " ") != "1/2 1/10 2/1" {
		t.Fatalf("order %v", order)
	}
	if !s.HasPendingTurns(testRun) {
		t.Fatal("HasPendingTurns is false with three spooled")
	}

	for _, p := range pending {
		if err := s.TurnDone(testRun, p.Report.Attempt, p.Report.Turn); err != nil {
			t.Fatal(err)
		}
	}
	if left, _ := s.PendingTurns(); len(left) != 0 || s.HasPendingTurns(testRun) {
		t.Fatalf("turns left after every one was dropped: %+v", left)
	}
}

func TestASpooledTurnSurvivesReopeningTheSpool(t *testing.T) {
	root := t.TempDir()
	first, err := Open(Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.WriteTurn(turn(1, 1)); err != nil {
		t.Fatal(err)
	}
	second, err := Open(Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := second.PendingTurns()
	if err != nil || len(pending) != 1 || pending[0].Report.Turn != 1 {
		t.Fatalf("after a restart: %+v, %v", pending, err)
	}
}

func TestForgettingARunDropsItsSessionTraffic(t *testing.T) {
	s := open(t)
	_ = s.WriteMessage(testRun, runv1.SessionMessage{Seq: 1, Text: "m"})
	_, _ = s.WriteTurn(turn(1, 1))
	if err := s.Forget(testRun); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Root(), sessionsDir, string(testRun))); !os.IsNotExist(err) {
		t.Fatalf("the session area outlived Forget: %v", err)
	}
}

func TestASweepDropsOnlyTheSessionsOfRunsNoLongerHeld(t *testing.T) {
	s := open(t)
	held := runv1.ULID("01J8X4K2ZQ7YB3M9F0R5W6T8CE")
	_ = s.WriteMessage(testRun, runv1.SessionMessage{Seq: 1, Text: "m"})
	_ = s.WriteMessage(held, runv1.SessionMessage{Seq: 1, Text: "m"})

	// Nothing is old enough yet.
	if n, err := s.SweepSessions(func(id runv1.ULID) bool { return id == held }, time.Now().Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("a fresh session was swept: %d, %v", n, err)
	}
	n, err := s.SweepSessions(func(id runv1.ULID) bool { return id == held }, time.Now().Add(time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("swept %d, %v; want 1", n, err)
	}
	if got, _ := s.Messages(held, 0, 0); len(got) != 1 {
		t.Fatal("a held run's messages were swept")
	}
}

func TestASessionAreaRefusesSomethingThatIsNotARunID(t *testing.T) {
	s := open(t)
	if err := s.WriteMessage("../escape", runv1.SessionMessage{Seq: 1}); err == nil {
		t.Fatal("a path was accepted as a run id")
	}
	if _, err := s.WriteTurn(SpooledTurn{RunID: "../escape", Report: runv1.TurnReport{Attempt: 1, Turn: 1}}); err == nil {
		t.Fatal("a path was accepted as a run id")
	}
}
