// Package runner finds GitHub's newest runner release, and the forms burner
// uses it in: the runner image by its digest for containers, the tarball by its
// SHA-256 for VMs (section 7). It pins nothing: what is newest is asked each
// time.
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Getter is GitHub's API: the github package's Client.
type Getter interface {
	Get(ctx context.Context, path string, v any) error
}

// Release is one runner release.
type Release struct {
	Version   string // 2.338.2
	Published time.Time
	Tarballs  map[string]Asset // by platform: linux-arm64, linux-x64, osx-arm64
}

// Asset is a downloadable file with the digest GitHub's release API gives.
type Asset struct {
	Name, URL string
	SHA256    string // hex
	Size      int64
}

var (
	versionRE = regexp.MustCompile(`^v?(\d+\.\d+\.\d+)$`)
	tarballRE = regexp.MustCompile(`^actions-runner-((?:linux|osx)-(?:arm64|x64))-(\d+\.\d+\.\d+)\.tar\.gz$`)
	digestRE  = regexp.MustCompile(`^sha256:([0-9a-f]{64})$`)
)

// Latest asks GitHub for the newest runner release.
func Latest(ctx context.Context, gh Getter) (Release, error) {
	var r struct {
		TagName     string    `json:"tag_name"`
		Draft       bool      `json:"draft"`
		Prerelease  bool      `json:"prerelease"`
		PublishedAt time.Time `json:"published_at"`
		Assets      []struct {
			Name               string `json:"name"`
			Digest             string `json:"digest"`
			Size               int64  `json:"size"`
			BrowserDownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := gh.Get(ctx, "/repos/actions/runner/releases/latest", &r); err != nil {
		return Release{}, fmt.Errorf("asking GitHub for the newest runner release: %w", err)
	}
	m := versionRE.FindStringSubmatch(r.TagName)
	if m == nil || r.Draft || r.Prerelease {
		return Release{}, fmt.Errorf("GitHub's newest runner release is %q, which isn't a release burner uses", r.TagName)
	}
	rel := Release{Version: m[1], Published: r.PublishedAt, Tarballs: map[string]Asset{}}
	for _, a := range r.Assets {
		t := tarballRE.FindStringSubmatch(a.Name)
		if t == nil || t[2] != rel.Version {
			continue
		}
		d := digestRE.FindStringSubmatch(a.Digest)
		if d == nil {
			return Release{}, fmt.Errorf("GitHub gives no SHA-256 for %s", a.Name)
		}
		if !strings.HasPrefix(a.BrowserDownloadURL, "https://github.com/actions/runner/releases/download/") {
			return Release{}, fmt.Errorf("%s would be downloaded from %q", a.Name, a.BrowserDownloadURL)
		}
		rel.Tarballs[t[1]] = Asset{Name: a.Name, URL: a.BrowserDownloadURL, SHA256: d[1], Size: a.Size}
	}
	if len(rel.Tarballs) == 0 {
		return Release{}, fmt.Errorf("runner %s has no tarball burner can use", rel.Version)
	}
	return rel, nil
}

// Registry is where GitHub publishes the runner image.
const Registry = "https://ghcr.io"

// ImageRepo is the runner image's name in it.
const ImageRepo = "actions/actions-runner"

// Images asks the registry for the digest of the runner image of a version.
// It asks anonymously: no GitHub credential goes to the registry, and it
// follows no redirect to another host.
type Images struct {
	Base string // Registry, or a test server
	HTTP *http.Client
}

// ErrOtherHost is a registry redirect to another host.
var ErrOtherHost = errors.New("the registry redirected to another host")

func (im Images) client() *http.Client {
	hc := http.Client{Timeout: 30 * time.Second}
	if im.HTTP != nil {
		hc = *im.HTTP
	}
	base, _ := url.Parse(im.Base)
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if base == nil || req.URL.Scheme != base.Scheme || req.URL.Host != base.Host {
			return fmt.Errorf("%w (%s)", ErrOtherHost, req.URL.Host)
		}
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		return nil
	}
	return &hc
}

// Image is the runner image of version, as name:version@sha256:digest: the
// digest the registry gives for that tag now. Docker checks what it pulls
// against it, and runs that, whatever the tag later points to.
func (im Images) Image(ctx context.Context, version string) (string, error) {
	if !versionRE.MatchString(version) {
		return "", fmt.Errorf("%q is not a runner version", version)
	}
	base := strings.TrimSuffix(im.Base, "/")
	host := strings.TrimPrefix(strings.TrimPrefix(base, "https://"), "http://")
	c := im.client()
	// An anonymous pull token, from the registry itself.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		base+"/token?scope="+url.QueryEscape("repository:"+ImageRepo+":pull"), nil)
	if err != nil {
		return "", err
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", fmt.Errorf("asking the registry for a pull token: %w", err)
	}
	var tok struct {
		Token string `json:"token"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&tok)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || tok.Token == "" {
		return "", fmt.Errorf("the registry gave no pull token (%d)", resp.StatusCode)
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodHead, base+"/v2/"+ImageRepo+"/manifests/"+version, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok.Token)
	req.Header.Set("Accept", strings.Join([]string{"application/vnd.oci.image.index.v1+json",
		"application/vnd.docker.distribution.manifest.list.v2+json", "application/vnd.oci.image.manifest.v1+json",
		"application/vnd.docker.distribution.manifest.v2+json"}, ", "))
	resp, err = c.Do(req)
	if err != nil {
		return "", fmt.Errorf("asking the registry for runner %s: %w", version, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the registry has no runner image %s (%d)", version, resp.StatusCode)
	}
	d := resp.Header.Get("Docker-Content-Digest")
	if !digestRE.MatchString(d) {
		return "", fmt.Errorf("the registry's digest for runner %s is %q", version, d)
	}
	return host + "/" + ImageRepo + ":" + version + "@" + d, nil
}
