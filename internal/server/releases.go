package server

// The newest release, read from a GitHub "latest release" address (MYLLRA_RELEASES_URL), so that
// what the server tells clients is the release myllra update installs, not only the version the
// server runs: between a deploy and its release the two differ for a few minutes.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/tlsx"
	"github.com/srcfl/myllra/internal/version"
)

// DefaultReleasesURL is where srcfl/myllra's newest release is: what the team's deployment sets
// MYLLRA_RELEASES_URL to.
const DefaultReleasesURL = "https://api.github.com/repos/srcfl/myllra/releases/latest"

// ReleasesEvery is how often the server reads the newest release; ReleasesTimeout how long one
// read may take.
const (
	ReleasesEvery   = 10 * time.Minute
	ReleasesTimeout = 10 * time.Second
)

// maxReleaseBody is the most of an answer the server reads: GitHub's release answer is a few
// kilobytes, its notes included.
const maxReleaseBody = 1 << 20

// watchReleases reads the newest release from feed at once and then every ReleasesEvery, until
// ctx ends, and gives each to clients. A read that fails leaves the last one standing and is
// logged; the server goes on without it.
func watchReleases(feed string, clients *core.ClientPolicy, log *slog.Logger) func(context.Context) {
	hc := &http.Client{Transport: tlsx.Transport(ReleasesTimeout), Timeout: ReleasesTimeout}
	var etag string
	return func(ctx context.Context) {
		for {
			v, tag, err := newestRelease(ctx, hc, feed, etag)
			switch {
			case err == nil && v == "":
				// Not modified: the last release stands.
			case err == nil:
				clients.SetReleased(v)
				etag = tag
			case ctx.Err() == nil:
				log.Warn("could not read the newest release", "error", err.Error())
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(ReleasesEvery):
			}
		}
	}
}

// newestRelease reads a GitHub release answer at feed: its tag_name, without the v, if it is a
// version and the release is neither a draft nor a pre-release, and the answer's ETag. Given the
// ETag of the last answer, it asks only for a change; an unchanged answer (304, which GitHub does
// not count against its limit) gives "" and no error.
func newestRelease(ctx context.Context, hc *http.Client, feed, etag string) (v, newTag string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, feed, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "myllra/"+version.Version)
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotModified && etag != "" {
		return "", etag, nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("the releases address answered %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxReleaseBody))
	if err != nil {
		return "", "", err
	}
	var release struct {
		TagName    string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := json.Unmarshal(body, &release); err != nil {
		return "", "", fmt.Errorf("the releases address answered no release: %w", err)
	}
	if release.Draft || release.Prerelease {
		return "", "", errors.New("the newest release is a draft or a pre-release")
	}
	v = strings.TrimPrefix(release.TagName, "v")
	if _, _, _, ok := api.VersionTriple(v); !ok || strings.ContainsAny(v, "-+") {
		return "", "", fmt.Errorf("the newest release has the tag %q, not a version", release.TagName)
	}
	return v, resp.Header.Get("ETag"), nil
}
