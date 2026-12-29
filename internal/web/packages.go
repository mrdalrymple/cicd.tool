package web

import (
	"cmp"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"app/internal/build"
	"app/internal/packagestore"
	"app/internal/pkgref"
)

// Packages reads the package store, which is the source of truth for packages.
type Packages interface {
	Names(context.Context) ([]string, error)
	Summarize(context.Context, string) (packagestore.Summary, error)
	Load(context.Context, string) (packagestore.Package, error)
	Entry(context.Context, string, string) (packagestore.Entry, error)
}

// PackagePolicies says how a package is to be downloaded.
type PackagePolicies interface {
	PackagePolicy(name string) (packagestore.Policy, error)
	// ConversionLimit returns 0 for the default.
	ConversionLimit() (int, error)
}

// pageSize bounds one page of packages, versions, or consuming builds.
const pageSize = 50

// pageInfo places a list within everything that matched.
type pageInfo struct {
	Page     int `json:"page"`
	PageSize int `json:"page_size"`
	Total    int `json:"total"`
}

// pageOf returns the items on a page, counting pages from 1.
func pageOf[T any](items []T, page int) ([]T, pageInfo) {
	info := pageInfo{Page: page, PageSize: pageSize, Total: len(items)}
	start := len(items)
	// Compare pages, not offsets, which a huge page number would overflow.
	if page-1 <= len(items)/pageSize {
		start = min((page-1)*pageSize, len(items))
	}
	return items[start:min(start+pageSize, len(items))], info
}

func requestedPage(query url.Values) int {
	page, err := strconv.Atoi(query.Get("page"))
	if err != nil || page < 1 {
		return 1
	}
	return page
}

type packageSummary struct {
	Name     string   `json:"name"`
	Owner    string   `json:"owner"`
	Labels   []string `json:"labels"`
	Versions int      `json:"versions"`
}

type packageVersion struct {
	Version     string    `json:"version"`
	Digest      string    `json:"digest"`
	Commit      string    `json:"commit"`
	CommitURL   string    `json:"commit_url"`
	PublishedAt time.Time `json:"published_at"`
	Labels      []string  `json:"labels"`
	// Profile is the signing profile the version was made with.
	Profile string `json:"profile"`
}

type versionDetail struct {
	packageVersion
	Name       string `json:"name"`
	Repository string `json:"repository"`
	// Storage is the method the files are stored with.
	Storage string `json:"storage"`
	RunID   string `json:"run_id"`
	// RunExists is false when the producing build's record was deleted.
	RunExists bool                `json:"run_exists"`
	Files     []packagestore.File `json:"files"`
	// PromotedFrom is what a released version was promoted from, and by what.
	PromotedFrom []packageOrigin         `json:"promoted_from,omitempty"`
	Consumers    []build.PackageConsumer `json:"consumers"`
	Page         pageInfo                `json:"consumer_page"`
	LinkError    string                  `json:"link_error,omitempty"`
}

// packageOrigin is where a released version came from.
type packageOrigin struct {
	packagestore.Origin
	// TagState is "deleted" or "moved" when the tag that released the version no
	// longer points at its commit, "unknown" when that cannot be found out, and
	// otherwise empty. TagCommit is where a moved one points.
	TagState  string `json:"tag_state,omitempty"`
	TagCommit string `json:"tag_commit,omitempty"`
}

// packageOrigins compares the tags that released a version with the ones its
// repository has now, as of the last fetch.
func (h Handler) packageOrigins(ctx context.Context, entry packagestore.Entry) []packageOrigin {
	var origins []packageOrigin
	var commits map[string]string
	var err error
	for _, from := range entry.PromotedFrom {
		origin := packageOrigin{Origin: from}
		if from.Tag != "" {
			if commits == nil && err == nil {
				commits, err = h.tagCommits(ctx, entry.Repository)
			}
			commit, exists := commits[from.Tag]
			switch {
			case err != nil:
				origin.TagState = "unknown"
			case !exists:
				origin.TagState = "deleted"
			case commit != entry.Commit:
				origin.TagState, origin.TagCommit = "moved", commit
			}
		}
		origins = append(origins, origin)
	}
	return origins
}

