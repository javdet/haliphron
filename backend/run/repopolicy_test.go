package run

import (
	"testing"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

func TestTwoSpellingsOfOneRepositoryAreComparedAsOne(t *testing.T) {
	for _, raw := range []string{
		"https://github.com/acme/app",
		"https://GitHub.com/Acme/App",
		"https://github.com/acme/app.git",
		"https://github.com/acme/app/",
		"https://github.com:443/acme/app",
		"  https://github.com/acme/app  ",
	} {
		got, err := CanonicalRepo(raw)
		if err != nil || got != "github.com/acme/app" {
			t.Errorf("CanonicalRepo(%q) = %q, %v; want github.com/acme/app", raw, got, err)
		}
	}
}

func TestARepositoryURLThatCouldMeanSomethingElseIsRefusedNotRepaired(t *testing.T) {
	for _, raw := range []string{
		"",
		"http://github.com/acme/app",
		"git@github.com:acme/app.git",
		"ssh://git@github.com/acme/app",
		"file:///srv/git/acme/app",
		"ext::sh -c touch% /tmp/x",
		"github.com/acme/app",
		"https://user:pass@github.com/acme/app",
		"https://github.com@evil.example/acme/app",
		"https://github.com/acme/../evil/app",
		"https://github.com/acme/./app",
		"https://github.com/acme//app",
		"https://github.com/acme/%2e%2e/evil",
		"https://github.com/acme/app?x=1",
		"https://github.com/acme/app#frag",
		"https://github.com/acme\\app",
		"https://github.com/acme",
		"https://github.com/",
		"https://github..com/acme/app",
		"https://-github.com/acme/app",
		"https://github.com/acme/.git",
		"https://github.com/ac me/app",
	} {
		if got, err := CanonicalRepo(raw); err == nil {
			t.Errorf("CanonicalRepo(%q) = %q, want a refusal", raw, got)
		}
	}
}

func TestAnEntryNamesAnOwnerOrARepositoryWithOrWithoutTheScheme(t *testing.T) {
	cases := map[string]string{
		"github.com/acme":                     "github.com/acme",
		"https://github.com/Acme":             "github.com/acme",
		"https://github.com/acme/app.git":     "github.com/acme/app",
		"gitlab.example.com:8443/group/sub/":  "gitlab.example.com:8443/group/sub",
		" gitlab.example.com/group/sub/proj ": "gitlab.example.com/group/sub/proj",
	}
	for raw, want := range cases {
		got, err := AllowedRepoEntry(raw)
		if err != nil || got != want {
			t.Errorf("AllowedRepoEntry(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{"", "github.com", "https://github.com/", "http://github.com/acme",
		"ssh://github.com/acme", "github.com/acme/../evil", "github.com/*", "github.com/acme?x"} {
		if got, err := AllowedRepoEntry(raw); err == nil {
			t.Errorf("AllowedRepoEntry(%q) = %q, want a refusal", raw, got)
		}
	}
}

func TestAnEntryCoversWhatIsUnderItByWholeSegments(t *testing.T) {
	p := RepoPolicy{Enabled: true, Allowed: []string{"github.com/acme", "gitlab.example.com/platform/api"}}
	allowed := []string{
		"https://github.com/acme/app",
		"https://github.com/ACME/App.git",
		"https://gitlab.example.com/platform/api",
		"https://gitlab.example.com/platform/api/client",
	}
	for _, raw := range allowed {
		if !p.Allows(raw) {
			t.Errorf("%s is refused; it is under an entry", raw)
		}
	}
	refused := []string{
		"https://github.com/acme-evil/app",
		"https://github.com/evil/acme",
		"https://github.com.evil.example/acme/app",
		"https://evil.example/github.com/acme/app",
		"https://gitlab.example.com/platform/api-v2",
		"https://gitlab.example.com/platform/other",
		"https://github.com/acme/../evil/app",
		"http://github.com/acme/app",
		"git@github.com:acme/app.git",
	}
	for _, raw := range refused {
		if p.Allows(raw) {
			t.Errorf("%s is allowed; no entry covers it", raw)
		}
	}
}

func TestWithTheListOffEveryRepositoryIsAllowed(t *testing.T) {
	p := RepoPolicy{}
	for _, raw := range []string{"https://github.com/anyone/anything", "git@github.com:acme/app.git"} {
		if !p.Allows(raw) || p.Check("repo", raw) != nil {
			t.Errorf("%s is refused with the list off", raw)
		}
	}
}

func TestEveryRepositoryOfASpecIsChecked(t *testing.T) {
	p := RepoPolicy{Enabled: true, Allowed: []string{"github.com/acme"}}
	spec := runv1.RenderedRunSpec{
		Repo: runv1.RepoSpec{URL: "https://github.com/acme/app"},
		ExtraRepos: []runv1.ExtraRepoSpec{
			{URL: "https://github.com/acme/lib", Path: "lib"},
			{URL: "https://github.com/evil/payload", Path: "payload"},
		},
	}
	refusedOn(t, p.CheckSpec(spec), "repos[2].url", "not on this installation's list")

	spec.ExtraRepos = spec.ExtraRepos[:1]
	if err := p.CheckSpec(spec); err != nil {
		t.Errorf("a spec within the list is refused: %v", err)
	}
	spec.Repo.URL = "https://github.com/evil/app"
	refusedOn(t, p.CheckSpec(spec), "repo", "")

	if err := p.CheckSpec(runv1.RenderedRunSpec{}); err != nil {
		t.Errorf("a run without a repository is refused: %v", err)
	}
}

func TestTheListIsCheckedEntryByEntryAndDeduplicated(t *testing.T) {
	got, err := NormalizeAllowedRepos("allowed", []string{"github.com/acme", "https://GitHub.com/acme/", "github.com/b"})
	if err != nil || len(got) != 2 || got[0] != "github.com/acme" || got[1] != "github.com/b" {
		t.Errorf("NormalizeAllowedRepos = %v, %v", got, err)
	}
	_, err = NormalizeAllowedRepos("allowed", []string{"github.com/acme", "github.com"})
	refusedOn(t, err, "allowed[1]", "host only")
}
