package github

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Get takes an absolute path of the API: one that would make another host is
// refused before the token is attached.
func TestGetStaysOnTheAPI(t *testing.T) {
	var asked int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		w.WriteHeader(404)
	}))
	defer srv.Close()
	c := &Client{Base: srv.URL, HTTP: srv.Client(), Token: func(context.Context) (string, error) { return "tok", nil }}
	for _, p := range []string{"@evil.example/x", "//evil.example/x", "x", ".evil.example/x", ""} {
		var v any
		if err := c.Get(context.Background(), p, &v); err == nil || asked != 0 {
			t.Errorf("%q asked: %v", p, err)
		}
	}
	var v any
	if err := c.Get(context.Background(), "/repos/o/r", &v); !errors.Is(err, ErrNotFound) || asked != 1 {
		t.Fatalf("a path of the API: %v", err)
	}
}
