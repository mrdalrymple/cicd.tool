// Package imagename builds the references of stage container images. The
// repository path and name tell a person what an image is for; the hash in the
// tag lets the build find it again. A Layout decides how they are arranged to
// suit what a registry allows.
package imagename

import (
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"app/internal/product"
)

// DefaultPrefix starts every image path when the control repo sets none.
const DefaultPrefix = product.Name

// Layout arranges an image's repository path and name under the prefix.
type Layout string

const (
	// Nested is <prefix>/<owner>/<repo>/<name>:<tag>.
	Nested Layout = "nested"
	// Flat is <prefix>/<owner>_<repo>_<name>:<tag>, one level under prefix.
	Flat Layout = "flat"
	// Single is <prefix>:<owner>_<repo>_<name>-<tag>; prefix is the one
	// repository holding every image.
	Single Layout = "single"
)

const (
	maxTagLength  = 128
	maxNameLength = 255
	tagHashLength = 12
)

var (
	component  = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*$`)
	host       = regexp.MustCompile(`^[A-Za-z0-9.-]+(:[0-9]+)?$`)
	disallowed = regexp.MustCompile(`[^a-z0-9._-]+`)
	separators = regexp.MustCompile(`[._-]+`)
	dockerfile = regexp.MustCompile(`(?i)dockerfile`)
	joinable   = regexp.MustCompile(`[_-]+`)
)

// ValidateName checks a single path segment chosen by a user.
func ValidateName(value string) error {
	if !component.MatchString(value) {
		return fmt.Errorf("%q must be lowercase letters and digits, separated by '.', '_', '__', or '-'", value)
	}
	return nil
}

// ValidatePath checks a slash-separated image path chosen by a user.
func ValidatePath(value string) error {
	for _, segment := range strings.Split(value, "/") {
		if err := ValidateName(segment); err != nil {
			return err
		}
	}
	return nil
}

// ValidatePrefix checks a path prefix, which may start with a registry host.
func ValidatePrefix(value string) error {
	first, rest, nested := strings.Cut(value, "/")
	if !isHost(first) {
		return ValidatePath(value)
	}
	if !host.MatchString(first) {
		return fmt.Errorf("%q is not a registry host", first)
	}
	if !nested {
		return nil
	}
	return ValidatePath(rest)
}

// ResolveLayout checks a prefix against the configured layout, which may be
// empty, and returns the layout to use: Flat for Docker Hub, which does not
// allow nested paths, and Nested anywhere else.
func ResolveLayout(prefix, configured string) (Layout, error) {
	if err := ValidatePrefix(prefix); err != nil {
		return "", fmt.Errorf("images.prefix: %w", err)
	}
	path, onHub := cutHubHost(prefix)
	layout := Layout(configured)
	if layout == "" {
		layout = Nested
		if onHub {
			layout = Flat
		}
	}
	levels := 0
	if path != "" {
		levels = strings.Count(path, "/") + 1
	}
	switch layout {
	case Nested:
		if onHub {
			return "", fmt.Errorf("images.layout: Docker Hub does not allow nested paths; use flat or single")
		}
	case Flat:
		if onHub && levels != 1 {
			return "", fmt.Errorf("images.prefix: the flat layout on Docker Hub needs docker.io/<namespace>")
		}
	case Single:
		if onHub && levels != 2 {
			return "", fmt.Errorf("images.prefix: the single layout on Docker Hub needs docker.io/<namespace>/<repository>")
		}
		first, _, nested := strings.Cut(prefix, "/")
		if !nested && isHost(first) {
			return "", fmt.Errorf("images.prefix: the single layout needs a repository after the registry host")
		}
	default:
		return "", fmt.Errorf("images.layout: %q is not nested, flat, or single", configured)
	}
	return layout, nil
}

func isHost(segment string) bool {
	return segment == "localhost" || strings.ContainsAny(segment, ".:")
}

// cutHubHost removes a Docker Hub host from a prefix and reports whether it
// had one.
func cutHubHost(prefix string) (string, bool) {
	first, rest, _ := strings.Cut(prefix, "/")
	switch strings.ToLower(first) {
	case "docker.io", "index.docker.io", "registry-1.docker.io":
		return rest, true
	}
	return prefix, false
}

// RepositoryPath derives an image path from a repository URL: the URL's path
// without its host, or the directory name of a local repository.
func RepositoryPath(repositoryURL string) (string, error) {
	raw := strings.TrimSpace(repositoryURL)
	repositoryPath := ""
	if strings.Contains(raw, "://") {
		parsed, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("parse repository URL: %w", err)
		}
		repositoryPath = parsed.Path
	} else if at, colon := strings.Index(raw, "@"), strings.Index(raw, ":"); at > 0 && colon > at {
		repositoryPath = raw[colon+1:]
	} else {
		repositoryPath = filepath.Base(raw)
	}
	repositoryPath = strings.TrimSuffix(strings.Trim(filepath.ToSlash(repositoryPath), "/"), ".git")
	var segments []string
	for _, segment := range strings.Split(repositoryPath, "/") {
		if segment = normalize(segment); segment != "" {
			segments = append(segments, segment)
		}
	}
	if len(segments) == 0 {
		return "", fmt.Errorf("repository URL %q has no path to name images after", raw)
	}
	return strings.Join(segments, "/"), nil
}

// DockerfileName names an image after its Dockerfile's repository-relative
// path with the word "Dockerfile" removed.
func DockerfileName(dockerfilePath string) string {
	var parts []string
	for _, segment := range strings.Split(path.Clean(dockerfilePath), "/") {
		if segment = normalize(dockerfile.ReplaceAllString(segment, "")); segment != "" {
			parts = append(parts, segment)
		}
	}
	if len(parts) == 0 {
		return "dockerfile"
	}
	return strings.Join(parts, "-")
}

// joiner separates the parts of a Flat or Single name. Part keeps it out of the
// parts themselves, so different parts can never join into the same name.
const joiner = "_"

// Part is a path segment or name as Flat and Single write it: each run of "_"
// and "-" becomes one "-". Docker Hub also rejects repeated separators.
func Part(value string) string {
	return joinable.ReplaceAllString(value, "-")
}

// Location is where one repository's images are named.
type Location struct {
	Prefix         string
	Layout         Layout
	RepositoryPath string
}

// Key is the repository path as it appears in references. Two repositories
// with the same key would share images.
func (l Location) Key() string {
	if l.Layout == Nested {
		return l.RepositoryPath
	}
	segments := strings.Split(l.RepositoryPath, "/")
	for i := range segments {
		segments[i] = Part(segments[i])
	}
	return strings.Join(segments, joiner)
}

// Reference returns the image a build looks up, tagged with the platform and
// the start of the input hash.
func (l Location) Reference(name, platform, hash string) (string, error) {
	if len(hash) < tagHashLength {
		return "", fmt.Errorf("image hash %q is too short", hash)
	}
	tag := hash[:tagHashLength]
	if platform != "" {
		tag = platformTag(platform) + "-" + tag
	}
	return l.reference(name, tag)
}

// Latest returns the moving tag for the default branch's image. Lookups never
// read it.
func (l Location) Latest(name, platform string) (string, error) {
	tag := "latest"
	if platform != "" {
		tag += "-" + platformTag(platform)
	}
	return l.reference(name, tag)
}

func (l Location) reference(name, tag string) (string, error) {
	// Docker stores Hub images without the host and only matches that form.
	prefix, _ := cutHubHost(l.Prefix)
	var repository string
	switch l.Layout {
	case Nested:
		repository = prefix + "/" + l.Key() + "/" + name
	case Flat:
		repository = prefix + "/" + l.Key() + joiner + Part(name)
	case Single:
		repository = prefix
		tag = l.Key() + joiner + Part(name) + "-" + tag
	default:
		return "", fmt.Errorf("unknown image layout %q", l.Layout)
	}
	if len(repository) > maxNameLength {
		return "", fmt.Errorf("image name %q is longer than %d characters; set a shorter image_path", repository, maxNameLength)
	}
	if len(tag) > maxTagLength {
		return "", fmt.Errorf("image tag %q is longer than %d characters; set a shorter image_path or container.name", tag, maxTagLength)
	}
	return repository + ":" + tag, nil
}

func platformTag(platform string) string {
	return strings.ReplaceAll(platform, "/", "-")
}

// normalize turns arbitrary text into a valid path segment, or "" when
// nothing usable remains.
func normalize(value string) string {
	value = disallowed.ReplaceAllString(strings.ToLower(value), "-")
	value = separators.ReplaceAllStringFunc(value, func(run string) string {
		if run == "." || run == "_" || run == "__" || strings.Trim(run, "-") == "" {
			return run
		}
		return "-"
	})
	return strings.Trim(value, "._-")
}

// Push says where built images are sent, when the control repo asks for it.
type Push struct {
	// Registry is the host named at the start of the image prefix.
	Registry string
	// Store and Credential name the basic credential that logs in to it; empty
	// means the registry needs none beyond what the host's Docker already has.
	Store, Credential string
}

// WithoutHost removes the registry host from a prefix, for images that never
// leave the local engine. A prefix that is only a host becomes DefaultPrefix.
func WithoutHost(prefix string) string {
	first, rest, _ := strings.Cut(prefix, "/")
	if !isHost(first) {
		return prefix
	}
	if rest == "" {
		return DefaultPrefix
	}
	return rest
}

// RegistryHost returns the registry host a prefix names. It must be written
// out: a prefix like "acme/ci" would send images to Docker Hub by default, and
// nothing here pushes anywhere the control repo did not name.
func RegistryHost(prefix string) (string, error) {
	first, rest, nested := strings.Cut(prefix, "/")
	if !nested || rest == "" || !isHost(first) {
		return "", fmt.Errorf("images.prefix %q does not start with a registry host (for example registry.example.com/acme); pushing needs one, and Docker Hub must be written docker.io/<namespace>", prefix)
	}
	return first, nil
}
