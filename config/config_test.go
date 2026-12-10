// Package config tests container-spec parsing and validation without requiring
// root privileges or Linux namespace capabilities.
package config

import (
	"strings"
	"testing"
)

func TestValidateID(t *testing.T) {
	tests := []struct {
		name  string
		valid bool
	}{
		{name: "demo_1", valid: true},
		{name: "0", valid: true},
		{name: "has space", valid: false},
		{name: "../escape", valid: false},
		{name: "", valid: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateID(test.name)
			if test.valid && err != nil {
				t.Fatalf("ValidateID(%q): unexpected error: %v", test.name, err)
			}
			if !test.valid && err == nil {
				t.Fatalf("ValidateID(%q): expected an error", test.name)
			}
		})
	}
}

func TestDecodeSpec(t *testing.T) {
	input := `{
		"id":"demo",
		"rootfs":"/tmp/rootfs",
		"cmd":["/bin/sh","-c","echo hello"],
		"hostname":"demo-host",
		"env":["PATH=/usr/bin:/bin"],
		"namespaces":["pid","mount","uts","ipc","network"],
		"resources":{"memory_max":"256MiB","cpu_max":"50000 100000","pids_max":100}
	}`
	spec, err := Decode(strings.NewReader(input))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if spec.ID != "demo" || spec.RootFS != "/tmp/rootfs" || len(spec.Cmd) != 3 {
		t.Fatalf("unexpected decoded spec: %#v", spec)
	}
	if len(spec.Namespaces) != 5 || spec.Resources.PidsMax != 100 {
		t.Fatalf("unexpected spec fields: %#v", spec)
	}
}

func TestDecodeRejectsUnknownAndTrailingFields(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{name: "unknown", input: `{"id":"demo","rootfs":"/tmp","extra":true}`},
		{name: "trailing", input: `{"id":"demo","rootfs":"/tmp"} {}`},
		{name: "invalid namespace", input: `{"id":"demo","rootfs":"/tmp","namespaces":["user"]}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := Decode(strings.NewReader(test.input)); err == nil {
				t.Fatalf("Decode(%s): expected an error", test.input)
			}
		})
	}
}

func TestNormalizeDistinguishesMissingAndEmptyNamespaces(t *testing.T) {
	missing := Normalize(Spec{})
	if len(missing.Namespaces) != len(DefaultNamespaces()) {
		t.Fatalf("missing namespaces should use defaults: %#v", missing.Namespaces)
	}
	empty := Normalize(Spec{Namespaces: []string{}})
	if empty.Namespaces == nil || len(empty.Namespaces) != 0 {
		t.Fatalf("explicit empty namespace list should remain empty: %#v", empty.Namespaces)
	}
}
