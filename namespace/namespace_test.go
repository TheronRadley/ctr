// Package namespace tests namespace-list conversion and Linux clone-flag
// construction, which do not require privileges to evaluate.
package namespace

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestFromNamesAndCloneFlags(t *testing.T) {
	cfg, err := FromNames([]string{"pid", "mount", "uts", "ipc", "network"})
	if err != nil {
		t.Fatalf("FromNames: %v", err)
	}
	want := uintptr(unix.CLONE_NEWPID | unix.CLONE_NEWNS | unix.CLONE_NEWUTS | unix.CLONE_NEWIPC | unix.CLONE_NEWNET)
	if got := cfg.CloneFlags(); got != want {
		t.Fatalf("CloneFlags() = %#x, want %#x", got, want)
	}
	if got := cfg.ChildCloneFlags(); got != want&^uintptr(unix.CLONE_NEWNS) {
		t.Fatalf("ChildCloneFlags() = %#x, want %#x", got, want&^uintptr(unix.CLONE_NEWNS))
	}
}

func TestFromNamesValidation(t *testing.T) {
	tests := []struct {
		name  string
		names []string
		fail  bool
	}{
		{name: "empty", names: []string{}},
		{name: "unknown", names: []string{"user"}, fail: true},
		{name: "duplicate", names: []string{"pid", "pid"}, fail: true},
		{name: "empty name", names: []string{""}, fail: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := FromNames(test.names)
			if test.fail && err == nil {
				t.Fatal("expected an error")
			}
			if !test.fail && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
