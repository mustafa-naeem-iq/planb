package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

const defaultRegistry = "registry-1.docker.io"

// ParseRef parses an OCI image reference like "python:3.12-alpine", "alpine",
// or "ghcr.io/org/tool:v1.2" into (registry, repository, tag).
func ParseRef(ref string) (registry, repo, tag string) {
	r := strings.TrimSpace(ref)
	tag = "latest"

	lastSlash := strings.LastIndex(r, "/")
	if colon := strings.LastIndex(r, ":"); colon > lastSlash {
		tag = r[colon+1:]
		r = r[:colon]
	}

	parts := strings.SplitN(r, "/", 2)
	if len(parts) == 1 {
		return defaultRegistry, "library/" + parts[0], tag
	}
	if strings.ContainsAny(parts[0], ".:") || parts[0] == "localhost" {
		return parts[0], parts[1], tag
	}
	return defaultRegistry, r, tag
}

// DefaultPackageName derives a clean store package name from an image reference
// (e.g. "python:3.12-alpine" -> "python").
func DefaultPackageName(ref string) string {
	_, repo, _ := ParseRef(ref)
	return path.Base(repo)
}

type ociManifest struct {
	SchemaVersion int             `json:"schemaVersion"`
	MediaType     string          `json:"mediaType"`
	Layers        []ociDescriptor `json:"layers"`
	Manifests     []ociIndexEntry `json:"manifests"`
}

type ociDescriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

type ociIndexEntry struct {
	MediaType string      `json:"mediaType"`
	Digest    string      `json:"digest"`
	Platform  ociPlatform `json:"platform"`
}

type ociPlatform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
	Variant      string `json:"variant"`
}

// PullOCI pulls an OCI image manifest and its tar+gzip layers into destDir atomically.
func PullOCI(ctx context.Context, client *http.Client, ref, targetArch, destDir string) error {
	if client == nil {
		client = http.DefaultClient
	}
	if targetArch == "" {
		targetArch = runtime.GOARCH
	}

	registry, repo, tag := ParseRef(ref)
	scheme := "https"
	if strings.HasPrefix(registry, "127.0.0.1") || strings.HasPrefix(registry, "localhost") || strings.HasPrefix(registry, "[::1]") {
		scheme = "http"
	}
	baseURL := scheme + "://" + registry

	rc := &ociClient{
		http:    client,
		baseURL: baseURL,
		repo:    repo,
	}

	manifest, err := rc.fetchManifest(ctx, tag)
	if err != nil {
		return err
	}

	// Resolve multi-arch OCI index / Docker manifest list.
	if len(manifest.Manifests) > 0 && len(manifest.Layers) == 0 {
		chosen := pickPlatformManifest(manifest.Manifests, targetArch)
		if chosen == "" {
			return fmt.Errorf("store: no linux/%s manifest found for %q", targetArch, ref)
		}
		manifest, err = rc.fetchManifest(ctx, chosen)
		if err != nil {
			return err
		}
	}

	if len(manifest.Layers) == 0 {
		return fmt.Errorf("store: manifest for %q contains zero layers", ref)
	}

	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return err
	}
	tmpDir := absDest + ".tmp"
	_ = os.RemoveAll(tmpDir)
	if err := os.MkdirAll(tmpDir, 0755); err != nil {
		return err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	for _, layer := range manifest.Layers {
		if err := rc.downloadAndExtractLayer(ctx, layer, tmpDir); err != nil {
			return err
		}
	}

	_ = os.RemoveAll(absDest)
	if err := os.Rename(tmpDir, absDest); err != nil {
		return err
	}
	cleanupTmp = false
	return nil
}

func pickPlatformManifest(entries []ociIndexEntry, targetArch string) string {
	var fallback string
	for _, e := range entries {
		if e.Platform.OS == "linux" && e.Platform.Architecture == targetArch {
			if e.Platform.Variant == "" || e.Platform.Variant == "v8" {
				return e.Digest
			}
			if fallback == "" {
				fallback = e.Digest
			}
		}
	}
	return fallback
}

