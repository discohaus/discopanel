package minecraft

import "testing"

func TestVersionSatisfies(t *testing.T) {
	cases := []struct {
		version, rng, dialect string
		want                  bool
	}{
		{"1.2.3", "", "", true},
		{"", "[1.0,)", "", true},
		{"43.2.0", "[43,)", "", true},
		{"42.9.9", "[43,)", "", false},
		{"1.5", "[1.0,2.0)", "", true},
		{"2.0", "[1.0,2.0)", "", false},
		{"2.0", "[1.0,2.0]", "", true},
		{"1.0", "(1.0,2.0)", "", false},
		{"0.9", "(,1.0]", "", true},
		{"1.0", "[1.0]", "", true},
		{"1.5", "[1.0]", "", false},
		{"3.5", "[1,2),[3,4)", "", true},
		{"2.5", "[1,2),[3,4)", "", false},
		{"0.5.1", ">=0.4.0", "fabric", true},
		{"0.3.9", ">=0.4.0", "fabric", false},
		{"1.20.1", "1.20.x", "fabric", true},
		{"1.21", "1.20.x", "fabric", false},
		{"1.20.4", ">=1.20 <1.21", "fabric", true},
		{"1.21", ">=1.20 <1.21", "fabric", false},
		{"2.1.0", "^2.0.0", "fabric", true},
		{"3.0.0", "^2.0.0", "fabric", false},
		{"1.2.9", "~1.2.3", "fabric", true},
		{"1.3.0", "~1.2.3", "fabric", false},
		{"1.20.1", "1.19.2 || 1.20.1", "fabric", true},
		{"1.18", "1.19.2 || 1.20.1", "fabric", false},
		// Bare Maven versions act as soft recommendations
		{"2.0.9", "2.0.0-beta.17", "neoforge", true},
		{"2.0.9", "2.0.0-beta.17", "fabric", false},
		// Unparseable ranges default to satisfied
		{"1.0", "[broken", "", true},
	}
	for _, tc := range cases {
		if got := VersionSatisfies(tc.version, tc.rng, tc.dialect); got != tc.want {
			t.Errorf("VersionSatisfies(%q, %q, %q) = %v, want %v", tc.version, tc.rng, tc.dialect, got, tc.want)
		}
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.2", "1.2.0", 0},
		{"1.10", "1.9", 1},
		{"1.2.3-beta", "1.2.3", -1},
		{"1.2.3+build5", "1.2.3", 0},
		// Letter suffixes split into separate segments
		{"1.11.2b", "1.11.2", 1},
		{"1.11.2b", "1.11.3", -1},
		{"1.21z", "1.21.1", -1},
	}
	for _, tc := range cases {
		if got := CompareVersions(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestSolveDepsCore(t *testing.T) {
	metas := []ModJarMeta{
		{
			FileName: "alpha.jar",
			Mods:     []ModInfo{{ID: "alpha", Version: "1.0", Declared: true, Dialect: "fabric"}},
			Deps: []ModDep{
				{Owner: "alpha", ID: "beta", Mandatory: true, Dialect: "fabric"},
				{Owner: "alpha", ID: "gamma", Range: ">=2.0", Mandatory: true, Dialect: "fabric"},
				{Owner: "alpha", ID: "minecraft", Range: "1.20.x", Mandatory: true, Dialect: "fabric"},
				{Owner: "alpha", ID: "fabricloader", Mandatory: true, Dialect: "fabric"},
				{Owner: "alpha", ID: "optional_thing", Mandatory: false, Dialect: "fabric"},
				{Owner: "alpha", ID: "clientside", Mandatory: true, Side: "client", Dialect: "fabric"},
			},
		},
		{FileName: "gamma.jar", Mods: []ModInfo{{ID: "gamma", Version: "1.5", Declared: true, Dialect: "fabric"}}},
	}
	issues := SolveDeps(metas, []string{"fabric"})
	if !hasIssue(issues, DepMissing, "alpha", "beta") || !hasIssue(issues, DepVersion, "alpha", "gamma") || len(issues) != 2 {
		t.Fatalf("unexpected issues: %+v", issues)
	}
	if got := SolveDeps(metas, nil); len(got) != 0 {
		t.Fatalf("unscoped solve must return empty, got %+v", got)
	}
}

func TestSolveDepsDialectsDuplicatesAndBreaks(t *testing.T) {
	// Inactive dialects are ignored while forge fallback applies
	universal := []ModJarMeta{
		{
			FileName: "universal.jar",
			Mods: []ModInfo{
				{ID: "uni", Version: "1.0", Declared: true, Dialect: "fabric"},
				{ID: "uni", Version: "1.0", Declared: true, Dialect: "neoforge"},
			},
			Deps: []ModDep{{Owner: "uni", ID: "fabric", Range: "*", Mandatory: true, Dialect: "fabric"}},
		},
		{
			FileName: "legacy.jar",
			Mods:     []ModInfo{{ID: "legacy", Version: "1.0", Declared: true, Dialect: "forge"}},
			Deps:     []ModDep{{Owner: "legacy", ID: "somelib", Mandatory: true, Dialect: "forge"}},
		},
	}
	if issues := SolveDeps(universal, []string{"neoforge", "forge"}); !hasIssue(issues, DepMissing, "legacy", "somelib") || len(issues) != 1 {
		t.Fatalf("dialect filtering failed: %+v", issues)
	}

	// Duplicates keep newer jar first and ignore nested jars
	dups := []ModJarMeta{
		{FileName: "libv1.jar", Mods: []ModInfo{{ID: "somelib", Version: "1.0", Declared: true, Dialect: "fabric"}}},
		{FileName: "libv2.jar", Mods: []ModInfo{{ID: "somelib", Version: "2.0", Declared: true, Dialect: "fabric"}, {ID: "somelib", Version: "2.0", Declared: true}}},
		{FileName: "bundle.jar", Mods: []ModInfo{{ID: "bundle", Version: "1.0", Declared: true, Dialect: "fabric"}, {ID: "somelib", Version: "1.5", Dialect: "fabric"}}},
		{FileName: "hater.jar", Mods: []ModInfo{{ID: "hater", Version: "1.0", Declared: true, Dialect: "fabric"}}, Deps: []ModDep{{Owner: "hater", ID: "somelib", Range: "<2.0", Breaks: true, Dialect: "fabric"}}},
	}
	issues := SolveDeps(dups, []string{"fabric"})
	if !hasIssue(issues, DepBreaks, "hater", "somelib") {
		t.Fatalf("expected breaks issue, got %+v", issues)
	}
	foundDup := false
	for _, issue := range issues {
		if issue.Kind == DepDuplicate && issue.ModID == "somelib" {
			foundDup = true
			if issue.File != "libv2.jar" || issue.OtherFile != "libv1.jar" {
				t.Fatalf("expected newer jar first, got %+v", issue)
			}
		}
	}
	if !foundDup {
		t.Fatalf("expected duplicate issue, got %+v", issues)
	}
}

func hasIssue(issues []DepIssue, kind DepIssueKind, modID, depID string) bool {
	for _, issue := range issues {
		if issue.Kind == kind && issue.ModID == modID && issue.DepID == depID {
			return true
		}
	}
	return false
}
