package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeGH struct{ body string }

func (f fakeGH) Get(_ context.Context, path string, v any) error {
	if path != "/repos/actions/runner/releases/latest" {
		return errors.New("unexpected path " + path)
	}
	return json.Unmarshal([]byte(f.body), v)
}

// release is the shape GitHub's API gave for v2.338.2 on 2026-11-29.
const release = `{"tag_name":"v2.338.2","draft":false,"prerelease":false,"published_at":"2026-10-26T14:45:12Z","assets":[
 {"name":"actions-runner-linux-arm64-2.338.2.tar.gz","size":140231317,"digest":"sha256:670adb2f268fe21dcbb58b3db0e0aa9d5b3bddfe2c651481336e561ff86de945","browser_download_url":"https://github.com/actions/runner/releases/download/v2.338.2/actions-runner-linux-arm64-2.338.2.tar.gz"},
 {"name":"actions-runner-linux-x64-2.338.2.tar.gz","size":228071396,"digest":"sha256:baebf204307bac6193480852732f0aba2ae97b6c5597c244f4d5558390147c40","browser_download_url":"https://github.com/actions/runner/releases/download/v2.338.2/actions-runner-linux-x64-2.338.2.tar.gz"},
 {"name":"actions-runner-win-x64-2.338.2.zip","size":1,"digest":"sha256:00","browser_download_url":"https://github.com/actions/runner/releases/download/v2.338.2/x.zip"}]}`

func TestLatest(t *testing.T) {
	r, err := Latest(context.Background(), fakeGH{release})
	if err != nil {
		t.Fatal(err)
	}
	if r.Version != "2.338.2" || len(r.Tarballs) != 2 ||
		r.Tarballs["linux-arm64"].SHA256 != "670adb2f268fe21dcbb58b3db0e0aa9d5b3bddfe2c651481336e561ff86de945" {
		t.Fatalf("%+v", r)
	}
	for name, body := range map[string]string{
		"draft":      strings.Replace(release, `"draft":false`, `"draft":true`, 1),
		"prerelease": strings.Replace(release, `"prerelease":false`, `"prerelease":true`, 1),
		"odd tag":    strings.Replace(release, `"tag_name":"v2.338.2"`, `"tag_name":"latest"`, 1),
		"no digest":  strings.Replace(release, `"digest":"sha256:670adb2f268fe21dcbb58b3db0e0aa9d5b3bddfe2c651481336e561ff86de945"`, `"digest":null`, 1),
		"elsewhere":  strings.Replace(release, `https://github.com/actions/runner/releases/download/v2.338.2/actions-runner-linux-arm64`, `https://example.com/actions-runner-linux-arm64`, 1),
	} {
		if _, err := Latest(context.Background(), fakeGH{body}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

const digest = "sha256:6d0b2d80d80f143f77dcb676e50920100bbb547e39e883454d57f45ab8c31300"

func registry(t *testing.T, seen *[]string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seen = append(*seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		switch {
		case r.URL.Path == "/token":
			w.Write([]byte(`{"token":"anon-pull"}`))
		case r.URL.Path == "/v2/actions/actions-runner/manifests/2.338.2" && r.Header.Get("Authorization") == "Bearer anon-pull":
			w.Header().Set("Docker-Content-Digest", digest)
		default:
			w.WriteHeader(404)
		}
	}))
}

func TestImage(t *testing.T) {
	var seen []string
	srv := registry(t, &seen)
	defer srv.Close()
	ref, err := Images{Base: srv.URL, HTTP: srv.Client()}.Image(context.Background(), "2.338.2")
	host := strings.TrimPrefix(srv.URL, "http://")
	if err != nil || ref != host+"/actions/actions-runner:2.338.2@"+digest {
		t.Fatalf("%q %v", ref, err)
	}
	for _, s := range seen {
		if strings.Contains(s, "Bearer") && !strings.HasSuffix(s, "Bearer anon-pull") {
			t.Fatalf("a credential other than the registry's own reached it: %q", s)
		}
	}
	if _, err := (Images{Base: srv.URL, HTTP: srv.Client()}).Image(context.Background(), "2.999.0"); err == nil {
		t.Fatal("a version the registry doesn't have")
	}
	if _, err := (Images{Base: srv.URL}).Image(context.Background(), "latest"); err == nil {
		t.Fatal("a tag that isn't a version")
	}
}

func TestImageRedirectElsewhereRefused(t *testing.T) {
	var otherSeen int
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { otherSeen++ }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
	}))
	defer srv.Close()
	if _, err := (Images{Base: srv.URL}).Image(context.Background(), "2.338.2"); !errors.Is(err, ErrOtherHost) {
		t.Fatalf("%v", err)
	}
	if otherSeen != 0 {
		t.Fatal("the other host was asked")
	}
}

func TestImageBadDigest(t *testing.T) {
	for _, d := range []string{"md5:abc", "sha256:abc", "sha256:" + strings.Repeat("a", 63), "sha256:" + strings.Repeat("a", 65),
		"sha256:" + strings.Repeat("g", 64), "sha256:" + strings.Repeat("A", 64), "sha512:" + strings.Repeat("a", 64),
		"md5:" + strings.Repeat("a", 64), ""} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				w.Write([]byte(`{"token":"t"}`))
				return
			}
			w.Header().Set("Docker-Content-Digest", d)
		}))
		if ref, err := (Images{Base: srv.URL}).Image(context.Background(), "2.338.2"); err == nil {
			t.Errorf("the digest %q accepted: %s", d, ref)
		}
		srv.Close()
	}
}

// The manifest's request, which carries the pull token, isn't followed to
// another host either: that host could answer a digest of its choosing.
func TestManifestRedirectElsewhereRefused(t *testing.T) {
	var otherSeen int
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherSeen++
		w.Header().Set("Docker-Content-Digest", "sha256:"+strings.Repeat("e", 64))
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Write([]byte(`{"token":"t"}`))
			return
		}
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	if ref, err := (Images{Base: srv.URL}).Image(context.Background(), "2.338.2"); !errors.Is(err, ErrOtherHost) {
		t.Fatalf("%q %v", ref, err)
	}
	if otherSeen != 0 {
		t.Fatal("the other host was asked")
	}
}
