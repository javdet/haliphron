package entrypoint

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

const claudeLimitEvent = `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":1798037970,` +
	`"rateLimitType":"five_hour","unifiedWindows":{"five_hour":{"utilization":0.42,"resetsAt":1798037970,"status":"allowed"},` +
	`"seven_day":{"utilization":0.705,"resetsAt":1798330770,"status":"allowed"}}},"uuid":"u","session_id":"s"}`

// testSeen is when every reading in these tests was seen.
const testSeen = 1798030000

func filtered(chunk int, text string) (string, []runv1.RateLimit) {
	var out bytes.Buffer
	s := newClaudeStream(&out, func() time.Time { return time.Unix(testSeen, 0) })
	for len(text) > 0 {
		n := min(chunk, len(text))
		_, _ = s.Write([]byte(text[:n]))
		text = text[n:]
	}
	s.Flush()
	return out.String(), s.Limits()
}

func TestOnlyTheResultAndPlainLinesOfClaudesStreamArePassedOn(t *testing.T) {
	result := `{"type":"result","subtype":"success","result":"done \"type\":\"assistant\"","num_turns":3}`
	in := strings.Join([]string{
		`{"type":"system","subtype":"init"}`,
		`{"type":"assistant","message":{"content":"thinking"}}`,
		claudeLimitEvent,
		`{"type":"user","message":{"content":"the whole of a file"}}`,
		`warning: something is deprecated`,
		result,
	}, "\n")
	want := "warning: something is deprecated\n" + result
	for _, chunk := range []int{1, 7, 1 << 20} {
		out, limits := filtered(chunk, in)
		if out != want {
			t.Errorf("chunks of %d: passed on %q", chunk, out)
		}
		if !reflect.DeepEqual(limits, []runv1.RateLimit{
			{Window: "five_hour", UsedPercent: 42, ResetsAt: 1798037970, ObservedAt: testSeen},
			{Window: "seven_day", UsedPercent: 71, ResetsAt: 1798330770, ObservedAt: testSeen},
		}) {
			t.Errorf("chunks of %d: limits %+v", chunk, limits)
		}
	}
}

func TestTheLastLimitsWinAndAnEventWithoutNumbersChangesNothing(t *testing.T) {
	later := strings.Replace(claudeLimitEvent, "0.42", "0.43", 1)
	silent := `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","rateLimitType":"five_hour"}}`
	_, limits := filtered(1<<20, claudeLimitEvent+"\n"+later+"\n"+silent+"\n")
	if len(limits) != 2 || limits[0].UsedPercent != 43 {
		t.Errorf("limits %+v", limits)
	}
}

func TestABuildThatNamesOneWindowIsReadToo(t *testing.T) {
	_, limits := filtered(1<<20, `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning",`+
		`"resetsAt":1798037970,"rateLimitType":"five_hour","utilization":0.91}}`)
	if !reflect.DeepEqual(limits, []runv1.RateLimit{{Window: "five_hour", UsedPercent: 91, ResetsAt: 1798037970, ObservedAt: testSeen}}) {
		t.Errorf("limits %+v", limits)
	}
}

// A CLI killed in the middle of a line leaves a piece of an event, and with no
// result after it the parser takes what it is given for the answer.
func TestAPieceOfAnEventIsNeverPassedOn(t *testing.T) {
	event := `{"type":"assistant","message":{"content":"a line of a private file"}}`
	result := `{"type":"result","subtype":"success","result":"half of the ans`
	for _, tc := range []struct{ name, in, want string }{
		{"cut in the middle", "warning: slow\n" + event + "\n" + event[:40], "warning: slow\n"},
		{"cut before the type", `{"ty`, ""},
		{"a result cut short", event + "\n" + result, ""},
		{"cut and followed by text", event[:40] + "\nTerminated\n", "Terminated\n"},
		{"indented", "  " + event[:40], ""},
		{"an object that is no event", `{"level":"debug","file":"private"}` + "\n", ""},
	} {
		for _, chunk := range []int{1, 1 << 20} {
			if out, _ := filtered(chunk, tc.in); out != tc.want {
				t.Errorf("%s, chunks of %d: passed on %q", tc.name, chunk, out)
			}
		}
	}
	out, _ := filtered(1<<20, "warning: slow\n"+event[:40])
	if got := (claudeCode{}).Parse([]byte(out)); strings.Contains(got.Text, "private") || strings.Contains(got.Text, "{") {
		t.Errorf("the run's result is %q", got.Text)
	}
}

func TestAnOversizedLineIsDroppedWhenItIsAnEventAndKeptWhenItIsText(t *testing.T) {
	long := strings.Repeat("x", 100)
	result := `{"type":"result","result":"done"}`
	for _, chunk := range []int{1, 7, 1 << 20} {
		var out bytes.Buffer
		s := newClaudeStream(&out, time.Now)
		s.max = 50
		text := `{"type":"user","message":"` + long + "\"}\n" + long + "\n" + result
		for len(text) > 0 {
			n := min(chunk, len(text))
			_, _ = s.Write([]byte(text[:n]))
			text = text[n:]
		}
		s.Flush()
		if want := long + "\n" + result; out.String() != want {
			t.Errorf("chunks of %d: passed on %q", chunk, out.String())
		}
	}
}
