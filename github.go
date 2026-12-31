package bcr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// ErrNoGitHubRepo is returned when a module's metadata has no GitHub repository.
var ErrNoGitHubRepo = errors.New("bcr: module has no GitHub repository in metadata")

// ErrNoGitHubDocs is returned when a module's GitHub repo has no docs/ directory.
var ErrNoGitHubDocs = errors.New("bcr: no stardoc files found in GitHub docs/")

// GitHubRepo extracts the GitHub "org/repo" from BCR metadata.
// The metadata.repository field contains entries like "github:bazel-contrib/rules_go".
func (c *Client) GitHubRepo(ctx context.Context, module string) (string, error) {
	meta, err := c.Metadata(ctx, module)
	if err != nil {
		return "", err
	}
	for _, r := range meta.Repository {
		if strings.HasPrefix(r, "github:") {
			return strings.TrimPrefix(r, "github:"), nil
		}
	}
	return "", ErrNoGitHubRepo
}

// FetchGitHubDocs downloads stardoc Markdown files from a module's GitHub repo.
//
// It resolves the GitHub repo from BCR metadata, then searches the docs/
// directory for stardoc-generated .md files. Downloaded files are written to
// a temporary directory with paths relative to docs/. The caller must clean up
// the directory when done. The lookup tries the v-prefixed and bare version
// tags, using the default branch only for an empty version or if neither exists.
//
// This is the fallback path when a module doesn't publish docs_url.
func (c *Client) FetchGitHubDocs(ctx context.Context, module, version string) (string, error) {
	repo, err := c.GitHubRepo(ctx, module)
	if err != nil {
		return "", fmt.Errorf("bcr: FetchGitHubDocs %s: %w", module, err)
	}

	ref, err := c.gitHubDocsRef(ctx, repo, version)
	if err != nil {
		return "", fmt.Errorf("bcr: FetchGitHubDocs %s: %w", module, err)
	}
	files, err := c.listGitHubDocsFiles(ctx, repo, ref)
	if err != nil {
		return "", fmt.Errorf("bcr: FetchGitHubDocs %s: %w", module, err)
	}

	if len(files) == 0 {
		return "", ErrNoGitHubDocs
	}

	dir, err := os.MkdirTemp("", "bcr-github-docs-*")
	if err != nil {
		return "", fmt.Errorf("bcr: FetchGitHubDocs: %w", err)
	}

	downloaded := 0
	for _, f := range files {
		rel, ok := strings.CutPrefix(f.Path, "docs/")
		if !ok {
			continue
		}
		local, err := filepath.Localize(rel)
		if err != nil {
			continue
		}
		data, err := c.fetchRaw(ctx, f.DownloadURL)
		if err != nil {
			continue // best-effort: skip files that fail
		}
		target := filepath.Join(dir, local)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			continue
		}
		if err := os.WriteFile(target, data, 0o644); err != nil {
			continue
		}
		downloaded++
	}

	if downloaded == 0 {
		os.RemoveAll(dir)
		return "", ErrNoGitHubDocs
	}

	return dir, nil
}

// githubFile represents a file entry from the GitHub Contents API.
type githubFile struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	Type        string `json:"type"` // "file" or "dir"
	DownloadURL string `json:"download_url"`
	Size        int    `json:"size"`
}

// Resolve the release independently of the docs path: a tag may exist but
// have no documentation, in which case we must not return another version.
func (c *Client) gitHubDocsRef(ctx context.Context, repo, version string) (string, error) {
	if version == "" {
		return "", nil
	}
	bare := strings.TrimPrefix(version, "v")
	for _, tag := range []string{"v" + bare, bare} {
		apiURL := fmt.Sprintf("https://api.github.com/repos/%s/git/ref/tags/%s", repo, url.PathEscape(tag))
		body, err := c.fetchGitHubAPI(ctx, apiURL)
		if err != nil {
			return "", err
		}
		if body != nil {
			return tag, nil
		}
	}
	return "", nil
}

// listGitHubDocsFiles lists stardoc Markdown files in a repo's docs/ directory.
// Search up to two levels below docs/ at the same ref.
func (c *Client) listGitHubDocsFiles(ctx context.Context, repo, ref string) ([]githubFile, error) {
	entries, err := c.fetchGitHubDir(ctx, repo, "docs", ref)
	if err != nil {
		return nil, err
	}

	var files []githubFile
	for _, e := range entries {
		if e.Type == "file" && isStardocFile(e.Name) {
			files = append(files, e)
		}
		// Search one level deep (e.g., docs/go/core/)
		if e.Type == "dir" {
			subEntries, err := c.fetchGitHubDir(ctx, repo, e.Path, ref)
			if err != nil {
				continue
			}
			for _, se := range subEntries {
				if se.Type == "file" && isStardocFile(se.Name) {
					files = append(files, se)
				}
				// One more level (docs/go/core/rules.md)
				if se.Type == "dir" {
					deepEntries, err := c.fetchGitHubDir(ctx, repo, se.Path, ref)
					if err != nil {
						continue
					}
					for _, de := range deepEntries {
						if de.Type == "file" && isStardocFile(de.Name) {
							files = append(files, de)
						}
					}
				}
			}
		}
	}

	return files, nil
}

func (c *Client) fetchGitHubDir(ctx context.Context, repo, dir, ref string) ([]githubFile, error) {
	u := url.URL{Scheme: "https", Host: "api.github.com", Path: "/repos/" + repo + "/contents/" + dir}
	if ref != "" {
		u.RawQuery = url.Values{"ref": {ref}}.Encode()
	}
	body, err := c.fetchGitHubAPI(ctx, u.String())
	if err != nil || body == nil {
		return nil, err
	}

	var entries []githubFile
	if err := json.Unmarshal(body, &entries); err != nil {
		return nil, fmt.Errorf("parse GitHub response: %w", err)
	}
	return entries, nil
}

// fetchGitHubAPI returns a nil body for a missing ref or directory.
func (c *Client) fetchGitHubAPI(ctx context.Context, apiURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub API: HTTP %d for %s", resp.StatusCode, apiURL)
	}

	return io.ReadAll(io.LimitReader(resp.Body, 1<<20)) // 1MB limit
}

func (c *Client) fetchRaw(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.userAgent)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d for %s", resp.StatusCode, url)
	}

	return io.ReadAll(io.LimitReader(resp.Body, 5<<20)) // 5MB limit per file
}

// isStardocFile checks if a filename looks like stardoc-generated documentation.
func isStardocFile(name string) bool {
	if !strings.HasSuffix(name, ".md") {
		return false
	}
	lower := strings.ToLower(name)
	// Common stardoc patterns
	if strings.HasSuffix(lower, "_doc.md") {
		return true
	}
	if strings.HasSuffix(lower, "-api.md") || strings.HasSuffix(lower, "_api.md") {
		return true
	}
	if lower == "rules.md" || lower == "providers.md" || lower == "aspects.md" || lower == "functions.md" {
		return true
	}
	// Skip common non-stardoc files
	if lower == "readme.md" || lower == "changelog.md" || lower == "contributing.md" {
		return false
	}
	// Accept other .md files in docs/ directory as potential stardoc
	return true
}
