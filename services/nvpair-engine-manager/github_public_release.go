// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/net/html"
)

func isVLLMReleaseRepo(repo string) bool {
	return repo == "vllm-project/vllm" || repo == "vllm-project/vllm-metal"
}

// GitHub publishes the same per-asset SHA-256 on its public release pages.
// Read only the asset list for the vendor-selected tag, independently of the release notes.
func (e *Executor) publicGitHubRelease(ctx context.Context, repo, ref string) (*githubRelease, error) {
	base := "https://github.com/" + repo + "/releases/"
	client := *e.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	tag, tagged := strings.CutPrefix(ref, "tags/")
	if !tagged {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, base+"latest", nil)
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusFound && resp.StatusCode != http.StatusMovedPermanently {
			return nil, fmt.Errorf("latest release redirect: HTTP %d", resp.StatusCode)
		}
		location, err := req.URL.Parse(resp.Header.Get("Location"))
		if err != nil {
			return nil, err
		}
		var ok bool
		tag, ok = strings.CutPrefix(location.String(), base+"tag/")
		if !ok {
			return nil, errors.New("unexpected latest release location")
		}
		if repo == "ollama/ollama" {
			if _, err := stableOllamaVersion(tag); err != nil {
				return nil, err
			}
		}
	}
	if isVLLMReleaseRepo(repo) {
		version, ok := strings.CutPrefix(tag, "v")
		if !ok || !stableVLLM.MatchString(version) {
			return nil, errors.New("unexpected vLLM release tag")
		}
		if !tagged {
			// External installations use only the stable version and release link.
			return &githubRelease{Tag: tag}, nil
		}
		prerelease, err := publicVLLMPrerelease(ctx, &client, base, tag)
		if err != nil {
			return nil, err
		}
		if prerelease {
			return &githubRelease{Tag: tag, Prerelease: true}, nil
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"expanded_assets/"+tag, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept-Language", "en")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("release asset list: HTTP %d", resp.StatusCode)
	}
	assets, err := publicReleaseAssets(http.MaxBytesReader(nil, resp.Body, 1<<20), repo, tag)
	if err != nil {
		return nil, err
	}
	return &githubRelease{Tag: tag, Assets: assets}, nil
}

// A stable-looking tag can still be marked Pre-release. Check the badge on
// the official tag page before using its assets for a managed Metal update.
func publicVLLMPrerelease(ctx context.Context, client *http.Client, base, tag string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"tag/"+tag, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept-Language", "en")
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, errGitHubReleaseMissing
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("release page: HTTP %d", resp.StatusCode)
	}
	doc, err := html.Parse(http.MaxBytesReader(nil, resp.Body, 4<<20))
	if err != nil {
		return false, err
	}
	var assets, prerelease bool
	for node := range doc.Descendants() {
		if node.Type != html.ElementNode {
			continue
		}
		if node.Data == "include-fragment" && htmlAttribute(node, "src") == base+"expanded_assets/"+tag {
			assets = true
		}
		if node.Data == "span" && slices.Contains(strings.Fields(htmlAttribute(node, "class")), "Label") &&
			node.FirstChild != nil && node.FirstChild.Type == html.TextNode && strings.EqualFold(strings.TrimSpace(node.FirstChild.Data), "Pre-release") {
			prerelease = true
		}
	}
	if !assets {
		return false, errors.New("GitHub release page did not identify the requested tag")
	}
	return prerelease, nil
}

func htmlAttribute(node *html.Node, name string) string {
	for _, attr := range node.Attr {
		if attr.Key == name {
			return attr.Val
		}
	}
	return ""
}

func publicReleaseAssets(body io.Reader, repo, tag string) ([]githubReleaseAsset, error) {
	doc, err := html.Parse(body)
	if err != nil {
		return nil, err
	}
	releasePath := "/" + repo + "/releases/download/" + tag + "/"
	sourceArchive := "/" + repo + "/archive/refs/tags/" + tag
	var assets []githubReleaseAsset
	var zipArchive, tarArchive bool
	seen := make(map[string]bool)
	for row := range doc.Descendants() {
		if row.Type != html.ElementNode || row.Data != "li" {
			continue
		}
		var href, digest, label string
		for node := range row.Descendants() {
			if node.Type != html.ElementNode {
				continue
			}
			switch node.Data {
			case "a":
				if href != "" {
					return nil, errors.New("ambiguous release asset link")
				}
				href = htmlAttribute(node, "href")
			case "clipboard-copy":
				if digest != "" {
					return nil, errors.New("ambiguous release asset digest")
				}
				digest, label = htmlAttribute(node, "value"), htmlAttribute(node, "aria-label")
			}
		}
		// The two automatically generated source archives carry no release digest.
		if href == sourceArchive+".zip" {
			zipArchive = true
			continue
		}
		if href == sourceArchive+".tar.gz" {
			tarArchive = true
			continue
		}
		escaped, ok := strings.CutPrefix(href, releasePath)
		name, err := url.PathUnescape(escaped)
		if !ok || err != nil || name == "" || name == "." || name == ".." || url.PathEscape(name) != name || seen[name] {
			return nil, errors.New("unexpected or duplicate release asset link")
		}
		hash, ok := strings.CutPrefix(digest, "sha256:")
		if !ok || !sha256Re.MatchString(hash) || label != "Copy to clipboard digest for "+name {
			return nil, errors.New("release asset missing its matching SHA-256")
		}
		seen[name] = true
		assets = append(assets, githubReleaseAsset{Name: name, Digest: digest, BrowserDownloadURL: "https://github.com" + href})
	}
	if len(assets) == 0 && !(zipArchive && tarArchive) {
		return nil, errors.New("release page contained no checksummed assets")
	}
	return assets, nil
}
