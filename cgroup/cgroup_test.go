// Package cgroup tests pure resource-limit parsing without touching the host's
// cgroup filesystem.
package cgroup

import "testing"

func TestParseMemoryBytes(t *testing.T) {
	tests := []struct {
		value string
		want  int64
		fail  bool
	}{
		{value: "128m", want: 128 << 20},
		{value: "256MiB", want: 256 << 20},
		{value: "2g", want: 2 << 30},
		{value: "4096", want: 4096},
		{value: "1b", want: 1},
		{value: "0", fail: true},
		{value: "-1m", fail: true},
		{value: "10mbps", fail: true},
		{value: "", fail: true},
	}
	for _, test := range tests {
		t.Run(test.value, func(t *testing.T) {
			got, err := ParseMemoryBytes(test.value)
			if test.fail {
				if err == nil {
					t.Fatalf("ParseMemoryBytes(%q) succeeded: %d", test.value, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseMemoryBytes(%q): %v", test.value, err)
			}
			if got != test.want {
				t.Fatalf("ParseMemoryBytes(%q) = %d, want %d", test.value, got, test.want)
			}
		})
	}
}

func TestParseCPUMax(t *testing.T) {
	tests := []struct {
		value string
		want  string
		fail  bool
	}{
		{value: "0.5", want: "50000 100000"},
		{value: "2", want: "200000 100000"},
		{value: "50000 100000", want: "50000 100000"},
		{value: "max 100000", want: "max 100000"},
		{value: "0", fail: true},
		{value: "50000 0", fail: true},
		{value: "fast", fail: true},
		{value: "1 2 3", fail: true},
	}
	for _, test := range tests {
		t.Run(test.value, func(t *testing.T) {
			got, err := ParseCPUMax(test.value)
			if test.fail {
				if err == nil {
					t.Fatalf("ParseCPUMax(%q) succeeded: %q", test.value, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseCPUMax(%q): %v", test.value, err)
			}
			if got != test.want {
				t.Fatalf("ParseCPUMax(%q) = %q, want %q", test.value, got, test.want)
			}
		})
	}
}
