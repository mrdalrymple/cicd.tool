// Package imagename builds the references of stage container images:
// <prefix>/<repository path>/<name>:<tag>. The path tells a person what an
// image is for; the tag lets the build find it again.
package imagename

import (
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// DefaultPrefix starts every image path when the control repo sets none.
const DefaultPrefix = "cicd"

const (
	maxNameLength = 255
	tagHashLength = 12
)

var (
	component  = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*$`)
	host       = regexp.MustCompile(`^[A-Za-z0-9.-]+(:[0-9]+)?$`)
	disallowed = regexp.MustCompile(`[^a-z0-9._-]+`)
	separators = regexp.MustCompile(`[._-]+`)
	dockerfile = regexp.MustCompile(`(?i)dockerfile`)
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
	if first != "localhost" && !strings.ContainsAny(first, ".:") {
		return ValidatePath(value)
	}
	if !host.MatchString(first) {
		return fmt.Errorf("%q is not a registry host", first)
	}
	switch strings.ToLower(first) {
	case "docker.io", "index.docker.io", "registry-1.docker.io":
		return fmt.Errorf("Docker Hub is not supported because it does not allow nested image paths")
	}
	if !nested {
		return nil
	}
	return ValidatePath(rest)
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

// Reference returns the image a build looks up, tagged with the platform and
// the start of the input hash.
func Reference(imagePath, name, platform, hash string) (string, error) {
	if len(hash) < tagHashLength {
		return "", fmt.Errorf("image hash %q is too short", hash)
	}
	tag := hash[:tagHashLength]
	if platform != "" {
		tag = platformTag(platform) + "-" + tag
	}
	return reference(imagePath, name, tag)
}

// Latest returns the moving tag for the default branch's image. Lookups never
// read it.
func Latest(imagePath, name, platform string) (string, error) {
	tag := "latest"
	if platform != "" {
		tag += "-" + platformTag(platform)
	}
	return reference(imagePath, name, tag)
}

func reference(imagePath, name, tag string) (string, error) {
	repository := imagePath + "/" + name
	if len(repository) > maxNameLength {
		return "", fmt.Errorf("image name %q is longer than %d characters; set a shorter image_path", repository, maxNameLength)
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