// tagCommits returns the commit of each tag of a registered repository.
func (h Handler) tagCommits(ctx context.Context, repositoryURL string) (map[string]string, error) {
	repositories, err := h.Store.Repositories(ctx)
	if err != nil {
		return nil, err
	}
	for _, repository := range repositories {
		if h.Git == nil || build.NormalizeRepositoryURL(repository.URL) != build.NormalizeRepositoryURL(repositoryURL) {
			continue
		}
		tags, err := h.Git.Tags(ctx, repository.URL)
		if err != nil {
			return nil, err
		}
		commits := make(map[string]string, len(tags))
		for _, tag := range tags {
			commits[tag.Name] = tag.Commit
		}
		return commits, nil
	}
	return nil, errors.New("the repository is not registered")
}

// labelsOf returns the labels pointing at an entry, in order.
func labelsOf(labels []packagestore.Label, entry string) []string {
	result := []string{}
	for _, label := range labels {
		if label.Entry == entry {
			result = append(result, label.Name)
		}
	}
	slices.Sort(result)
	return result
}

func (h Handler) packageVersion(entry packagestore.Entry, labels []packagestore.Label) packageVersion {
	return packageVersion{
		Version: entry.Name, Digest: entry.Digest, Commit: entry.Commit,
		CommitURL:   h.commitURL(entry.Repository, entry.Commit),
		PublishedAt: entry.PublishedAt, Labels: labelsOf(labels, entry.Name), Profile: entry.Profile,
	}
}

// packagesElsewhere answers for a server not running the packages component.
func packagesElsewhere(writer http.ResponseWriter) {
	http.Error(writer, "package pages are served by the packages component, which this server does not run",
		http.StatusNotFound)
}

// packageAPI serves /api/packages and everything below it.
func (h Handler) packageAPI(writer http.ResponseWriter, request *http.Request) {
	if h.Packages == nil {
		packagesElsewhere(writer)
		return
	}
	rest := strings.TrimPrefix(strings.TrimPrefix(request.URL.Path, "/api/packages"), "/")
	query := request.URL.Query()
	if rest == "" {
		h.writeShared(writer, request, func(ctx context.Context) (any, error) {
			return h.listPackages(ctx, query.Get("q"), requestedPage(query))
		})
		return
	}
	// A package name is two segments: namespace/name.
	parts := strings.SplitN(rest, "/", 6)
	if len(parts) < 2 || pkgref.ValidateName(parts[0]+"/"+parts[1]) != nil {
		http.NotFound(writer, request)
		return
	}
	name := parts[0] + "/" + parts[1]
	switch {
	case len(parts) == 2:
		h.writeShared(writer, request, func(ctx context.Context) (any, error) {
			return h.packageDetail(ctx, name, query.Get("q"), requestedPage(query))
		})
	case len(parts) == 4 && parts[2] == "versions":
		h.writeShared(writer, request, func(ctx context.Context) (any, error) {
			return h.versionDetail(ctx, name, parts[3], requestedPage(query))
		})
	case len(parts) == 5 && parts[2] == "versions" && parts[4] == "download":
		h.downloadPackage(writer, request, name, parts[3])
	case len(parts) == 6 && parts[2] == "versions" && parts[4] == "files":
		h.downloadPackageFile(writer, request, name, parts[3], parts[5])
	default:
		http.NotFound(writer, request)
	}
}

// notFound reports a missing package or version as such.
func notFound(err error) error {
	if errors.Is(err, packagestore.ErrNotFound) {
		return httpError{http.StatusNotFound, err.Error()}
	}
	return err
}

