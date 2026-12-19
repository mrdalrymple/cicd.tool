package execution

import (
	"archive/tar"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func archiveOf(t *testing.T, entries ...tar.Header) *bytes.Buffer {
	t.Helper()
	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	for _, header := range entries {
		content := ""
		if header.Typeflag == tar.TypeReg {
			content = "data"
			header.Size = int64(len(content))
		}
		if err := writer.WriteHeader(&header); err != nil {
			t.Fatal(err)
		}
		if content != "" {
			if _, err := writer.Write([]byte(content)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return &buffer
}

func TestArchiveAndExtractRoundTripAFileTree(t *testing.T) {
	source := t.TempDir()
	if err := os.MkdirAll(filepath.Join(source, "sub", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"a.txt": "alpha", filepath.Join("sub", "deep", "b.txt"): "beta"} {
		if err := os.WriteFile(filepath.Join(source, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var stream bytes.Buffer
	if err := archiveDirectory(&stream, source, false); err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(bytes.NewReader(stream.Bytes()))
	for {
		header, err := reader.Next()
		if err != nil {
			break
		}
		if header.Uid != 0 || header.Gid != 0 {
			t.Errorf("%s is owned by %d:%d; a stage running as root needs root ownership", header.Name, header.Uid, header.Gid)
		}
	}
	dest := t.TempDir()
	if err := extractArchive(&stream, dest); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"a.txt": "alpha", filepath.Join("sub", "deep", "b.txt"): "beta"} {
		got, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
}

func TestArchiveMarksFilesExecutableForAWindowsHost(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "build.sh"), []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stream bytes.Buffer
	if err := archiveDirectory(&stream, source, true); err != nil {
		t.Fatal(err)
	}
	header, err := tar.NewReader(&stream).Next()
	if err != nil || header.Mode&0o111 == 0 {
		t.Fatalf("header = %+v, %v; a file copied from a Windows host must be executable like a bind-mounted one", header, err)
	}
}

// What comes back from a pod was written by stage code, so none of these may
// write outside the destination.
func TestExtractRefusesEntriesThatEscapeTheWorkspace(t *testing.T) {
	for name, entry := range map[string]tar.Header{
		"parent path":      {Name: "../escape.txt", Typeflag: tar.TypeReg, Mode: 0o644},
		"nested parent":    {Name: "a/../../escape.txt", Typeflag: tar.TypeReg, Mode: 0o644},
		"absolute path":    {Name: "/etc/escape.txt", Typeflag: tar.TypeReg, Mode: 0o644},
		"absolute link":    {Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc"},
		"link out of tree": {Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../../etc"},
		"nested link out":  {Name: "a/link", Typeflag: tar.TypeSymlink, Linkname: "../../x"},
	} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			dest := filepath.Join(parent, "workspace")
			if err := os.Mkdir(dest, 0o755); err != nil {
				t.Fatal(err)
			}
			if entry.Typeflag == tar.TypeSymlink && strings.HasPrefix(entry.Name, "a/") {
				if err := os.Mkdir(filepath.Join(dest, "a"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := extractArchive(archiveOf(t, entry), dest); err == nil || !strings.Contains(err.Error(), "outside the workspace") {
				t.Fatalf("err = %v, want a refusal", err)
			}
			if _, err := os.Stat(filepath.Join(parent, "escape.txt")); err == nil {
				t.Fatal("a file was written outside the destination")
			}
		})
	}
}

func TestExtractDoesNotWriteThroughALinkItJustCreated(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks needs a privilege on Windows")
	}
	parent := t.TempDir()
	dest := filepath.Join(parent, "workspace")
	outside := filepath.Join(parent, "outside")
	for _, dir := range []string{dest, outside} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// "sub" is a link to a sibling directory that stays inside dest, then a file is written "through" it.
	if err := os.Mkdir(filepath.Join(dest, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	stream := archiveOf(t,
		tar.Header{Name: "sub", Typeflag: tar.TypeSymlink, Linkname: "real"},
		tar.Header{Name: "sub/file.txt", Typeflag: tar.TypeReg, Mode: 0o644},
	)
	if err := extractArchive(stream, dest); err == nil || !strings.Contains(err.Error(), "links are not followed") {
		t.Fatalf("err = %v, want a refusal to write through a link", err)
	}
}

// Creating a symbolic link needs a privilege on Windows. A refused link must
// fail with the link and the cause named, not be skipped without a word.
func TestExtractNamesALinkThatCannotBeCreated(t *testing.T) {
	original := symlink
	t.Cleanup(func() { symlink = original })
	symlink = func(string, string) error { return errors.New("A required privilege is not held by the client.") }
	dest := t.TempDir()
	stream := archiveOf(t,
		tar.Header{Name: "real/", Typeflag: tar.TypeDir, Mode: 0o755},
		tar.Header{Name: "node_modules/.bin/tool", Typeflag: tar.TypeSymlink, Linkname: "../tool/cli.js"},
	)
	err := extractArchive(stream, dest)
	if err == nil || !strings.Contains(err.Error(), "node_modules/.bin/tool") || !strings.Contains(err.Error(), "privilege") {
		t.Fatalf("err = %v, want the link and the cause named", err)
	}
	if runtime.GOOS == "windows" && !strings.Contains(err.Error(), "Developer Mode") {
		t.Errorf("err = %v, want the Windows remedy", err)
	}
}

func TestExtractCreatesAnInTreeLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks needs a privilege on Windows; see TestExtractNamesALinkThatCannotBeCreated")
	}
	dest := t.TempDir()
	stream := archiveOf(t,
		tar.Header{Name: "real/", Typeflag: tar.TypeDir, Mode: 0o755},
		tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "real"},
	)
	if err := extractArchive(stream, dest); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(filepath.Join(dest, "link")); err != nil || target != "real" {
		t.Errorf("link -> %q, %v", target, err)
	}
}
