// Package main tests command-line flag interspersing without invoking any
// privileged runtime operations.
package main

import (
	"flag"
	"reflect"
	"testing"
)

func TestInterspersedFlags(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "create ID before flags",
			args: []string{"demo", "--rootfs", "/tmp/root", "--dry-run"},
			want: []string{"--rootfs", "/tmp/root", "--dry-run", "demo"},
		},
		{
			name: "flag value can begin with dash",
			args: []string{"demo", "--cmd", "/bin/sh", "--arg", "-c", "--", "echo hi"},
			want: []string{"--cmd", "/bin/sh", "--arg", "-c", "demo", "echo hi"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			fs.String("rootfs", "", "")
			fs.Bool("dry-run", false, "")
			fs.String("cmd", "", "")
			var args stringList
			fs.Var(&args, "arg", "")
			got := interspersed(fs, test.args)
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("interspersed(%q) = %q, want %q", test.args, got, test.want)
			}
		})
	}
}
