package entrypoint

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// claude-code says how much of a subscription is used only in its event
// stream, never in the single result object. So with a subscription key it is
// run with stream-json, and claudeStream sits between it and everything that
// reads its output. Any other key has no such windows and keeps
// `--output-format json`.
//
// What goes on is what `--output-format json` prints: the result object, and
// plain text such as a warning. The other events are the whole conversation,
// every file the agent read included. They are dropped here, so they reach
// neither the log nor the parser.
//
// So is every line that opens an object and is not a complete result. A CLI
// killed in the middle of an event leaves a piece of one, which does not parse,
// and with no result after it the parser takes what it was given for the
// answer: passed on, a piece of the conversation would become the run's result.

// maxClaudeLine bounds the part of a line that is held back to be looked at.
// Longer than any event the CLI prints; past it an object is dropped and plain
// text is passed on as it comes.
const maxClaudeLine = 64 << 20

// claudeStream filters the CLI's stdout and remembers the last limits seen.
type claudeStream struct {
	mu     sync.Mutex
	out    io.Writer
	clock  func() time.Time
	max    int // maxClaudeLine, less in a test
	line   []byte
	long   io.Writer // where the rest of an oversized line goes
	limits []runv1.RateLimit
}

func newClaudeStream(out io.Writer, clock func() time.Time) *claudeStream {
	return &claudeStream{out: out, clock: clock, max: maxClaudeLine}
}

func (s *claudeStream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for rest := p; len(rest) > 0; {
		chunk, ended := rest, false
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			chunk, ended = rest[:i+1], true
		}
		rest = rest[len(chunk):]
		if s.long != nil {
			_, _ = s.long.Write(chunk)
			if ended {
				s.long = nil
			}
			continue
		}
		s.line = append(s.line, chunk...)
		switch {
		case ended:
			s.take()
		case len(s.line) > s.max:
			s.long = io.Discard
			if !opensObject(s.line) {
				s.long = s.out
				_, _ = s.out.Write(s.line)
			}
			s.line = nil
		}
	}
	return len(p), nil
}

// Flush passes on a last line that did not end.
func (s *claudeStream) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.line) > 0 {
		s.take()
	}
}

// Limits is the last reading of each window, by name.
func (s *claudeStream) Limits() []runv1.RateLimit {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.limits
}

func (s *claudeStream) take() {
	var event struct {
		Type string           `json:"type"`
		Info *claudeRateLimit `json:"rate_limit_info"`
	}
	switch {
	case !opensObject(s.line):
		// A warning, a stack trace.
		_, _ = s.out.Write(s.line)
	case json.Unmarshal(s.line, &event) != nil:
		// A piece of an event.
	case event.Type == "result":
		_, _ = s.out.Write(s.line)
	case event.Type == "rate_limit_event" && event.Info != nil:
		if limits := event.Info.limits(s.clock().Unix()); len(limits) > 0 {
			s.limits = limits
		}
	}
	s.line = s.line[:0]
}

func opensObject(line []byte) bool { return bytes.HasPrefix(bytes.TrimSpace(line), []byte("{")) }

// claudeRateLimit is what the CLI prints about a subscription. An API key has
// no such windows and gets no event.
type claudeRateLimit struct {
	Windows map[string]claudeWindow `json:"unifiedWindows"`
	// Builds before unifiedWindows name one window, and its utilization only
	// when it is close to the limit.
	Type string `json:"rateLimitType"`
	claudeWindow
}

type claudeWindow struct {
	// Utilization is a share: 0.42 is 42 percent.
	Utilization *float64 `json:"utilization"`
	ResetsAt    float64  `json:"resetsAt"`
}

func (c claudeRateLimit) limits(seen int64) []runv1.RateLimit {
	windows := c.Windows
	if len(windows) == 0 {
		windows = map[string]claudeWindow{c.Type: c.claudeWindow}
	}
	var out []runv1.RateLimit
	for _, name := range slices.Sorted(maps.Keys(windows)) {
		w := windows[name]
		if w.Utilization == nil || len(out) == runv1.MaxRateLimits {
			continue
		}
		// Rounded up, so that what is said to be left is never more than is.
		used := math.Ceil(*w.Utilization*100 - 1e-9)
		l := runv1.RateLimit{Window: strings.ToLower(name),
			UsedPercent: int32(min(max(used, 0), runv1.MaxRateLimitPercent)), ObservedAt: seen}
		if w.ResetsAt > 0 && w.ResetsAt < 1<<33 {
			l.ResetsAt = int64(w.ResetsAt)
		}
		if l.Valid() {
			out = append(out, l)
		}
	}
	return out
}
