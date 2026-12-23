package entrypoint

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

const claudeLimitEvent = `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":1798037970,` +
	`"rateLimitType":"five_hour","unifiedWindows":{"five_hour":{"utilization":0.42,"resetsAt":1798037970,"status":"allowed"},` +
	`"seven_day":{"utilization":0.705,"resetsAt":1798330770,"status":"allowed"}}},"uuid":"u","session_id":"s"}`

func filtered(chunk int, text string) (string, []runv1.RateLimit) {
	var out bytes.Buffer
	s := &claudeStream{out: &out}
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
			{Window: "five_hour", UsedPercent: 42, ResetsAt: 1798037970},
			{Window: "seven_day", UsedPercent: 71, ResetsAt: 1798330770},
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
	if !reflect.DeepEqual(limits, []runv1.RateLimit{{Window: "five_hour", UsedPercent: 91, ResetsAt: 1798037970}}) {
		t.Errorf("limits %+v", limits)
	}
}
