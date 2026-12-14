package packagestore

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func publishAs(t *testing.T, policy Policy) Entry {
	t.Helper()
	source := t.TempDir()
	for name, content := range map[string]string{"a.txt": strings.Repeat("alpha ", 500), "sub/b.txt": "beta"} {
		path := filepath.Join(source, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	store := Local{Root: t.TempDir()}
	published, err := store.Publish(context.Background(), Publication{
		Package: "acme/lib", Repository: "https://example.test/acme/lib", Commit: strings.Repeat("c", 40),
		RunID: "run", Source: source, Storage: policy,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Read it back as another user of the store would.
	entry, err := store.Entry(context.Background(), "acme/lib", published.Name)
	if err != nil {
		t.Fatal(err)
	}
	return entry
}

func noWait(context.Context) (func(), error) { return func() {}, nil }

func zipContents(t *testing.T, data []byte) map[string]string {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	result := map[string]string{}
	for _, file := range reader.File {
		content, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(content)
		content.Close()
		if err != nil {
			t.Fatal(err)
		}
		result[file.Name] = string(data)
	}
	return result
}

func TestEveryMethodKeepsTheSameContents(t *testing.T) {
	ctx := context.Background()
	loose := publishAs(t, Policy{})
	for _, policy := range []Policy{{Method: MethodNone}, {Method: MethodZip, Level: 9}, {Method: MethodTarZstd, Level: 3}} {
		t.Run(policy.Method, func(t *testing.T) {
			entry := publishAs(t, policy)
			if entry.Digest != loose.Digest || entry.Name != loose.Name {
				t.Fatalf("storage changed the identity: %s %s", entry.Name, entry.Digest)
			}
			if _, err := os.Stat(entry.Dir); (err == nil) != (policy.Method == MethodNone) {
				t.Fatalf("loose files present = %v", err == nil)
			}
			destination := filepath.Join(t.TempDir(), "inbox")
			if err := entry.Extract(ctx, destination); err != nil {
				t.Fatal(err)
			}
			if digest, _, err := Digest(destination); err != nil || digest != entry.Digest {
				t.Fatalf("extracted digest = %s, %v", digest, err)
			}
			var one string
			if err := entry.ReadFile(ctx, "sub/b.txt", func(_ File, content io.Reader) error {
				data, err := io.ReadAll(content)
				one = string(data)
				return err
			}); err != nil || one != "beta" {
				t.Fatalf("one file = %q, %v", one, err)
			}
			var zipped bytes.Buffer
			if err := entry.WriteZip(ctx, &zipped); err != nil {
				t.Fatal(err)
			}
			if got := zipContents(t, zipped.Bytes()); len(got) != 2 || got["sub/b.txt"] != "beta" {
				t.Fatalf("zip holds %d files", len(got))
			}
		})
	}
}

func TestBundleFollowsTheDownloadMode(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct{ method, mode, stored, extension string }{
		{MethodNone, DownloadRaw, "", ".zip"},
		{MethodNone, DownloadZip, "", ".zip"},
		{MethodNone, DownloadZipCached, cachedZip, ".zip"},
		{MethodZip, DownloadRaw, "archive.zip", ".zip"},
		{MethodZip, DownloadZipCached, "archive.zip", ".zip"},
		{MethodTarZstd, DownloadRaw, "archive.tar.zst", ".tar.zst"},
		{MethodTarZstd, DownloadZip, "", ".zip"},
		{MethodTarZstd, DownloadZipCached, cachedZip, ".zip"},
	} {
		entry := publishAs(t, Policy{Method: test.method})
		location, extension, err := entry.Bundle(ctx, test.mode, noWait)
		if err != nil {
			t.Fatal(err)
		}
		stored := ""
		if location != "" {
			stored = filepath.Base(location)
		}
		if stored != test.stored || extension != test.extension {
			t.Errorf("%s as %s = %q %q, want %q %q", test.method, test.mode, stored, extension, test.stored, test.extension)
		}
	}
}

func TestCachedZipIsMadeOnce(t *testing.T) {
	ctx := context.Background()
	entry := publishAs(t, Policy{Method: MethodTarZstd})
	location, _, err := entry.Bundle(ctx, DownloadZipCached, noWait)
	if err != nil {
		t.Fatal(err)
	}
	// Were it made again, this mark would be lost.
	if err := os.WriteFile(location, []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}
	again, _, err := entry.Bundle(ctx, DownloadZipCached, noWait)
	if data, readErr := os.ReadFile(again); err != nil || readErr != nil || string(data) != "kept" {
		t.Fatalf("second download = %q, %v, %v", data, err, readErr)
	}
}

func TestExtractRejectsAlteredContents(t *testing.T) {
	entry := publishAs(t, Policy{})
	if err := os.WriteFile(filepath.Join(entry.Dir, "sub", "b.txt"), []byte("BETA"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := entry.Extract(context.Background(), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "does not match its digest") {
		t.Fatalf("Extract = %v", err)
	}
}

func TestPolicySettings(t *testing.T) {
	settings := Settings{
		Default: Policy{Method: MethodZip, Level: 6},
		Overrides: []Override{
			{Match: "acme/*", Policy: Policy{Method: MethodTarZstd}},
			{Match: "other/lib", Policy: Policy{Download: DownloadZipCached}},
		},
	}
	if err := settings.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]Policy{
		"acme/lib":   {Method: MethodTarZstd, Download: DownloadRaw},
		"other/lib":  {Method: MethodZip, Level: 6, Download: DownloadZipCached},
		"other/tool": {Method: MethodZip, Level: 6, Download: DownloadRaw},
	} {
		if got := settings.For(name); got != want {
			t.Errorf("For(%q) = %+v, want %+v", name, got, want)
		}
	}
	if got := (Settings{}).For("acme/lib"); got != (Policy{Method: MethodNone, Download: DownloadRaw}) {
		t.Errorf("unconfigured policy = %+v", got)
	}
	for want, invalid := range map[string]Settings{
		"method":         {Default: Policy{Method: "rar"}},
		"does not apply": {Default: Policy{Level: 3}},
		"from 1 to 9":    {Default: Policy{Method: MethodZip, Level: 12}},
		"download":       {Overrides: []Override{{Match: "a/*", Policy: Policy{Download: "tar"}}}},
		"match":          {Overrides: []Override{{Match: "a/["}}},
	} {
		if err := invalid.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Validate(%+v) = %v, want %q", invalid, err, want)
		}
	}
}