func (h Handler) listPackages(ctx context.Context, search string, page int) (any, error) {
	names, err := h.Packages.Names(ctx)
	if err != nil {
		return nil, err
	}
	search = strings.ToLower(strings.TrimSpace(search))
	names = slices.DeleteFunc(names, func(name string) bool { return !strings.Contains(name, search) })
	shown, info := pageOf(names, page)
	result := []packageSummary{}
	for _, name := range shown {
		summary, err := h.Packages.Summarize(ctx, name)
		if err != nil {
			return nil, err
		}
		labels := []string{}
		for _, label := range summary.Labels {
			labels = append(labels, label.Name)
		}
		// Two label sets may use the same name.
		slices.Sort(labels)
		labels = slices.Compact(labels)
		result = append(result, packageSummary{Name: name, Owner: summary.Owner, Labels: labels, Versions: summary.Versions})
	}
	return struct {
		Packages []packageSummary `json:"packages"`
		pageInfo
	}{result, info}, nil
}

// packageDetail lists a package's versions, newest first. The search matches
// a label or the start of a commit or digest.
func (h Handler) packageDetail(ctx context.Context, name, search string, page int) (any, error) {
	pkg, err := h.Packages.Load(ctx, name)
	if err != nil {
		return nil, notFound(err)
	}
	search = strings.ToLower(strings.TrimSpace(search))
	entries := pkg.Entries
	if search != "" {
		entries = slices.DeleteFunc(slices.Clone(entries), func(entry packagestore.Entry) bool {
			return !strings.HasPrefix(entry.Commit, search) &&
				!strings.HasPrefix(entry.Digest, search) &&
				!strings.HasPrefix(entry.Digest, "sha256:"+search) &&
				!slices.ContainsFunc(labelsOf(pkg.Labels, entry.Name), func(label string) bool {
					return strings.Contains(strings.ToLower(label), search)
				})
		})
	}
	shown, info := pageOf(entries, page)
	versions := []packageVersion{}
	for _, entry := range shown {
		versions = append(versions, h.packageVersion(entry, pkg.Labels))
	}
	return struct {
		Name     string           `json:"name"`
		Owner    string           `json:"owner"`
		Versions []packageVersion `json:"versions"`
		pageInfo
		LinkError string `json:"link_error,omitempty"`
	}{pkg.Name, pkg.Owner, versions, info, h.linkError()}, nil
}

func (h Handler) versionDetail(ctx context.Context, name, entryName string, page int) (any, error) {
	entry, err := h.Packages.Entry(ctx, name, entryName)
	if err != nil {
		return nil, notFound(err)
	}
	summary, err := h.Packages.Summarize(ctx, name)
	if err != nil {
		return nil, notFound(err)
	}
	detail := versionDetail{
		packageVersion: h.packageVersion(entry, summary.Labels), LinkError: h.linkError(), Name: name, Repository: entry.Repository, RunID: entry.RunID,
		Storage: cmp.Or(entry.Archive, packagestore.MethodNone),
		Files:   entry.Files, Page: pageInfo{Page: page, PageSize: pageSize},
	}
	detail.PromotedFrom = h.packageOrigins(ctx, entry)
	if entry.RunID != "" {
		runs, err := h.Store.Runs(ctx, entry.RunID)
		if err != nil {
			return nil, err
		}
		detail.RunExists = len(runs) > 0
	}
	detail.Consumers, detail.Page.Total, err = h.Store.PackageConsumers(ctx, name, entry.Digest, entry.Commit, entry.Profile,
		pageSize, (min(page, 1<<30)-1)*pageSize)
	if err != nil {
		return nil, err
	}
	return detail, nil
}

