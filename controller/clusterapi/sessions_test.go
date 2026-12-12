package clusterapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

func TestAMessagesReadIsAGetCarryingTheEpochAndWhatIsHeld(t *testing.T) {
	var got *http.Request
	client, logged := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(clusterv1.LeaseMessagesResponse{
			RunID: "01J8X4K2ZQ7YB3M9F0R5W6T8CD",
			Messages: []runv1.SessionMessage{
				{Seq: 3, Text: "the private words of a person", CreatedAt: time.Now()},
			},
		})
	})
	resp, err := client.LeaseMessages(context.Background(), "01J8X4K2ZQ7YB3M9F0R5W6T8CD", 4, 2)
	if err != nil {
		t.Fatalf("messages: %v", err)
	}
	if len(resp.Messages) != 1 || resp.Messages[0].Seq != 3 {
		t.Fatalf("got %+v", resp.Messages)
	}
	switch {
	case got.Method != http.MethodGet:
		t.Errorf("method %s", got.Method)
	case got.URL.Path != clusterv1.BasePath+"/leases/01J8X4K2ZQ7YB3M9F0R5W6T8CD/messages":
		t.Errorf("path %s", got.URL.Path)
	case got.URL.Query().Get(clusterv1.QueryEpoch) != "4":
		t.Errorf("epoch %q", got.URL.Query().Get(clusterv1.QueryEpoch))
	case got.URL.Query().Get(runv1.QueryAfter) != "2":
		t.Errorf("after %q", got.URL.Query().Get(runv1.QueryAfter))
	case got.Header.Get("Authorization") != "Bearer token":
		t.Error("the call is not authenticated")
	case got.ContentLength > 0:
		t.Error("a GET carried a body")
	}
	if strings.Contains(logged.String(), "private words") {
		t.Fatalf("a message was logged: %s", logged.String())
	}
}

func TestAMessagesReadUnderAStaleEpochComesBackAsAbandon(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(clusterv1.Problem{
			Title: "stale", Code: clusterv1.CodeEpochMismatch, Action: clusterv1.ActionAbandon,
		})
	})
	_, err := client.LeaseMessages(context.Background(), "01J8X4K2ZQ7YB3M9F0R5W6T8CD", 1, 0)
	if ActionOf(err) != clusterv1.ActionAbandon {
		t.Fatalf("want abandon, got %v", err)
	}
}

func TestATurnIsForwardedWithItsEnvelopeAndItsReplyIsNotLogged(t *testing.T) {
	var got clusterv1.TurnIngestRequest
	client, logged := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != clusterv1.BasePath+"/ingest/turns" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"runID":"01J8X4K2ZQ7YB3M9F0R5W6T8CD","duplicate":true}`))
	})
	resp, err := client.IngestTurn(context.Background(), clusterv1.TurnIngestRequest{
		RunID: "01J8X4K2ZQ7YB3M9F0R5W6T8CD", Epoch: 2, Attempt: 1,
		Turn: runv1.TurnReport{RunID: "01J8X4K2ZQ7YB3M9F0R5W6T8CD", Attempt: 1, Turn: 2, ConsumedSeq: 1,
			Reply: runv1.TurnReply{Text: "an answer meant for one person", State: runv1.TurnNeedsInput}},
	})
	if err != nil {
		t.Fatalf("ingest turn: %v", err)
	}
	if !resp.Duplicate {
		t.Fatal("the duplicate flag was lost")
	}
	if got.ClusterID != "01J8X4K2ZQ7YB3M9F0R5W6T8CD" || got.Epoch != 2 || got.Turn.Turn != 2 {
		t.Fatalf("the envelope arrived as %+v", got)
	}
	if strings.Contains(logged.String(), "meant for one person") {
		t.Fatalf("a reply was logged: %s", logged.String())
	}
}
