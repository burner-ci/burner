package policy

import (
	"errors"
	"strings"
	"testing"

	"github.com/burner-ci/burner/internal/forge"
)

func TestAdmit(t *testing.T) {
	repo := forge.Repo{Owner: "octo", Name: "demo"}
	private := forge.RepoInfo{Repo: repo, Visibility: forge.Private, Admin: true, ActionsEnabled: true}
	public := forge.RepoInfo{Repo: repo, Visibility: forge.Public, Admin: true, ActionsEnabled: true,
		ApprovalForAllOutside: true, ApprovalSetting: "all_external_contributors"}
	loose := public
	loose.ApprovalForAllOutside, loose.ApprovalSetting = false, "first_time_contributors"
	notAdmin := private
	notAdmin.Admin = false
	archived := private
	archived.Archived = true
	internal := private
	internal.Visibility = forge.Internal
	noActions := private
	noActions.ActionsEnabled = false

	cases := []struct {
		name   string
		info   forge.RepoInfo
		optIn  bool
		refuse string // part of the reason; "" admits
		note   string // part of a note
	}{
		{"private", private, false, "", ""},
		{"private with opt-in", private, true, "", "if it turns public"},
		{"public without opt-in", public, false, "it is public", ""},
		{"public, opt-in, approval for all", public, true, "", "approving one runs it here"},
		{"public, opt-in, approval for some", loose, true, `"first_time_contributors"`, ""},
		{"public, no opt-in, loose", loose, false, "it is public", ""},
		{"not admin", notAdmin, false, "administer", ""},
		{"archived", archived, false, "archived", ""},
		{"internal", internal, true, "internal", ""},
		{"actions off", noActions, false, "", "turned off"},
	}
	for _, c := range cases {
		notes, err := Admit(c.info, c.optIn)
		if c.refuse != "" {
			var r *Refusal
			if !errors.As(err, &r) || !strings.Contains(r.Reason, c.refuse) || r.Repo != repo {
				t.Errorf("%s: want refusal %q, got %v", c.name, c.refuse, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: refused: %v", c.name, err)
			continue
		}
		if c.note != "" && !strings.Contains(strings.Join(notes, " "), c.note) {
			t.Errorf("%s: notes %q lack %q", c.name, notes, c.note)
		}
		if c.note == "" && len(notes) > 0 {
			t.Errorf("%s: unexpected notes %q", c.name, notes)
		}
	}
}

// Before a job: the name must still be the repository added.
func TestAdmitServed(t *testing.T) {
	info := forge.RepoInfo{ID: 42, Repo: forge.Repo{Owner: "octo", Name: "demo"}, Visibility: forge.Private, Admin: true,
		ActionsEnabled: true}
	if _, err := AdmitServed(info, 42, false); err != nil {
		t.Fatal(err)
	}
	var r *Refusal
	if _, err := AdmitServed(info, 41, false); !errors.As(err, &r) || !strings.Contains(r.Reason, "another repository") {
		t.Fatalf("a name taken by another repository: %v", err)
	}
	pub := info
	pub.Visibility = forge.Public
	if _, err := AdmitServed(pub, 42, false); err == nil {
		t.Fatal("the same repo, now public, without the opt-in")
	}
}
