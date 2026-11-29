package github

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Get takes an absolute path of the API: one that would make another host is
// refused before anything is sent. The base is GitHub's own, with no port: a
// port would make some of these fail to parse whatever the check does.
func TestGetStaysOnTheAPI(t *testing.T) {
	var sent []string
	c := &Client{Base: API, HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sent = append(sent, r.URL.String())
		return &http.Response{StatusCode: 404, Body: http.NoBody, Header: http.Header{}, Request: r}, nil
	})}, Token: func(context.Context) (string, error) { return "tok", nil }}
	for _, p := range []string{"@evil.example/x", "//evil.example/x", "x", ".evil.example/x", ":8443/x", ""} {
		var v any
		if err := c.Get(context.Background(), p, &v); err == nil {
			t.Errorf("%q: no error", p)
		}
	}
	if len(sent) != 0 {
		t.Fatalf("sent: %v", sent)
	}
	var v any
	if err := c.Get(context.Background(), "/repos/o/r", &v); !errors.Is(err, ErrNotFound) || len(sent) != 1 || sent[0] != API+"/repos/o/r" {
		t.Fatalf("a path of the API: %v %v", err, sent)
	}
}