type ociClient struct {
	http    *http.Client
	baseURL string
	repo    string
	token   string
}

func (c *ociClient) doAuthRequest(ctx context.Context, rawURL string, accept string) (*http.Response, error) {
	makeReq := func(tok string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		return req, nil
	}

	req, err := makeReq(c.token)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}

	wwwAuth := resp.Header.Get("WWW-Authenticate")
	_ = resp.Body.Close()

	tok, err := c.fetchBearerToken(ctx, wwwAuth)
	if err != nil {
		return nil, err
	}
	c.token = tok

	retryReq, err := makeReq(c.token)
	if err != nil {
		return nil, err
	}
	return c.http.Do(retryReq)
}

func (c *ociClient) fetchBearerToken(ctx context.Context, header string) (string, error) {
	if !strings.HasPrefix(header, "Bearer ") {
		return "", fmt.Errorf("store: unsupported auth challenge %q", header)
	}
	params := parseAuthParams(strings.TrimPrefix(header, "Bearer "))
	realm := params["realm"]
	if realm == "" {
		return "", fmt.Errorf("store: missing realm in auth challenge %q", header)
	}
	u, err := url.Parse(realm)
	if err != nil {
		return "", err
	}
	q := u.Query()
	if svc := params["service"]; svc != "" {
		q.Set("service", svc)
	}
	if scope := params["scope"]; scope != "" {
		q.Set("scope", scope)
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("store: token request failed with HTTP %d", resp.StatusCode)
	}

	var body struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", err
	}
	if body.Token != "" {
		return body.Token, nil
	}
	if body.AccessToken != "" {
		return body.AccessToken, nil
	}
	return "", fmt.Errorf("store: empty bearer token in registry response")
}

func parseAuthParams(s string) map[string]string {
	out := make(map[string]string)
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"`)
	}
	return out
}

func (c *ociClient) fetchManifest(ctx context.Context, reference string) (ociManifest, error) {
	const accept = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"
	u := fmt.Sprintf("%s/v2/%s/manifests/%s", c.baseURL, c.repo, reference)
	resp, err := c.doAuthRequest(ctx, u, accept)
	if err != nil {
		return ociManifest{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return ociManifest{}, fmt.Errorf("store: manifest %s HTTP %d: %s", reference, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var m ociManifest
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return ociManifest{}, err
	}
	return m, nil
}

func (c *ociClient) downloadAndExtractLayer(ctx context.Context, desc ociDescriptor, destDir string) error {
	if strings.Contains(desc.MediaType, "zstd") {
		return fmt.Errorf("store: unsupported layer compression %q", desc.MediaType)
	}
	u := fmt.Sprintf("%s/v2/%s/blobs/%s", c.baseURL, c.repo, desc.Digest)
	resp, err := c.doAuthRequest(ctx, u, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("store: blob %s HTTP %d", desc.Digest, resp.StatusCode)
	}

	h := sha256.New()
	tr := io.TeeReader(resp.Body, h)

	if strings.HasSuffix(desc.MediaType, "+gzip") || strings.HasSuffix(desc.MediaType, ".gzip") || desc.MediaType == "" {
		if err := ExtractGzipLayer(destDir, tr); err != nil {
			return err
		}
	} else {
		if err := ExtractTarLayer(destDir, tr); err != nil {
			return err
		}
	}
	// Drain any trailing bytes (e.g., gzip padding) so sha256 matches full blob.
	_, _ = io.Copy(io.Discard, tr)

	if strings.HasPrefix(desc.Digest, "sha256:") {
		got := "sha256:" + hex.EncodeToString(h.Sum(nil))
		if got != desc.Digest {
			return fmt.Errorf("store: digest mismatch: got %s, want %s", got, desc.Digest)
		}
	}
	return nil
}
