//go:build keychain

// The real macOS keychain, with an item of a throwaway name, removed after:
//
//	go test -tags keychain ./internal/token
package token

import (
	"context"
	"errors"
	"testing"
)

func TestRealKeychain(t *testing.T) {
	s := Store{GOOS: "darwin", Keychain: "burner-test-" + t.Name(), GH: noGH}
	t.Cleanup(func() { s.Remove(context.Background()) })
	if err := s.Set(context.Background(), tok); err != nil {
		t.Fatal(err)
	}
	if got, from, err := s.Get(context.Background()); err != nil || got != tok || from != FromKeychain {
		t.Fatalf("%q %q %v", got, from, err)
	}
	if err := s.Remove(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Get(context.Background()); !errors.Is(err, ErrNone) {
		t.Fatalf("after remove: %v", err)
	}
}
