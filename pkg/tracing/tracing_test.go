package tracing

import "testing"

func TestParseSampleRatio(t *testing.T) {
	tests := []struct {
		in   string
		want float64
	}{
		{"", 1.0},
		{"0.1", 0.1},
		{"0.05", 0.05},
		{"0", 0.0},
		{"1", 1.0},
		{"-0.5", 0.0},
		{"2.5", 1.0},
		{"invalid", 1.0},
	}
	for _, tc := range tests {
		if got := parseSampleRatio(tc.in); got != tc.want {
			t.Errorf("parseSampleRatio(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
