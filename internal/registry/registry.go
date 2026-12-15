// Package registry talks to the Socker Hub (socker.shivambroog.bond):
// public pull/catalog/search and admin push with a bearer token.
package registry

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"socker/internal/store"
)

// NormalizeRef converts docker-style refs into hub refs:
//
//	alpine            -> library/alpine:latest
//	alpine:3.21       -> library/alpine:3.21
//	shivam/java:21    -> shivam/java:21
//	shivam/java       -> shivam/java:latest
func NormalizeRef(ref string) (string, error) {
	ref = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(ref), "/"))
	if ref == "" {
		return "", fmt.Errorf("socker: invalid image reference: empty")
	}
	if strings.Contains(ref, "://") {
		return "", fmt.Errorf("socker: invalid image reference %q (no registry prefix allowed: Socker uses Socker Hub only)", ref)
	}
	ns := "library"
	name := ref
	tag := "latest"
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		tag = ref[i+1:]
		name = ref[:i]
	}
	parts := strings.Split(name, "/")
	switch len(parts) {
	case 1:
		name = ns + "/" + parts[0]
	case 2:
		name = parts[0] + "/" + parts[1]
	default:
		// hub names allow exactly namespace/name
		return "", fmt.Errorf("socker: invalid image reference %q (expected namespace/image:tag)", ref)
	}
	full := name + ":" + tag
	if !ValidName(full) {
		return "", fmt.Errorf("socker: invalid image reference %q — hub names look like namespace/image:tag with lowercase name and tag", full)
	}
	return full, nil
}

// ValidName checks the hub's name rule: namespace/image:tag.
func ValidName(name string) bool {
	// namespace: ^[a-z0-9][a-z0-9_.-]{0,63}$
	// image:     ^[a-z0-9][a-z0-9_.-]{0,127}$
	// tag:       ^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$
	i := strings.Index(name, "/")
	if i <= 0 {
		return false
	}
	j := strings.LastIndex(name, ":")
	if j < i {
		return false
	}
	nsp, img, tag := name[:i], name[i+1:j], name[j+1:]
	return validChunk(nsp, 64, false) && validChunk(img, 128, false) && validChunk(tag, 128, true)
}

func validChunk(s string, max int, allowUpper bool) bool {
	if s == "" || len(s) > max {
		return false
	}
	for i, r := range s {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_'
		if allowUpper {
			ok = ok || (r >= 'A' && r <= 'Z')
		}
		if !ok {
			return false
		}
		if i == 0 && r == '_' && !allowUpper {
			return false
		}
	}
	if s[0] == '-' || s[0] == '.' {
		return false
	}
	return true
}

type CatalogEntry struct {
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
	Created int64  `json:"created"`
}

type Catalog struct {
	Registry string         `json:"registry"`
	Images   []CatalogEntry `json:"images"`
}

type Client struct {
	Base  string
	Token string
	HTTP  *http.Client
}

func New(cfg *store.Config) *Client {
	return &Client{
		Base:  strings.TrimRight(cfg.RegistryURL(), "/"),
		Token: cfg.TokenFor(cfg.RegistryURL()),
		HTTP:  &http.Client{Timeout: 30 * time.Second},
	}
}

// Download streams the image blob to destPath and returns its sha256 digest
// (verified against the Docker-Content-Digest header when present).
func (c *Client) Download(ref, destPath string) (string, int64, error) {
	u := c.Base + "/" + escapePath(ref)
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("User-Agent", "Socker/"+store.Version)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("socker: cannot reach Socker Hub (%s): %v", c.Base, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return "", 0, fmt.Errorf("socker: image %s not found on Socker Hub — run 'socker search' to browse published images", ref)
	}
	if resp.StatusCode != 200 {
		return "", 0, fmt.Errorf("socker: hub returned HTTP %d for %s", resp.StatusCode, ref)
	}
	want := resp.Header.Get("Docker-Content-Digest")
	out, err := os.Create(destPath + ".tmp")
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), resp.Body)
	out.Close()
	if err != nil {
		os.Remove(destPath + ".tmp")
		return "", 0, fmt.Errorf("socker: download interrupted: %v", err)
	}
	got := "sha256:" + hex.EncodeToString(h.Sum(nil))
	if want != "" && want != got {
		os.Remove(destPath + ".tmp")
		return "", 0, fmt.Errorf("socker: digest mismatch for %s (hub %s, got %s)", ref, want, got)
	}
	if err := os.Rename(destPath+".tmp", destPath); err != nil {
		return "", 0, err
	}
	return got, n, nil
}

// Push uploads an image blob (PUT) using the admin token.
func (c *Client) Push(ref, blobPath string) (int64, string, error) {
	if c.Token == "" {
		return 0, "", fmt.Errorf("socker: push denied — run 'socker login' or set SOCKER_HUB_ADMIN_TOKEN (publisher token is configured on the hub admin)")
	}
	if !ValidName(ref) {
		return 0, "", fmt.Errorf("socker: invalid image name %q for hub (namespace/image:tag, lowercase)", ref)
	}
	f, err := os.Open(blobPath)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	st, _ := f.Stat()
	u := c.Base + "/" + escapePath(ref)
	req, err := http.NewRequest("PUT", u, f)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.ContentLength = st.Size()
	client := &http.Client{Timeout: 0} // no timeout for large uploads
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("socker: cannot reach Socker Hub: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != 201 && resp.StatusCode != 200 {
		return 0, "", fmt.Errorf("socker: hub rejected push of %s: HTTP %d: %s", ref, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	}
	json.Unmarshal(body, &out)
	return out.Size, out.SHA256, nil
}

func (c *Client) Delete(ref string) error {
	if c.Token == "" {
		return fmt.Errorf("socker: delete denied — run 'socker login' or set SOCKER_HUB_ADMIN_TOKEN")
	}
	u := c.Base + "/" + escapePath(ref)
	req, _ := http.NewRequest("DELETE", u, nil)
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return fmt.Errorf("socker: image %s not found on hub", ref)
	}
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("socker: hub returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func (c *Client) Catalog() (*Catalog, error) {
	resp, err := c.HTTP.Get(c.Base + "/v1/catalog")
	if err != nil {
		return nil, fmt.Errorf("socker: cannot reach Socker Hub (%s): %v", c.Base, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("socker: hub returned HTTP %d for catalog", resp.StatusCode)
	}
	var cat Catalog
	if err := json.NewDecoder(resp.Body).Decode(&cat); err != nil {
		return nil, err
	}
	return &cat, nil
}

type Health struct {
	Status  string `json:"status"`
	Service string `json:"service"`
}

func (c *Client) Health() (*Health, error) {
	resp, err := c.HTTP.Get(c.Base + "/health")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var h Health
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		return nil, err
	}
	return &h, nil
}

func escapePath(ref string) string {
	// keep ':' and '/' literal — the hub matches them literally
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) == 2 {
		return url.PathEscape(parts[0]) + "/" + parts[1]
	}
	return url.PathEscape(ref)
}
