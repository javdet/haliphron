package v1

import "testing"

const (
	sha1Ref   = "7c3f1a9b2d4e5f60718293a4b5c6d7e8f9012345"
	sha256Ref = "7c3f1a9b2d4e5f60718293a4b5c6d7e8f90123457c3f1a9b2d4e5f60718293a4"
)

func TestAFullCommitSHAIsAMarketplaceRefAndComesBackInLowerCase(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{sha1Ref, sha1Ref},
		{sha256Ref, sha256Ref},
		{"  7C3F1A9B2D4E5F60718293A4B5C6D7E8F9012345 ", sha1Ref},
	} {
		got, err := PluginRef(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("PluginRef(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
		if !IsCommitSHA(got) {
			t.Errorf("%q was not recognised as a commit", got)
		}
	}
}

func TestOnlyAFullObjectNameIsACommitSHA(t *testing.T) {
	// An abbreviated SHA cannot be fetched and reads the same as a branch
	// name, so it stays a branch-or-tag name. Each of these is still a
	// usable ref; none of them pins a commit.
	for _, ref := range []string{
		"main", "v1.2.0", "release/2026", "deadbeef", "7c3f1a9",
		sha1Ref[:39], sha1Ref + "6", sha256Ref[:63],
		"g" + sha1Ref[1:],
	} {
		got, err := PluginRef(ref)
		if err != nil {
			t.Errorf("PluginRef(%q): %v", ref, err)
			continue
		}
		if IsCommitSHA(got) {
			t.Errorf("%q was taken for a commit", ref)
		}
	}
}

func TestARolePinnedToACommitValidatesAndKeepsThePin(t *testing.T) {
	spec := PluginSpec{
		Marketplaces: []PluginMarketplace{{Name: "playneta", URL: "playneta/claude-plugin", Ref: sha1Ref}},
		Enabled:      []string{"infra@playneta"},
	}
	if field, err := ValidatePluginSpec(&spec); err != nil {
		t.Fatalf("%s: %v", field, err)
	}
	if spec.Marketplaces[0].Ref != sha1Ref {
		t.Errorf("the ref became %q", spec.Marketplaces[0].Ref)
	}
}
