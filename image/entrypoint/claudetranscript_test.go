package entrypoint

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

var launchedAt = time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)

// answer is one block of a model answer, as claude-code 2.1.332 records it.
func answer(id string, after time.Duration, in, out int64) string {
	return fmt.Sprintf(`{"parentUuid":"p","isSidechain":false,"type":"assistant","message":{"id":%q,"model":"claude-opus-5-6",`+
		`"content":[{"type":"text","text":"x"}],"usage":{"input_tokens":%d,"cache_creation_input_tokens":20,`+
		`"cache_read_input_tokens":300,"output_tokens":%d}},"timestamp":%q}`, id, in, out, launchedAt.Add(after).Format(time.RFC3339Nano))
}

func costState(usd string) string {
	return `{"type":"cost-state","sessionId":"s","totalCostUSD":` + usd + `,"totalAPIDuration":1654,"modelUsage":{}}`
}

func TestATranscriptSaysWhatALaunchSpent(t *testing.T) {
	const second = time.Second
	subagent := strings.Replace(answer("sub", second, 9000, 9000), `"isSidechain":false`, `"isSidechain":true`, 1)
	for _, tc := range []struct {
		name  string
		lines []string
		want  *runv1.Usage
	}{
		{"an answer is counted once, however many blocks it has",
			[]string{`{"type":"user","message":{"role":"user","content":"\"assistant\""}}`,
				answer("a", second, 1000, 3), answer("a", second, 1000, 500), answer("b", 2*second, 2000, 40), costState("0.042")},
			&runv1.Usage{NumTurns: 2, InputTokens: 3000, OutputTokens: 540, CacheReadTokens: 600, CacheWriteTokens: 40, TotalCostUSD: "0.042000"}},
		{"an earlier launch's answers are not this one's, and the last total stands",
			[]string{answer("a", -time.Minute, 1000, 500), costState("0.5"), answer("b", second, 10, 5), costState("0.75")},
			&runv1.Usage{NumTurns: 1, InputTokens: 10, OutputTokens: 5, CacheReadTokens: 300, CacheWriteTokens: 20, TotalCostUSD: "0.750000"}},
		{"a subagent's tokens are not counted, as in the result",
			[]string{subagent, answer("a", second, 1, 2), costState("3")},
			&runv1.Usage{NumTurns: 1, InputTokens: 1, OutputTokens: 2, CacheReadTokens: 300, CacheWriteTokens: 20, TotalCostUSD: "3.000000"}},
		{"killed outright: tokens and no cost, and the torn last line is ignored",
			[]string{answer("a", second, 1, 2), answer("b", second, 5, 5)[:120]},
			&runv1.Usage{NumTurns: 1, InputTokens: 1, OutputTokens: 2, CacheReadTokens: 300, CacheWriteTokens: 20}},
		{"numbers no CLI would write are not reported",
			[]string{answer("a", second, -1, 2), answer("b", second, 1<<60, 2), costState("-1"), costState("1e300")}, nil},
		{"nothing was spent", []string{`{"type":"user"}`, "not json"}, nil},
	} {
		got := claudeTranscriptUsage(strings.NewReader(strings.Join(tc.lines, "\n")), launchedAt)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", tc.name, got, tc.want)
		}
	}
}

func TestAnOversizedTranscriptLineIsSkippedAndTheNextOneIsRead(t *testing.T) {
	long := `{"type":"assistant","x":"` + strings.Repeat("y", maxTranscriptLine) + `"}`
	got := claudeTranscriptUsage(strings.NewReader(long+"\n"+costState("1")+"\n"), launchedAt)
	if got == nil || got.TotalCostUSD != "1.000000" || got.NumTurns != 0 {
		t.Errorf("usage %+v", got)
	}
}

// The agent can put anything where the transcript is. None of it may hold the
// entrypoint up or be read from somewhere else.
func TestOnlyARegularFileIsReadAsATranscript(t *testing.T) {
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(elsewhere, []byte(costState("7")), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, put := range map[string]func(path string) error{
		"a named pipe": func(p string) error { return syscall.Mkfifo(p, 0o600) },
		"a link":       func(p string) error { return os.Symlink(elsewhere, p) },
		"a directory":  func(p string) error { return os.Mkdir(p, 0o700) },
		"nothing":      func(string) error { return nil },
	} {
		r := &Run{layout: Layout{Home: t.TempDir()}, claudeSession: newClaudeSession()}
		dir := filepath.Join(r.layout.Home, ".claude", "projects", "-workspace")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := put(filepath.Join(dir, r.claudeSession+".jsonl")); err != nil {
			t.Fatal(err)
		}
		done := make(chan *runv1.Usage, 1)
		go func() {
			u, _ := claudeCode{}.RecoverUsage(r, launchedAt)
			done <- u
		}()
		select {
		case u := <-done:
			if u != nil {
				t.Errorf("%s: usage %+v", name, u)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the read did not end", name)
		}
	}
}

func TestASessionIDIsARandomUUID(t *testing.T) {
	a, b := newClaudeSession(), newClaudeSession()
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(a) || a == b {
		t.Errorf("ids %s and %s", a, b)
	}
}
