package attention

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The command runs once when an item appears and once when it clears, with
// the item's words and an explicit, short environment: none of burner's.
func TestCommandOncePerChange(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "calls")
	script := filepath.Join(dir, "notify")
	os.WriteFile(script, []byte("#!/bin/sh\nenv | sort >> '"+out+"'\necho --- >> '"+out+"'\n"), 0o755)
	t.Setenv("GH_TOKEN", "ghp_secret_do_not_pass")
	t.Setenv("BURNER_SOMETHING", "do-not-pass")
	l := New([]string{script}, nil)
	l.Raise("sign-in", "GitHub refuses the token", "burner token set")
	l.Wait()
	l.Raise("sign-in", "GitHub refuses the token still", "burner token set") // already there
	l.Wait()
	l.Clear("sign-in")
	l.Wait()
	l.Clear("sign-in") // gone already
	l.Wait()
	b, _ := os.ReadFile(out)
	calls := strings.Split(strings.TrimSpace(string(b)), "---")
	if len(calls) != 3 { // two calls and the trailing separator's empty part
		t.Fatalf("%d calls:\n%s", len(calls)-1, b)
	}
	if !strings.Contains(calls[0], "BURNER_ATTENTION=appeared") || !strings.Contains(calls[0], "BURNER_ATTENTION_CAUSE=GitHub refuses the token") ||
		!strings.Contains(calls[1], "BURNER_ATTENTION=cleared") {
		t.Fatalf("%s", b)
	}
	if strings.Contains(string(b), "do-not-pass") || strings.Contains(string(b), "ghp_") {
		t.Fatalf("the command got burner's environment:\n%s", b)
	}
	for _, kv := range strings.Split(calls[0], "\n") {
		k, _, _ := strings.Cut(strings.TrimSpace(kv), "=")
		switch k {
		case "", "PATH", "HOME", "PWD", "SHLVL", "_", "BURNER_ATTENTION", "BURNER_ATTENTION_KEY", "BURNER_ATTENTION_CAUSE", "BURNER_ATTENTION_REMEDY", "OLDPWD":
		default:
			t.Errorf("the command got %s", k)
		}
	}
}

func TestItems(t *testing.T) {
	l := New(nil, nil)
	l.Raise("a", "x", "y")
	l.Raise("refused:octo/demo", "x", "y")
	l.Raise("refused:octo/other", "x", "y")
	l.ClearPrefix("refused:", "refused:octo/other")
	var keys []string
	for _, it := range l.Items() {
		keys = append(keys, it.Key)
	}
	if strings.Join(keys, ",") != "a,refused:octo/other" {
		t.Fatal(keys)
	}
}
