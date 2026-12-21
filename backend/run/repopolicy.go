package run

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// The installation's list of allowed repositories.
//
// Whoever may start a run names its repository, and the repository is what
// the agent works in: its CLAUDE.md, its skills, its hooks, its prompt
// injection. Without a list, a stolen runs:write token points an agent, with a
// role's secrets and the installation's git credential, at code of the thief's
// choosing. With one, a run may name only repositories under an entry an admin
// saved.
//
// Off by default, and then nothing here is consulted. When it is on, the rules
// are deliberately narrow, because a match that can be talked into another
// answer is no list at all:
//
//   - only https, with a host and a path, and nothing else in the URL: no
//     credentials, no query, no fragment, no percent-encoding, no backslash;
//   - a path is whole segments of letters, digits, '.', '_' and '-', none of
//     them empty, "." or "..";
//   - two spellings of one repository are one: the host and the path are
//     case-folded (GitHub and GitLab route without regard to case), a trailing
//     slash and ".git" are dropped, and port 443 is no port;
//   - an entry covers itself and what is under it by whole segments, so
//     github.com/acme covers github.com/acme/app and not github.com/acme-evil.
//
// Anything else is refused, never repaired, as artifact keys are.

// RepoPolicy is the list in force.
type RepoPolicy struct {
	// Enabled turns the list on. Off, every repository is allowed, as before
	// the list existed.
	Enabled bool
	// Allowed are the entries, each as AllowedRepoEntry returns it.
	Allowed []string
}

// MaxAllowedRepoEntries bounds the list, as the column's CHECK does.
const MaxAllowedRepoEntries = 1000

var (
	// One segment of a repository path. A leading dot is allowed: GitHub's
	// `.github` repository is a real one.
	repoSegmentPattern = regexp.MustCompile(`^[a-z0-9._-]+$`)
	// A host as it is compared: case-folded, optionally with a port, starting
	// and ending with a letter or a digit.
	repoHostPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?$`)
)

// CanonicalRepo is a repository URL as the list compares it: host/owner/repo,
// case-folded, or an error saying why the URL cannot be compared at all.
func CanonicalRepo(raw string) (string, error) {
	return canonicalRepo(strings.TrimSpace(raw), 2)
}

// AllowedRepoEntry checks one entry of the list and returns it as it is
// stored: host/path, case-folded. The scheme may be written or left out, and
// must be https if written. An entry names at least an owner: a bare host would
// allow every repository on it, which on a public forge is no list.
func AllowedRepoEntry(raw string) (string, error) {
	entry := strings.TrimSpace(raw)
	if entry == "" {
		return "", fmt.Errorf("an entry is empty")
	}
	if !strings.Contains(entry, "://") {
		entry = "https://" + entry
	}
	return canonicalRepo(entry, 1)
}

func canonicalRepo(raw string, minSegments int) (string, error) {
	switch {
	case raw == "":
		return "", fmt.Errorf("no repository URL")
	case len(raw) > 2048:
		return "", fmt.Errorf("the URL is longer than 2048 characters")
	case strings.ContainsAny(raw, " \t\r\n\\%?#@"):
		return "", fmt.Errorf("%q carries characters a compared URL may not: whitespace, \\, %%, ?, # or @", raw)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%q is not a URL", raw)
	}
	if parsed.Scheme != "https" || parsed.Opaque != "" || parsed.User != nil {
		return "", fmt.Errorf("%q is not an https:// URL", raw)
	}

	host := strings.ToLower(parsed.Host)
	host = strings.TrimSuffix(host, ":443")
	if !repoHostPattern.MatchString(host) || strings.Contains(host, "..") {
		return "", fmt.Errorf("%q names no usable host", raw)
	}

	path := strings.TrimPrefix(parsed.Path, "/")
	path = strings.TrimSuffix(path, "/")
	segments := strings.Split(strings.ToLower(path), "/")
	if path == "" {
		segments = nil
	}
	if n := len(segments); n > 0 {
		segments[n-1] = strings.TrimSuffix(segments[n-1], ".git")
	}
	for _, segment := range segments {
		if segment == "" || segment == "." || segment == ".." || !repoSegmentPattern.MatchString(segment) {
			return "", fmt.Errorf("%q has a path segment that is empty, a dot segment, "+
				"or not letters, digits, '.', '_' and '-'", raw)
		}
	}
	if len(segments) < minSegments {
		if minSegments == 1 {
			return "", fmt.Errorf("%q names a host only; name an owner or a repository on it", raw)
		}
		return "", fmt.Errorf("%q names no repository: the path is host/owner/repo", raw)
	}
	return host + "/" + strings.Join(segments, "/"), nil
}

// NormalizeAllowedRepos checks a whole list and returns its entries checked,
// deduplicated and in order. field is the request field the list came in.
func NormalizeAllowedRepos(field string, entries []string) ([]string, error) {
	if len(entries) > MaxAllowedRepoEntries {
		return nil, invalid(field, "at most %d entries", MaxAllowedRepoEntries)
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(entries))
	for i, raw := range entries {
		entry, err := AllowedRepoEntry(raw)
		if err != nil {
			return nil, invalid(fmt.Sprintf("%s[%d]", field, i), "%s", err)
		}
		if !seen[entry] {
			seen[entry] = true
			out = append(out, entry)
		}
	}
	return out, nil
}

// Allows reports whether the list allows a repository. With the list off,
// every repository is allowed.
func (p RepoPolicy) Allows(raw string) bool {
	if !p.Enabled {
		return true
	}
	key, err := CanonicalRepo(raw)
	if err != nil {
		return false
	}
	for _, entry := range p.Allowed {
		if key == entry || strings.HasPrefix(key, entry+"/") {
			return true
		}
	}
	return false
}

// Check refuses a repository the list does not allow, naming the field it
// came in. The refusal names the repository and not the list: a caller holding
// a stolen token is not told where it could go instead.
func (p RepoPolicy) Check(field, raw string) error {
	if !p.Enabled {
		return nil
	}
	if _, err := CanonicalRepo(raw); err != nil {
		return invalid(field, "%s; this installation allows only listed repositories, "+
			"named as https://host/owner/repo", err)
	}
	if !p.Allows(raw) {
		return invalid(field, "%s is not on this installation's list of allowed repositories", strings.TrimSpace(raw))
	}
	return nil
}

// CheckSpec applies the list to every repository a rendered spec clones: the
// working one and its extras. A spec without a repository has nothing to check.
func (p RepoPolicy) CheckSpec(spec runv1.RenderedRunSpec) error {
	if !p.Enabled || spec.Repo.URL == "" {
		return nil
	}
	if err := p.Check("repo", spec.Repo.URL); err != nil {
		return err
	}
	for i, extra := range spec.ExtraRepos {
		if err := p.Check(fmt.Sprintf("repos[%d].url", i+1), extra.URL); err != nil {
			return err
		}
	}
	return nil
}
