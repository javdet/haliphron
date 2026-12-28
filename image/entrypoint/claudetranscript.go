package entrypoint

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// claude-code says what a launch cost in its result object, the last thing it
// prints. One stopped at its timeout prints none, and an hour of work would be
// recorded as free. What it spent is then in its transcript, under
// CLAUDE_CONFIG_DIR: every model answer with its tokens, and a cost-state record
// with the conversation's running cost, written as the CLI exits on SIGTERM.
//
// SIGINT is not a way to get the result instead. The CLI does start to print it,
// but with CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC, which baseEnv sets, it
// usually exits first.
//
// The transcript is a file the agent can write, like everything the CLI prints
// is something it can influence: usage is the pod's own word either way. What
// the file must not do is hang this process, exhaust it, or make a report the
// controller refuses.

// maxTranscriptLine bounds one record. A longer one is skipped: the records read
// here are short, and the long ones are files the agent read.
const maxTranscriptLine = 16 << 20

// maxTranscriptTokens is more than any one answer has, and keeps a sum of them
// far from overflowing.
const maxTranscriptTokens = 1 << 32

// maxTranscriptCost keeps the amount within MoneyUSD's twelve digits.
const maxTranscriptCost = 1e12

// usageRecoverer is a runtime that can tell what a launch spent when its output
// does not say.
type usageRecoverer interface {
	// RecoverUsage reads what was spent since a moment, or returns nil. The
	// second value is Running, as in AgentResult.
	RecoverUsage(r *Run, since time.Time) (*runv1.Usage, runningTotals)
}

// recoverUsage fills in the usage of an agent that ended without reporting any.
func (r *Run) recoverUsage(rt Runtime, since time.Time) {
	if u := r.agent.Usage; u != nil && (u.NumTurns > 0 || u.InputTokens > 0 || u.OutputTokens > 0) {
		return
	}
	recoverer, ok := rt.(usageRecoverer)
	if !ok {
		return
	}
	usage, running := recoverer.RecoverUsage(r, since)
	if usage == nil {
		return
	}
	r.agent.Usage, r.agent.Running = usage, running
	if usage.TotalCostUSD == "" {
		r.logf("the agent was killed before it recorded its cost; its tokens are from its transcript")
		return
	}
	r.logf("the agent printed no result; its usage is from its transcript")
}

func (claudeCode) RecoverUsage(r *Run, since time.Time) (*runv1.Usage, runningTotals) {
	running := runningTotals{Cost: true}
	if r.claudeSession == "" {
		return nil, running
	}
	// One directory per working directory, named after it by a rule of the
	// CLI's own. The session's id is unique without it.
	paths, err := filepath.Glob(filepath.Join(r.layout.Home, ".claude", "projects", "*", r.claudeSession+".jsonl"))
	if err != nil || len(paths) != 1 {
		return nil, running
	}
	// O_NONBLOCK, or opening a named pipe put in its place would wait for ever.
	f, err := os.OpenFile(paths[0], os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, running
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, running
	}
	// Up to the size it has now: a process the agent left behind could go on
	// writing to it.
	return claudeTranscriptUsage(io.LimitReader(f, info.Size()), since), running
}

// claudeTranscriptRecord is the part of a transcript line that is read.
type claudeTranscriptRecord struct {
	Type      string    `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	// Sidechain is a subagent's answer. The result object does not count its
	// tokens or turns either; its cost is in the total.
	Sidechain bool `json:"isSidechain"`
	Message   struct {
		ID    string      `json:"id"`
		Model string      `json:"model"`
		Usage claudeUsage `json:"usage"`
	} `json:"message"`
	// TotalCost is a cost-state's: the whole conversation's, like the result's.
	TotalCost *float64 `json:"totalCostUSD"`
}

// claudeTranscriptUsage is what a transcript says was spent since a moment, or
// nil when it says nothing. The tokens and the turns are the answers since then;
// the cost is the last running total, and is empty when there is none.
func claudeTranscriptUsage(transcript io.Reader, since time.Time) *runv1.Usage {
	// By message id: an answer has a record for each of its blocks, and every
	// one carries the usage of the whole.
	answers := map[string]claudeUsage{}
	var cost *float64
	for line := range transcriptLines(transcript) {
		if !bytes.Contains(line, []byte(`"assistant"`)) && !bytes.Contains(line, []byte(`"cost-state"`)) {
			continue
		}
		var rec claudeTranscriptRecord
		if json.Unmarshal(line, &rec) != nil {
			continue
		}
		switch {
		case rec.Type == "cost-state" && rec.TotalCost != nil && *rec.TotalCost >= 0 && *rec.TotalCost < maxTranscriptCost:
			cost = rec.TotalCost
		case rec.Type == "assistant" && !rec.Sidechain && rec.Message.ID != "" &&
			!rec.Timestamp.Before(since) && rec.Message.Usage.plausible():
			answers[rec.Message.ID] = rec.Message.Usage
		}
	}
	if cost == nil && len(answers) == 0 {
		return nil
	}
	usage := &runv1.Usage{NumTurns: int32(min(len(answers), math.MaxInt32))}
	for _, u := range answers {
		usage.InputTokens += u.InputTokens
		usage.OutputTokens += u.OutputTokens
		usage.CacheReadTokens += u.CacheReadInputTokens
		usage.CacheWriteTokens += u.CacheCreationInputTokens
	}
	if cost != nil {
		usage.TotalCostUSD = runv1.MoneyUSD(strconv.FormatFloat(*cost, 'f', 6, 64))
	}
	return usage
}

func (u claudeUsage) plausible() bool {
	for _, n := range []int64{u.InputTokens, u.OutputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens} {
		if n < 0 || n > maxTranscriptTokens {
			return false
		}
	}
	return true
}

// transcriptLines yields the lines of a transcript, without those longer than
// maxTranscriptLine. A line is valid until the next one.
func transcriptLines(transcript io.Reader) func(yield func([]byte) bool) {
	return func(yield func([]byte) bool) {
		in := bufio.NewReaderSize(transcript, 64<<10)
		var line []byte
		for {
			line = line[:0]
			long := false
			for {
				chunk, err := in.ReadSlice('\n')
				if long = long || len(line)+len(chunk) > maxTranscriptLine; !long {
					line = append(line, chunk...)
				}
				if errors.Is(err, bufio.ErrBufferFull) {
					continue
				}
				if !long && len(line) > 0 && !yield(line) {
					return
				}
				if err != nil {
					return
				}
				break
			}
		}
	}
}

// newClaudeSession is a random UUID, the only form --session-id takes.
func newClaudeSession() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails: it aborts the process instead
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
