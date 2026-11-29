// Package policy says whether burner may serve a repository. It is asked when
// a repository is added, and again before each of its jobs, since a repository
// can turn public or loosen its settings at any time.
package policy

import (
	"fmt"

	"github.com/burner-ci/burner/internal/forge"
)

// Refusal is a repository burner won't serve, with the reason and the remedy in
// words for the user.
type Refusal struct {
	Repo   forge.Repo
	Reason string
	Remedy string
}

func (r *Refusal) Error() string {
	if r.Remedy == "" {
		return fmt.Sprintf("%s is not served: %s", r.Repo, r.Reason)
	}
	return fmt.Sprintf("%s is not served: %s. %s", r.Repo, r.Reason, r.Remedy)
}

// Admit decides on a repository. publicOptIn is whether it was added with
// --public. notes are things the user should know even when it is admitted.
func Admit(info forge.RepoInfo, publicOptIn bool) (notes []string, err error) {
	refuse := func(reason, remedy string) ([]string, error) {
		return nil, &Refusal{Repo: info.Repo, Reason: reason, Remedy: remedy}
	}
	if !info.Admin {
		return refuse("burner's GitHub sign-in doesn't administer it, and only an administrator can register runners",
			"Sign gh in as an account with admin rights on it.")
	}
	if info.Archived {
		return refuse("it is archived and runs no workflows", "")
	}
	switch info.Visibility {
	case forge.Private:
		if publicOptIn {
			notes = append(notes, "Added with --public: if it turns public, it stays served for as long as it "+
				"requires approval for workflow runs from all outside contributors.")
		}
	case forge.Public:
		if !publicOptIn {
			return refuse("it is public, and anyone who can open a pull request in a public repo can ask for a job",
				"To serve it anyway, run 'burner add --public'. Its workflow runs from outside contributors must "+
					"then all wait for a maintainer's approval, and approving one runs it on this machine.")
		}
		if !info.ApprovalForAllOutside {
			return refuse(fmt.Sprintf("it is public and its workflow runs from outside contributors don't all wait "+
				"for approval (its setting is %q)", info.ApprovalSetting),
				"In the repo's Settings, Actions, General, choose \"Require approval for all external "+
					"contributors\"; burner checks again before each job.")
		}
		notes = append(notes, "It is public. Workflow runs from outside contributors wait for a maintainer's "+
			"approval: approving one runs it here. Workflows triggered without that approval, such as "+
			"pull_request_target, run here too.")
	case forge.Internal:
		return refuse("it is an internal repository of an enterprise, which burner doesn't serve yet", "")
	default:
		return refuse(fmt.Sprintf("its visibility %q is unknown", info.Visibility), "")
	}
	if !info.ActionsEnabled {
		notes = append(notes, "GitHub Actions is turned off for it: no job comes until it is turned on.")
	}
	return notes, nil
}

// AdmitServed decides on a repository already served here, before one of its
// jobs: the name it is served under must still be the repository with the ID
// stored at add. A name that now belongs to another repository (the one served
// was renamed or deleted, and another took the name) is refused, whatever that
// one's settings.
func AdmitServed(info forge.RepoInfo, servedID int64, publicOptIn bool) ([]string, error) {
	if info.ID != servedID {
		return nil, &Refusal{Repo: info.Repo,
			Reason: fmt.Sprintf("the name now belongs to another repository (ID %d, not %d, the one added)", info.ID, servedID),
			Remedy: "If the repository served was renamed, add it under its new name; to serve the new one, remove the " +
				"entry and add it again."}
	}
	return Admit(info, publicOptIn)
}
