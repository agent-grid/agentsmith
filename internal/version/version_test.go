package version

import "testing"

func TestCompare(t *testing.T) {
	for _, tc := range []struct{ agent, server, want string }{
		{"v0.4.0", "v0.4.0", Same},
		{"v0.3.9", "v0.4.0", Older},
		{"v0.4.1", "v0.4.0", Newer},
		{"0.4.0", "v0.4.0", Different},
		{"v1.0.0", "v0.99.99", Newer},
		{"v0.4.0-3-gabc1234", "v0.4.0", Newer},
		{"v0.4.0", "v0.4.0-3-gabc1234", Older},
		{"v0.4.0-3-gabc1234", "v0.4.0-12-gdef5678", Older},
		{"v0.4.0-3-gabc1234", "v0.4.0-3-gdef5678", Different},
		{"v0.4.0-dirty", "v0.4.0", Different},
		{"v0.4.0-3-gabc1234-dirty", "v0.4.0-3-gabc1234", Different},
		{"v0.4.0-dirty", "v0.4.0-dirty", Same},
		{"abc1234", "v0.4.0", Unknown},
		{"abc1234", "abc1234", Same}, // round 2: a bare-SHA deploy (VERSION=<sha>) is current
		{"abc1234", "def5678", Unknown},
		{"abc1234-dirty", "abc1234-dirty", Same},
		{"v0.4.0-rc.1", "v0.4.0-rc.1", Same},
		{"0.0.0-dev", "v0.4.0", Unknown},
		{"0.0.0-dev", "0.0.0-dev", Unknown}, // unstamped builds say nothing about each other
		{"", "", Unknown},
		{"v0.4.0-rc.1", "v0.4.0", Unknown},
		{"v0.4.0", "v0.4.0-SNAPSHOT-abc", Unknown},
		{"", "v0.4.0", Unknown},
		{"v01.2.3", "v1.2.3", Unknown},
		{"v0.4.0-0-gabc1234", "v0.4.0", Unknown},
	} {
		if got := Compare(tc.agent, tc.server); got != tc.want {
			t.Errorf("Compare(%q, %q) = %q, want %q", tc.agent, tc.server, got, tc.want)
		}
	}
}

func TestUntrusted(t *testing.T) {
	for in, want := range map[string]string{
		"v0.4.0":                  "v0.4.0",
		"v0.4.0-3-gabc1234-dirty": "v0.4.0-3-gabc1234-dirty",
		"1.2.3+meta":              "1.2.3+meta",
		"":                        Invalid,
		"v0.4.0\nforged log line": Invalid,
		"v0.4.0\x1b[31m":          Invalid,
		"v 0.4.0":                 Invalid,
		string(make([]byte, 65)):  Invalid,
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": Invalid,
	} {
		if got := Untrusted(in); got != want {
			t.Errorf("Untrusted(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFeatures(t *testing.T) {
	if got := ParseFeatures("features: drain other\n"); !Has(got, FeatureDrain) || len(got) != 2 {
		t.Fatalf("ParseFeatures = %v", got)
	}
	if got := ParseFeatures("agentsmith v0.3.0\n"); len(got) != 0 {
		t.Fatalf("a legacy version line lists features: %v", got)
	}
	// #78 shipped: this build honours the persisted drain, so the upgrader
	// may start it on a draining machine.
	if got := ParseFeatures(FeaturesLine()); !Has(got, FeatureDrain) {
		t.Fatal("this build must list drain")
	}
}
