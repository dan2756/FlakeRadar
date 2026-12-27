package main

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dan2756/FlakeRadar/internal/runner"
)

func TestFormatPercent(t *testing.T) {
	tests := []struct {
		n, total  int
		threshold float64
		want      string
	}{
		{10, 10, 100, "100.0%"},
		{9, 10, 100, "90.0%"},
		{0, 10, 100, "0.0%"},
		{2, 3, 100, "66.7%"},
		{9999, 10000, 100, "99.99%"},
		{1, 100000, 100, "0.001%"},
		{0, 0, 100, "-"},
		// 2/3 is 66.666...%. One decimal rounds it to 66.7, which would
		// look like it met a threshold of 66.7 when it did not.
		{2, 3, 66.7, "66.67%"},
		{2, 3, 66.67, "66.667%"},
		{2, 3, 66.66, "66.7%"},
		// Six decimals would still print 0.000000% and hide the pass.
		{1, 1000000000, 100, "0.0000001%"},
	}
	for _, tt := range tests {
		if got := formatPercent(tt.n, tt.total, tt.threshold); got != tt.want {
			t.Errorf("formatPercent(%d, %d, %v) = %q, want %q", tt.n, tt.total, tt.threshold, got, tt.want)
		}
	}
}

func TestPassRateAgreesWithVerdict(t *testing.T) {
	var buf bytes.Buffer
	writeReport(&buf, "true", summary{runs: 3, passes: 2, threshold: 66.7})
	out := buf.String()
	if !strings.Contains(out, "pass rate  66.67%\n") || !strings.Contains(out, "FAIL  2/3 runs passed (threshold 66.7%)\n") {
		t.Errorf("pass rate and verdict disagree:\n%s", out)
	}

	buf.Reset()
	writeReport(&buf, "true", summary{runs: 3, passes: 1, threshold: 33.3333333334})
	out = buf.String()
	if !strings.Contains(out, "FAIL  1/3 runs passed (threshold 33.3333333334%)\n") {
		t.Errorf("1/3 should miss a threshold just above 1/3:\n%s", out)
	}
}

func TestFormatDurations(t *testing.T) {
	tests := []struct {
		ref  float64
		ns   []float64
		want []string
	}{
		{1.4e9, []float64{1.2144e9, 30e9}, []string{"1.214s", "30.000s"}},
		{250e6, []float64{123.44e6, 1.5e9}, []string{"123.4ms", "1500.0ms"}},
		{800e3, []float64{812.3e3}, []string{"812.3µs"}},
	}
	for _, tt := range tests {
		got := formatDurations(tt.ref, tt.ns...)
		if !slices.Equal(got, tt.want) {
			t.Errorf("formatDurations(%v, %v) = %q, want %q", tt.ref, tt.ns, got, tt.want)
		}
	}
}

func TestAlignRight(t *testing.T) {
	got := alignRight([]string{"1.2ms", "812.3µs", "12.6%"})
	want := []string{"  1.2ms", "812.3µs", "  12.6%"}
	if !slices.Equal(got, want) {
		t.Errorf("alignRight = %q, want %q", got, want)
	}
}

func TestMeetsThreshold(t *testing.T) {
	tests := []struct {
		passes, runs int
		threshold    float64
		want         bool
	}{
		{10, 10, 100, true},
		{9, 10, 100, false},
		{19, 20, 95, true}, // exactly on the line
		{18, 20, 95, false},
		{1, 3, 33.3, true},
		{1, 3, 33.34, false},
		{2, 3, 66.66, true},
		{0, 10, 0, true},
		{0, 0, 0, false}, // nothing ran, nothing passed
		{9999, 10000, 99.99, true},
		{9998, 10000, 99.99, false},
		{1, 11, 9.090909090909092, true},  // 100/11, product is 1 ulp high
		{5, 15, 33.333333333333336, true}, // 100/3, same rounding
		{1, 3, 33.3333333334, false},      // just above 1/3; 1e-9 slack used to pass
		{2, 3, 66.6666666667, false},
		{1, 6, 16.6666666667, false},
	}
	for _, tt := range tests {
		if got := meetsThreshold(tt.passes, tt.runs, tt.threshold); got != tt.want {
			t.Errorf("meetsThreshold(%d, %d, %v) = %v, want %v", tt.passes, tt.runs, tt.threshold, got, tt.want)
		}
	}
}

func TestVerdict(t *testing.T) {
	tests := []struct {
		passes, runs int
		threshold    float64
		want         string
	}{
		{20, 20, 100, "PASS  20/20 runs passed"},
		{18, 20, 100, "FAIL  18/20 runs passed (threshold 100%)"},
		{18, 20, 80, "PASS  18/20 runs passed (threshold 80%)"},
		{15, 20, 80, "FAIL  15/20 runs passed (threshold 80%)"},
		{199, 200, 99.5, "PASS  199/200 runs passed (threshold 99.5%)"},
	}
	for _, tt := range tests {
		s := summary{runs: tt.runs, passes: tt.passes, threshold: tt.threshold}
		if got := s.verdict(); got != tt.want {
			t.Errorf("verdict for %d/%d at %v%% = %q, want %q", tt.passes, tt.runs, tt.threshold, got, tt.want)
		}
	}
}

func TestSummarizeLeavesTimeoutsOutOfTiming(t *testing.T) {
	results := []runner.Result{
		{Index: 1, Duration: 100 * time.Millisecond},
		{Index: 2, Duration: 300 * time.Millisecond, ExitCode: 1},
		{Index: 3, Duration: 30 * time.Second, ExitCode: -1, TimedOut: true},
	}
	s := summarize(results, 100)
	if s.runs != 3 || s.passes != 1 || len(s.failed) != 2 || s.timedOut != 1 {
		t.Errorf("summary = %+v", s)
	}
	if s.timing.N != 2 || s.timing.Max != float64(300*time.Millisecond) {
		t.Errorf("timing = %+v, want the two runs that finished", s.timing)
	}
}

func TestStatus(t *testing.T) {
	tests := []struct {
		r    runner.Result
		want string
	}{
		{runner.Result{ExitCode: 1}, "exit 1"},
		{runner.Result{ExitCode: 2}, "exit 2"},
		{runner.Result{ExitCode: -1, TimedOut: true}, "timeout"},
		{runner.Result{ExitCode: 139, Signal: "SIGSEGV"}, "killed by SIGSEGV"},
	}
	for _, tt := range tests {
		if got := status(tt.r); got != tt.want {
			t.Errorf("status(%+v) = %q, want %q", tt.r, got, tt.want)
		}
	}
}
