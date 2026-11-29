// Package forge has what burner needs to know of a repository on a forge,
// whichever forge it is.
package forge

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// Repo names a repository as owner/name. Forges compare names in any case.
type Repo struct {
	Owner, Name string
}

func (r Repo) String() string { return r.Owner + "/" + r.Name }

// Equal compares two names as the forge does: in any case.
func (r Repo) Equal(o Repo) bool {
	return strings.EqualFold(r.Owner, o.Owner) && strings.EqualFold(r.Name, o.Name)
}

var (
	// Owners are letters, digits and hyphens; Enterprise Managed Users add an
	// underscore and a short code (name_shortcode).
	ownerRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9_-]{0,98}[A-Za-z0-9])?$`)
	nameRE  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

// ParseRepo reads owner/name.
func ParseRepo(s string) (Repo, error) {
	owner, name, ok := strings.Cut(s, "/")
	if !ok || !ownerRE.MatchString(owner) || !nameRE.MatchString(name) || name == "." || name == ".." {
		return Repo{}, fmt.Errorf("%q is not a repository name of the form owner/name", s)
	}
	return Repo{Owner: owner, Name: name}, nil
}

// ErrNotGitHub is a remote that doesn't point to github.com.
var ErrNotGitHub = errors.New("the remote is not on github.com")

// ParseGitHubRemote reads a git remote URL of a github.com repository: https,
// ssh, or the scp-like git@github.com:owner/name form.
func ParseGitHubRemote(remote string) (Repo, error) {
	remote = strings.TrimSpace(remote)
	var host, path string
	if u, err := url.Parse(remote); err == nil && u.Scheme != "" && u.Host != "" {
		host, path = u.Hostname(), u.Path
	} else if at, rest, ok := strings.Cut(remote, "@"); ok && !strings.Contains(at, "/") {
		h, p, ok := strings.Cut(rest, ":")
		if !ok {
			return Repo{}, fmt.Errorf("can't read the remote %q", remote)
		}
		host, path = h, p
	} else {
		return Repo{}, fmt.Errorf("can't read the remote %q", remote)
	}
	if !strings.EqualFold(host, "github.com") {
		return Repo{}, fmt.Errorf("%w (%s)", ErrNotGitHub, host)
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	return ParseRepo(path)
}

// Visibility of a repository.
const (
	Private  = "private"
	Public   = "public"
	Internal = "internal" // visible to the members of an enterprise
)

// RepoInfo is what a forge says of a repository.
type RepoInfo struct {
	// ID is the forge's numeric ID: what identifies the repository, through
	// renames and transfers. A name can later belong to another repository.
	ID         int64
	Repo       Repo   // as the forge spells it (after a rename, the new name)
	Visibility string // Private, Public or Internal
	Admin      bool   // burner's credential administers it: it can register runners
	Archived   bool
	// ActionsEnabled: the repo runs workflows at all.
	ActionsEnabled bool
	// For a public repo: whether a workflow run from any outside contributor
	// waits for a maintainer's approval, and the forge's own name for the
	// setting it has, for messages.
	ApprovalForAllOutside bool
	ApprovalSetting       string
}

// ErrNoRepo is a repository that doesn't exist, or that the credential can't see.
var ErrNoRepo = errors.New("no such repository, or the credential can't see it")
