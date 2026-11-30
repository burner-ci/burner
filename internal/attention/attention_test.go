package attention

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	l.Wait(10 * time.Second)
	l.Raise("sign-in", "GitHub refuses the token still", "burner token set") // already there
	l.Wait(10 * time.Second)
	l.Clear("sign-in")
	l.Wait(10 * time.Second)
	l.Clear("sign-in") // gone already
	l.Wait(10 * time.Second)
	b, _ := os.ReadFile(out)
	calls := strings.Split(strings.TrimSpace(string(b)), "---")
	if len(calls) != 3 { // two calls and the trailing separator's empty part
		t.Fatalf("%d calls:\n%s", len(calls)-1, b)
	}
	if !strings.Contains(calls[0], "BURNER_ATTENTION=appeared") || !strings.Contains(calls[0], "BURNER_ATTENTION_CAUSE=GitHub refuses the token") ||
		!strings.Contains(calls[0], "BURNER_ATTENTION_KEY=sign-in") || !strings.Contains(calls[0], "BURNER_ATTENTION_REMEDY=burner token set") ||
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

// The command's runs come in order, one at a time; and one that leaves a
// child holding its output doesn't hold burner.
func TestCommandInOrder(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "calls")
	script := filepath.Join(dir, "notify")
	os.WriteFile(script, []byte("#!/bin/sh\n[ \"$BURNER_ATTENTION\" = appeared ] && sleep 0.3\necho $BURNER_ATTENTION >> '"+out+"'\n(sleep 30 &)\n"), 0o755)
	l := New([]string{script}, nil)
	l.Raise("k", "c", "r")
	l.Clear("k")
	start := time.Now()
	l.Wait(20 * time.Second)
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("held %s by a child of the command", d)
	}
	b, _ := os.ReadFile(out)
	if string(b) != "appeared\ncleared\n" {
		t.Fatalf("%q", b)
	}
}
