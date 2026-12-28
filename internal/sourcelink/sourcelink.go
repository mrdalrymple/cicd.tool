// Package sourcelink builds links to pages on the services that host
// repositories. It knows no host's URL format itself: built-in formats come
// from the hosting adapters, and the control repo can define others.
package sourcelink

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"app/internal/github"
)

const (
	pathPlaceholder = "{path}"
	shaPlaceholder  = "{sha}"
)

var placeholder = regexp.MustCompile(`\{[^{}]*\}`)

// Pattern is how one host addresses a commit page.
type Pattern struct {
	// Host is the host name of the repository URL, without a port.
	Host string `yaml:"host"`
	// Commit is a web URL with {sha} and, usually, {path}: the repository's
	// path on the host, without ".git".
	Commit string `yaml:"commit"`
}

var builtin = []Pattern{{Host: github.Host, Commit: github.CommitURLTemplate}}

// Validate checks configured patterns. Errors name the offending entry.
func Validate(patterns []Pattern) error {
	seen := make(map[string]bool, len(patterns))
	for index, pattern := range patterns {
		field := fmt.Sprintf("source_links[%d]", index)
		host := strings.ToLower(pattern.Host)
		if host == "" || strings.ContainsAny(host, "/:@ ") {
			return fmt.Errorf("%s.host %q must be a host name without scheme, port, or path", field, pattern.Host)
		}
		if seen[host] {
			return fmt.Errorf("%s.host %q is listed more than once", field, pattern.Host)
		}
		seen[host] = true
		if !strings.Contains(pattern.Commit, shaPlaceholder) {
			return fmt.Errorf("%s.commit must contain %s", field, shaPlaceholder)
		}
		for _, name := range placeholder.FindAllString(pattern.Commit, -1) {
			if name != pathPlaceholder && name != shaPlaceholder {
				return fmt.Errorf("%s.commit has the unknown placeholder %s", field, name)
			}
		}
		parsed, err := url.Parse(placeholder.ReplaceAllString(pattern.Commit, "x"))
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return fmt.Errorf("%s.commit must be an http or https URL", field)
		}
	}
	return nil
}

// CommitURL returns the web page of a commit, or "" when the repository's host
// has no pattern. Configured patterns take precedence over built-in ones.
func CommitURL(configured []Pattern, repositoryURL, sha string) string {
	host, path := split(repositoryURL)
	if host == "" || path == "" || sha == "" {
		return ""
	}
	for _, patterns := range [][]Pattern{configured, builtin} {
		for _, pattern := range patterns {
			if strings.EqualFold(pattern.Host, host) {
				segments := strings.Split(path, "/")
				for index := range segments {
					segments[index] = url.PathEscape(segments[index])
				}
				return strings.NewReplacer(
					pathPlaceholder, strings.Join(segments, "/"),
					shaPlaceholder, url.PathEscape(sha),
				).Replace(pattern.Commit)
			}
		}
	}
	return ""
}

// Repository returns a remote's name for display, and its web page or "" when
// that is not known. Neither has the user or password a remote may contain.
func Repository(remote string) (name, link string) {
	host, path := split(remote)
	if host == "" || path == "" {
		return strings.TrimSpace(remote), ""
	}
	name = host + "/" + path
	if parsed, err := url.Parse(strings.TrimSpace(remote)); err == nil && (parsed.Scheme == "https" || parsed.Scheme == "http") {
		page := url.URL{Scheme: parsed.Scheme, Host: parsed.Host, Path: "/" + path}
		return name, page.String()
	}
	if strings.EqualFold(host, github.Host) {
		page := url.URL{Scheme: "https", Host: github.Host, Path: "/" + path}
		return name, page.String()
	}
	return name, ""
}

// split returns a remote's host name and repository path. It understands URLs
// and the scp-like "user@host:path" form; local paths have no host.
func split(remote string) (host, path string) {
	remote = strings.TrimSpace(remote)
	if strings.Contains(remote, "://") {
		parsed, err := url.Parse(remote)
		if err != nil || parsed.Scheme == "file" {
			return "", ""
		}
		host, path = parsed.Hostname(), parsed.Path
	} else {
		before, after, found := strings.Cut(remote, ":")
		// Without a user, "C:\repo" would read as a host named C.
		_, name, hasUser := strings.Cut(before, "@")
		if !found || !hasUser {
			return "", ""
		}
		host, path = name, after
	}
	path = strings.TrimRight(path, "/")
	path = strings.TrimPrefix(strings.TrimSuffix(path, ".git"), "/")
	return host, path
}
