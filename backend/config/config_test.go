package config

import (
	"strings"
	"testing"
	"time"
)

// A retention is a decision to delete data, so the value somebody wrote is
// either applied as they meant it or refused at startup — never read as
// "unset", which keeps everything for ever.
func TestARetentionIsAppliedAsWrittenOrRefused(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want time.Duration
		bad  bool
	}{
		{raw: "", want: 0},
		{raw: "0", want: 0},
		{raw: "2160h", want: 90 * 24 * time.Hour},
		{raw: "90d", want: 90 * 24 * time.Hour},
		{raw: " 30d ", want: 30 * 24 * time.Hour},
		{raw: "0d", want: 0},
		{raw: "90 days", bad: true},
		{raw: "1.5d", bad: true},
		{raw: "-1d", bad: true},
		{raw: "-5h", bad: true},
		{raw: "forever", bad: true},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			t.Setenv("HALIPHRON_TEST_RETENTION", tc.raw)
			got, err := retentionEnv("HALIPHRON_TEST_RETENTION")
			switch {
			case tc.bad && err == nil:
				t.Fatalf("%q was accepted as %s", tc.raw, got)
			case tc.bad && !strings.Contains(err.Error(), "HALIPHRON_TEST_RETENTION"):
				t.Fatalf("the error does not name the variable: %v", err)
			case !tc.bad && err != nil:
				t.Fatalf("%q was refused: %v", tc.raw, err)
			case !tc.bad && got != tc.want:
				t.Fatalf("%q read as %s, want %s", tc.raw, got, tc.want)
			}
		})
	}
}
