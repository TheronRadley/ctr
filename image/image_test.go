// Package image tests build-file parsing and archive extraction guards without
// requiring root privileges or an overlayfs mount.
package image

import (
	"archive/tar"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseBuildFile(t *testing.T) {
	tests := []struct {
		name      string
		content   string
		wantBase  string
		wantCount int
		wantErr   bool
	}{
		{name: "copy-run", content: "COPY hello.txt /hello.txt\nRUN chmod 644 /hello.txt\n", wantCount: 2},
		{name: "from-and-copy", content: "FROM base-image\nCOPY app /usr/local/bin/app\n", wantBase: "base-image", wantCount: 1},
		{name: "unsupported", content: "ADD file /file\n", wantErr: true},
		{name: "from-too-late", content: "COPY a /a\nFROM base\n", wantErr: true},
		{name: "malformed-copy", content: "COPY only-one-argument\n", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			base, instructions, err := parseBuildFile(test.content)
			if test.wantErr {
				if err == nil {
					t.Fatal("expected parser error")
				}
				return
			}
			if err != nil {
				t.Fatalf("parseBuildFile: %v", err)
			}
			if base != test.wantBase || len(instructions) != test.wantCount {
				t.Fatalf("got base=%q instructions=%d, want base=%q instructions=%d", base, len(instructions), test.wantBase, test.wantCount)
			}
		})
	}
}

func TestSafeArchivePath(t *testing.T) {
	tests := []struct {
		label string
		input string
		want  string
		fail  bool
	}{
		{label: "plain", input: "usr/bin/sh", want: "usr/bin/sh"},
		{label: "dot prefix", input: "./etc/hosts", want: "etc/hosts"},
		{label: "absolute is rooted in layer", input: "/etc/passwd", want: "etc/passwd"},
		{label: "parent traversal", input: "../outside", fail: true},
		{label: "nested traversal", input: "usr/../../outside", fail: true},
	}
	for _, test := range tests {
		t.Run(test.label, func(t *testing.T) {
			got, err := safeArchivePath(test.input)
			if test.fail {
				if err == nil {
					t.Fatalf("safeArchivePath(%q) = %q, expected error", test.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("safeArchivePath(%q): %v", test.input, err)
			}
			if got != test.want {
				t.Fatalf("safeArchivePath(%q) = %q, want %q", test.input, got, test.want)
			}
		})
	}
}

func TestExtractTarAndRejectTraversal(t *testing.T) {
	t.Run("valid layer", func(t *testing.T) {
		base := t.TempDir()
		archive := filepath.Join(base, "layer.tar")
		writeTestTar(t, archive, []tarEntry{{name: "etc/hello", body: "hello"}})
		destination := filepath.Join(base, "rootfs")
		if err := ExtractTar(context.Background(), archive, destination); err != nil {
			t.Fatalf("ExtractTar: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(destination, "etc", "hello"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "hello" {
			t.Fatalf("file contents = %q, want hello", got)
		}
	})

	t.Run("traversal", func(t *testing.T) {
		base := t.TempDir()
		archive := filepath.Join(base, "layer.tar")
		writeTestTar(t, archive, []tarEntry{{name: "../outside", body: "bad"}})
		destination := filepath.Join(base, "rootfs")
		if err := ExtractTar(context.Background(), archive, destination); err == nil {
			t.Fatal("ExtractTar unexpectedly accepted path traversal")
		}
		if _, err := os.Stat(filepath.Join(base, "outside")); !os.IsNotExist(err) {
			t.Fatalf("outside file should not exist, stat error: %v", err)
		}
	})

	t.Run("symlink parent", func(t *testing.T) {
		base := t.TempDir()
		archive := filepath.Join(base, "layer.tar")
		writeTestTar(t, archive, []tarEntry{
			{name: "link", link: "/tmp", kind: tar.TypeSymlink},
			{name: "link/escape", body: "bad"},
		})
		destination := filepath.Join(base, "rootfs")
		if err := ExtractTar(context.Background(), archive, destination); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink-parent error, got %v", err)
		}
	})
}

type tarEntry struct {
	name string
	body string
	link string
	kind byte
}

func writeTestTar(t *testing.T, path string, entries []tarEntry) {
	t.Helper()
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writer := tar.NewWriter(file)
	for _, entry := range entries {
		kind := entry.kind
		if kind == 0 {
			kind = tar.TypeReg
		}
		header := &tar.Header{Name: entry.name, Typeflag: kind, Mode: 0644, Size: int64(len(entry.body)), Linkname: entry.link}
		if kind == tar.TypeSymlink {
			header.Size = 0
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if entry.body != "" {
			if _, err := writer.Write([]byte(entry.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}
