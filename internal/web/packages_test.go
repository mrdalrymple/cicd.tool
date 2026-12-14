package web

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"app/internal/packagestore"
)

func publishedStore(t *testing.T) (packagestore.Local, packagestore.Entry) {
	t.Helper()
	store := packagestore.Local{Root: t.TempDir()}
	source := t.TempDir()
	if err := os.MkdirAll(filepath.Join(source, "linux"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "linux", "lib.a"), []byte("library"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	entry, err := store.Publish(ctx, packagestore.Publication{
		Package: "acme/lib", Repository: "https://github.com/acme/lib", Commit: strings.Repeat("c", 40),
		RunID: "run-1", Source: source,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetLabel(ctx, "acme/lib", "1.0", entry.Name); err != nil {
		t.Fatal(err)
	}
	return store, entry
}

func TestPackagePagesReadTheStore(t *testing.T) {
	store, entry := publishedStore(t)
	handler := Handler{Store: testStore{}, Packages: store}
	get := func(path string, into any) int {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if into != nil && response.Code == http.StatusOK {
			if err := json.Unmarshal(response.Body.Bytes(), into); err != nil {
				t.Fatalf("%s: %v in %s", path, err, response.Body.String())
			}
		}
		return response.Code
	}

	var list struct {
		Packages []packageSummary `json:"packages"`
		Total    int              `json:"total"`
	}
	get("/api/packages", &list)
	if list.Total != 1 || list.Packages[0].Name != "acme/lib" || list.Packages[0].Versions != 1 ||
		len(list.Packages[0].Labels) != 1 {
		t.Fatalf("packages = %+v", list)
	}
	get("/api/packages?q=nothing", &list)
	if list.Total != 0 {
		t.Fatalf("search matched %d packages", list.Total)
	}
	// A page far past the end is empty rather than an error.
	if code := get("/api/packages?page=9223372036854775807", &list); code != http.StatusOK || len(list.Packages) != 0 {
		t.Fatalf("huge page = %d %+v", code, list)
	}

	var pkg struct {
		Versions []packageVersion `json:"versions"`
	}
	for search, want := range map[string]int{"": 1, "1.0": 1, "cccccc": 1, entry.Digest: 1, "2.0": 0} {
		get("/api/packages/acme/lib?q="+search, &pkg)
		if len(pkg.Versions) != want {
			t.Errorf("versions matching %q = %d, want %d", search, len(pkg.Versions), want)
		}
	}

	var version versionDetail
	get("/api/packages/acme/lib/versions/"+entry.Name, &version)
	if version.Digest != entry.Digest || !version.RunExists || len(version.Files) != 1 ||
		len(version.Consumers) != 1 || version.Page.Total != 1 ||
		version.CommitURL != "https://github.com/acme/lib/commit/"+strings.Repeat("c", 40) {
		t.Fatalf("version = %+v", version)
	}

	for _, path := range []string{
		"/api/packages/acme/missing",
		"/api/packages/acme/lib/versions/missing",
		"/api/packages/acme/lib/versions/..",
	} {
		if code := get(path, nil); code != http.StatusNotFound {
			t.Errorf("%s = %d, want not found", path, code)
		}
	}
}

func TestDownloadServesOnlyListedFiles(t *testing.T) {
	store, entry := publishedStore(t)
	handler := Handler{Store: testStore{}, Packages: store}
	base := "/api/packages/acme/lib/versions/" + entry.Name + "/files/"
	get := func(file string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		request.URL.Path = base + file
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	response := get("linux/lib.a")
	if response.Code != http.StatusOK || response.Body.String() != "library" ||
		response.Header().Get("Content-Disposition") != "attachment; filename=lib.a" ||
		response.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("download = %d %q %v", response.Code, response.Body.String(), response.Header())
	}
	for _, file := range []string{"../manifest.json", "linux/../../manifest.json", "missing", ""} {
		if response := get(file); response.Code != http.StatusNotFound {
			t.Errorf("file %q = %d, want not found", file, response.Code)
		}
	}
}

type fixedPolicy string

func (fixedPolicy) ConversionLimit() (int, error) { return 1, nil }

func (p fixedPolicy) PackagePolicy(string) (packagestore.Policy, error) {
	return packagestore.Policy{Download: string(p)}, nil
}

func TestDownloadAllSendsOneArchive(t *testing.T) {
	store, entry := publishedStore(t)
	for _, mode := range []string{"raw", "zip", "zip-cached"} {
		response := httptest.NewRecorder()
		Handler{Store: testStore{}, Packages: store, Policies: fixedPolicy(mode),
			Conversions: &packagestore.Limiter{}}.ServeHTTP(response,
			httptest.NewRequest(http.MethodGet, "/api/packages/acme/lib/versions/"+entry.Name+"/download", nil))
		body := response.Body.Bytes()
		archive, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		if response.Code != http.StatusOK || err != nil || len(archive.File) != 1 || archive.File[0].Name != "linux/lib.a" {
			t.Fatalf("%s download = %d, %v", mode, response.Code, err)
		}
		want := "attachment; filename=acme_lib_" + entry.Name + ".zip"
		if got := response.Header().Get("Content-Disposition"); got != want {
			t.Fatalf("%s disposition = %q", mode, got)
		}
	}
}

// A recorder would not show this: the client must see the transfer fail.
func TestDamagedFileDoesNotDownloadAsComplete(t *testing.T) {
	// Small files sit in the server's buffer; large ones are partly sent.
	for _, size := range []int{7, 1 << 20} {
		store := packagestore.Local{Root: t.TempDir()}
		source := t.TempDir()
		if err := os.WriteFile(filepath.Join(source, "lib.a"), bytes.Repeat([]byte("a"), size), 0o644); err != nil {
			t.Fatal(err)
		}
		entry, err := store.Publish(context.Background(), packagestore.Publication{
			Package: "acme/lib", Repository: "https://github.com/acme/lib",
			Commit: strings.Repeat("c", 40), RunID: "run-1", Source: source,
		})
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(Handler{Store: testStore{}, Packages: store})
		defer server.Close()
		url := server.URL + "/api/packages/acme/lib/versions/" + entry.Name + "/files/lib.a"
		download := func() (int, []byte, error) {
			response, err := http.Get(url)
			if err != nil {
				return 0, nil, err
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			return response.StatusCode, body, err
		}
		if status, body, err := download(); err != nil || status != http.StatusOK || len(body) != size {
			t.Fatalf("intact %d bytes = %d, %d bytes, %v", size, status, len(body), err)
		}
		for _, damaged := range [][]byte{bytes.Repeat([]byte("b"), size), bytes.Repeat([]byte("a"), size+3)} {
			if err := os.WriteFile(filepath.Join(entry.Dir, "lib.a"), damaged, 0o644); err != nil {
				t.Fatal(err)
			}
			if status, body, err := download(); err == nil && status == http.StatusOK {
				t.Errorf("damaged %d bytes downloaded as complete: %d bytes", size, len(body))
			}
		}
	}
}

func TestServerWithoutPackagesSaysWhereTheyAre(t *testing.T) {
	for _, path := range []string{"/packages", "/api/packages"} {
		response := httptest.NewRecorder()
		Handler{Store: testStore{}}.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), "packages component") {
			t.Errorf("%s = %d %q", path, response.Code, response.Body.String())
		}
	}
}
