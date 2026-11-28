package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"cicd/internal/build"
)

type Client struct {
	HTTP    *http.Client
	BaseURL string
	Token   string
}

func (c Client) Discover(ctx context.Context, repositoryURL string) (build.Repository, error) {
	owner, name, err := parseRepositoryURL(repositoryURL)
	if err != nil {
		return build.Repository{}, err
	}
	var metadata struct {
		ID       int64  `json:"id"`
		FullName string `json:"full_name"`
		CloneURL string `json:"clone_url"`
	}
	if err := c.getJSON(ctx, "/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(name), &metadata); err != nil {
		return build.Repository{}, fmt.Errorf("discover GitHub repository: %w", err)
	}
	if metadata.ID == 0 || metadata.FullName == "" || metadata.CloneURL == "" {
		return build.Repository{}, fmt.Errorf("GitHub returned incomplete repository metadata")
	}
	repo := build.Repository{
		ID:       fmt.Sprintf("github:%d", metadata.ID),
		URL:      metadata.CloneURL,
		FullName: metadata.FullName,
	}
	for page := 1; ; page++ {
		var branches []struct {
			Name   string `json:"name"`
			Commit struct {
				SHA string `json:"sha"`
			} `json:"commit"`
		}
		path := fmt.Sprintf("/repos/%s/%s/branches?per_page=100&page=%d", url.PathEscape(owner), url.PathEscape(name), page)
		if err := c.getJSON(ctx, path, &branches); err != nil {
			return build.Repository{}, fmt.Errorf("list GitHub branches: %w", err)
		}
		for _, branch := range branches {
			repo.Branches = append(repo.Branches, build.Branch{Name: branch.Name, Head: branch.Commit.SHA})
		}
		if len(branches) < 100 {
			break
		}
	}
	repo.UpdatedAt = time.Now().UTC()
	return repo, nil
}

func (c Client) getJSON(ctx context.Context, path string, target any) error {
	base := c.BaseURL
	if base == "" {
		base = "https://api.github.com"
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+path, nil)
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if c.Token != "" {
		request.Header.Set("Authorization", "Bearer "+c.Token)
	}
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("GitHub API returned HTTP %s", response.Status)
	}
	if err := json.NewDecoder(response.Body).Decode(target); err != nil {
		return fmt.Errorf("decode GitHub response: %w", err)
	}
	return nil
}

func parseRepositoryURL(raw string) (string, string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host != "github.com" {
		return "", "", fmt.Errorf("repository URL must be a GitHub URL")
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("GitHub URL must identify an owner and repository")
	}
	return parts[0], strings.TrimSuffix(parts[1], ".git"), nil
}