func (h Handler) downloadPackageFile(writer http.ResponseWriter, request *http.Request, name, entryName, file string) {
	entry, err := h.Packages.Entry(request.Context(), name, entryName)
	if err != nil {
		downloadFailed(writer, err)
		return
	}
	// The file is checked as it is read, so its end is known to be wrong only
	// after the rest was sent. Holding back the last byte until then keeps a
	// damaged file from arriving complete.
	sent := &countingWriter{writer: writer}
	held := &holdingWriter{writer: sent}
	err = entry.ReadFile(request.Context(), file, func(listed packagestore.File, content io.Reader) error {
		attachment(writer, path.Base(listed.Path))
		writer.Header().Set("Content-Length", strconv.FormatInt(listed.Size, 10))
		_, err := io.Copy(held, io.LimitReader(content, listed.Size))
		return err
	})
	if err == nil {
		err = held.release()
	}
	if err != nil {
		if sent.count == 0 {
			downloadFailed(writer, err)
			return
		}
		panic(http.ErrAbortHandler)
	}
}

// holdingWriter passes on all but the last byte written until released.
type holdingWriter struct {
	writer io.Writer
	last   []byte
}

func (w *holdingWriter) Write(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	if err := w.release(); err != nil {
		return 0, err
	}
	if _, err := w.writer.Write(data[:len(data)-1]); err != nil {
		return 0, err
	}
	w.last = append(w.last, data[len(data)-1])
	return len(data), nil
}

func (w *holdingWriter) release() error {
	_, err := w.writer.Write(w.last)
	w.last = w.last[:0]
	return err
}

// downloadPackage sends all of a version's files as one archive.
func (h Handler) downloadPackage(writer http.ResponseWriter, request *http.Request, name, entryName string) {
	entry, err := h.Packages.Entry(request.Context(), name, entryName)
	policy := packagestore.Policy{Download: packagestore.DownloadRaw}
	limit := 0
	if err == nil && h.Policies != nil {
		policy, err = h.Policies.PackagePolicy(name)
		if err == nil {
			limit, err = h.Policies.ConversionLimit()
		}
	}
	var stored, extension string
	if err == nil {
		stored, extension, err = entry.Bundle(request.Context(), policy.Download,
			func(ctx context.Context) (func(), error) { return h.Conversions.Hold(ctx, limit) })
	}
	var content *os.File
	if err == nil && stored != "" {
		content, err = os.Open(stored)
	}
	if err != nil {
		downloadFailed(writer, err)
		return
	}
	filename := strings.ReplaceAll(name, "/", "_") + "_" + entry.Name + extension
	if content != nil {
		defer content.Close()
		attachment(writer, filename)
		http.ServeContent(writer, request, "", entry.PublishedAt, content)
		return
	}
	attachment(writer, filename)
	sent := &countingWriter{writer: writer}
	err = h.Conversions.Stream(request.Context(), limit, sent, func(out io.Writer) error {
		return entry.WriteZip(request.Context(), out)
	})
	if err != nil {
		if sent.count == 0 {
			downloadFailed(writer, err)
			return
		}
		// Drop the connection, so that part of a zip is not taken for all of it.
		panic(http.ErrAbortHandler)
	}
}

type countingWriter struct {
	writer io.Writer
	count  int
}

func (w *countingWriter) Write(data []byte) (int, error) {
	written, err := w.writer.Write(data)
	w.count += written
	return written, err
}

// attachment makes the response a download: a package must not be able to run
// script here.
func attachment(writer http.ResponseWriter, filename string) {
	writer.Header().Set("Content-Type", "application/octet-stream")
	writer.Header().Set("X-Content-Type-Options", "nosniff")
	writer.Header().Set("Content-Disposition",
		mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
}

// downloadFailed reports a failure that happened before anything was sent.
func downloadFailed(writer http.ResponseWriter, err error) {
	writer.Header().Del("Content-Disposition")
	status := http.StatusInternalServerError
	if errors.Is(err, packagestore.ErrNotFound) {
		status = http.StatusNotFound
	}
	http.Error(writer, err.Error(), status)
}
