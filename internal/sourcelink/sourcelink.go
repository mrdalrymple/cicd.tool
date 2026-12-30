// Package sourcelink builds links to pages on the services that host
// repositories. Hosts address their pages like GitHub unless the control repo
// defines other templates for them.
package sourcelink

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	pathPlaceholder = "{path}"
	shaPlaceholder  = "{sha}"
	filePlaceholder = "{file}"
	linePlaceholder = "{line}"
	fromPlaceholder = "{from}"
	toPlaceholder   = "{to}"
)

var placeholder = regexp.MustCompile(`\{[^{}]*\}`)

// Pattern is how one host addresses its pages. Each template is a web URL,
// usually with {path}: the repository's path on the host, without ".git". A
// template that is left out is the default one.
type Pattern struct {
	// Host is the host name of the repository URL, without a port.
	Host string `yaml:"host"`
	// Commit is the page of a commit, with {sha}.
	Commit string `yaml:"commit,omitempty"`
	// File is the page of a file in a commit, with {sha}, {file} and, usually,
	// {line}.
	File string `yaml:"file,omitempty"`
	// Diff is the page with the changes between two commits, {from} and {to}.
	Diff string `yaml:"diff,omitempty"`
}

// defaults follow the web address of the repository. A host that differs gets
// links that do not work until its templates are defined.
var defaults = Pattern{
	Commit: "/commit/{sha}",
	File:   "/blob/{sha}/{file}#L{line}",
	Diff:   "/compare/{from}...{to}",
}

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
		if pattern.Commit == "" && pattern.File == "" && pattern.Diff == "" {
			return fmt.Errorf("%s must set commit, file or diff", field)
		}
		for _, template := range []struct {
			name, text string
			required   []string
			optional   []string
		}{
			{"commit", pattern.Commit, []string{shaPlaceholder}, []string{pathPlaceholder}},
			{"file", pattern.File, []string{shaPlaceholder, filePlaceholder}, []string{pathPlaceholder, linePlaceholder}},
			{"diff", pattern.Diff, []string{fromPlaceholder, toPlaceholder}, []string{pathPlaceholder}},
		} {
			if template.text == "" {
				continue
			}
			if err := validateTemplate(template.text, template.required, template.optional); err != nil {
				return fmt.Errorf("%s.%s %w", field, template.name, err)
			}
		}
	}
	return nil
}

func validateTemplate(template string, required, optional []string) error {
	for _, name := range required {
		if !strings.Contains(template, name) {
			return fmt.Errorf("must contain %s", name)
		}
	}
	for _, name := range placeholder.FindAllString(template, -1) {
		if !slices.Contains(required, name) && !slices.Contains(optional, name) {
			return fmt.Errorf("has the unknown placeholder %s", name)
		}
	}
	parsed, err := url.Parse(placeholder.ReplaceAllString(template, "1"))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return errors.New("must be an http or https URL")
	}
	return nil
}

// CommitURL returns the web page of a commit, or "" for a repository that is
// not on a host, such as a local path.
func CommitURL(configured []Pattern, repositoryURL, sha string) string {
	if sha == "" {
		return ""
	}
	return render(configured, func(pattern Pattern) string { return pattern.Commit }, repositoryURL, shaPlaceholder, url.PathEscape(sha))
}

// DiffURL returns the web page with the changes between two commits, or "".
func DiffURL(configured []Pattern, repositoryURL, from, to string) string {
	if from == "" || to == "" {
		return ""
	}
	return render(configured, func(pattern Pattern) string { return pattern.Diff }, repositoryURL,
		fromPlaceholder, url.PathEscape(from), toPlaceholder, url.PathEscape(to))
}

// FileURL returns the web page of a line of a file in a commit, or "". Line 0
// is the whole file.
func FileURL(configured []Pattern, repositoryURL, sha, file string, line int) string {
	if sha == "" {
		return ""
	}
	return render(configured, func(pattern Pattern) string {
		if line == 0 {
			// The part after # only points at the line.
			before, after, _ := strings.Cut(pattern.File, "#")
			if strings.Contains(after, linePlaceholder) {
				return before
			}
		}
		return pattern.File
	}, repositoryURL, shaPlaceholder, url.PathEscape(sha), filePlaceholder, escapePath(file), linePlaceholder, strconv.Itoa(max(line, 1)))
}

// render fills in the template of the repository's host.
func render(configured []Pattern, template func(Pattern) string, repositoryURL string, values ...string) string {
	host, path := split(repositoryURL)
	if host == "" || path == "" {
		return ""
	}
	text := webAddress(repositoryURL, host, path) + template(defaults)
	for _, pattern := range configured {
		if chosen := template(pattern); chosen != "" && strings.EqualFold(pattern.Host, host) {
			text = chosen
		}
	}
	return strings.NewReplacer(append(values, pathPlaceholder, escapePath(path))...).Replace(text)
}

// webAddress returns the page of a repository. An SSH address says nothing
// about the web server, so that is taken to be on the same host.
func webAddress(remote, host, path string) string {
	page := url.URL{Scheme: "https", Host: strings.ToLower(host), Path: "/" + path}
	if parsed, err := url.Parse(strings.TrimSpace(remote)); err == nil && (parsed.Scheme == "https" || parsed.Scheme == "http") {
		page.Scheme, page.Host = parsed.Scheme, parsed.Host
	}
	return page.String()
}

func escapePath(path string) string {
	segments := strings.Split(path, "/")
	for index := range segments {
		segments[index] = url.PathEscape(segments[index])
	}
	return strings.Join(segments, "/")
}

// Repository returns a remote's name for display, and its web page or "" when
// it is not on a host. Neither has the user or password a remote may contain.
func Repository(remote string) (name, link string) {
	host, path := split(remote)
	if host == "" || path == "" {
		return strings.TrimSpace(remote), ""
	}
	return host + "/" + path, webAddress(remote, host, path)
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
