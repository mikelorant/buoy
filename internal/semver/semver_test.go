package semver

import "testing"

func TestParseTag(t *testing.T) {
	tests := []struct {
		tag        string
		ok         bool
		hasV       bool
		version    string
		suffix     string
		parts      int
		prerelease bool
	}{
		{tag: "25.0.13-apache", ok: true, version: "25.0.13", suffix: "-apache", parts: 3},
		{tag: "v1.126.1", ok: true, hasV: true, version: "1.126.1", parts: 3},
		{tag: "2.26.1-alpine", ok: true, version: "2.26.1", suffix: "-alpine", parts: 3},
		{tag: "14", ok: true, version: "14.0.0", parts: 1},
		{tag: "14.2", ok: true, version: "14.2.0", parts: 2},
		{tag: "16.1-bookworm", ok: true, version: "16.1.0", suffix: "-bookworm", parts: 2},
		{tag: "1.2.3-rc1", ok: true, version: "1.2.3", suffix: "-rc1", parts: 3, prerelease: true},
		{tag: "v2.0.0-beta.2", ok: true, hasV: true, version: "2.0.0", suffix: "-beta.2", parts: 3, prerelease: true},
		{tag: "1.0.0-alpha", ok: true, version: "1.0.0", suffix: "-alpha", parts: 3, prerelease: true},
		{tag: "1.0.0-dev", ok: true, version: "1.0.0", suffix: "-dev", parts: 3, prerelease: true},
		{tag: "1.0.0-preview.1", ok: true, version: "1.0.0", suffix: "-preview.1", parts: 3, prerelease: true},
		{tag: "1.0.0-pre1", ok: true, version: "1.0.0", suffix: "-pre1", parts: 3, prerelease: true},
		{tag: "1.0.0-develop", ok: true, version: "1.0.0", suffix: "-develop", parts: 3, prerelease: false},
		{tag: "latest"},
		{tag: "edge"},
		{tag: "nightly"},
		{tag: "stable-alpine"},
		{tag: "3a4b5c"},
		{tag: "sha256-abcdef"},
		{tag: ""},
	}

	for _, tt := range tests {
		t.Run(tt.tag, func(t *testing.T) {
			got, ok := ParseTag(tt.tag)
			if ok != tt.ok {
				t.Fatalf("ParseTag(%q) ok = %v, want %v", tt.tag, ok, tt.ok)
			}
			if !ok {
				if got.Version != nil {
					t.Errorf("non-semver tag has Version %v, want nil", got.Version)
				}
				return
			}
			if got.Raw != tt.tag {
				t.Errorf("Raw = %q, want %q", got.Raw, tt.tag)
			}
			if got.HasV != tt.hasV {
				t.Errorf("HasV = %v, want %v", got.HasV, tt.hasV)
			}
			if got.Version.String() != tt.version {
				t.Errorf("Version = %s, want %s", got.Version, tt.version)
			}
			if got.Suffix != tt.suffix {
				t.Errorf("Suffix = %q, want %q", got.Suffix, tt.suffix)
			}
			if got.Parts != tt.parts {
				t.Errorf("Parts = %d, want %d", got.Parts, tt.parts)
			}
			if got.Prerelease != tt.prerelease {
				t.Errorf("Prerelease = %v, want %v", got.Prerelease, tt.prerelease)
			}
		})
	}
}

func TestFindBestUpgrade(t *testing.T) {
	tests := []struct {
		name       string
		current    string
		candidates []string
		wantTag    string
		wantKind   UpdateKind
	}{
		{
			name:    "nextcloud major with matching apache suffix",
			current: "25.0.13-apache",
			candidates: []string{
				"25.0.13-apache", "26.0.0-apache", "31.0.0-apache",
				"31.0.0-fpm", "31.0.1-fpm", "32.0.0-rc1-apache", "31.0.0", "latest",
			},
			wantTag:  "31.0.0-apache",
			wantKind: UpdateMajor,
		},
		{
			name:       "immich minor with v prefix",
			current:    "v1.126.1",
			candidates: []string{"v1.126.1", "v1.126.0", "v1.127.0", "1.128.0", "release"},
			wantTag:    "v1.127.0",
			wantKind:   UpdateMinor,
		},
		{
			name:       "portainer minor with alpine suffix",
			current:    "2.26.1-alpine",
			candidates: []string{"2.26.1-alpine", "2.27.0-alpine", "2.27.1-alpine", "2.27.1", "2.28.0-rc1-alpine"},
			wantTag:    "2.27.1-alpine",
			wantKind:   UpdateMinor,
		},
		{
			name:       "adguardhome patch",
			current:    "v0.107.56",
			candidates: []string{"v0.107.55", "v0.107.56", "v0.107.57", "edge", "latest"},
			wantTag:    "v0.107.57",
			wantKind:   UpdatePatch,
		},
		{
			name:       "wg-easy single component major",
			current:    "14",
			candidates: []string{"13", "14", "15", "15.1", "15.1.0", "latest"},
			wantTag:    "15",
			wantKind:   UpdateMajor,
		},
		{
			name:       "two component minor",
			current:    "16.1",
			candidates: []string{"16.1", "16.2", "16.2.1"},
			wantTag:    "16.2",
			wantKind:   UpdateMinor,
		},
		{
			name:       "patch picks highest not first",
			current:    "1.2.3",
			candidates: []string{"1.2.10", "1.2.4", "1.2.9"},
			wantTag:    "1.2.10",
			wantKind:   UpdatePatch,
		},
		{
			name:       "highest version wins across kinds",
			current:    "1.2.3",
			candidates: []string{"1.2.4", "1.3.0", "2.0.0"},
			wantTag:    "2.0.0",
			wantKind:   UpdateMajor,
		},
		{
			name:       "release candidates are ignored",
			current:    "1.0.0",
			candidates: []string{"1.0.0", "1.1.0-rc1", "2.0.0-beta.1", "2.0.0-alpha", "2.0.0-dev", "1.0.1"},
			wantTag:    "1.0.1",
			wantKind:   UpdatePatch,
		},
		{
			name:       "only prereleases newer yields none",
			current:    "1.0.0",
			candidates: []string{"1.1.0-rc1", "1.1.0-beta"},
			wantTag:    "",
			wantKind:   UpdateNone,
		},
		{
			name:       "prerelease current accepts newer prerelease",
			current:    "1.0.0-rc1",
			candidates: []string{"1.0.0-rc1", "1.1.0-rc1", "1.0.5", "1.2.0-alpine"},
			wantTag:    "1.1.0-rc1",
			wantKind:   UpdateMinor,
		},
		{
			name:       "prerelease upgrades to release of same version",
			current:    "1.0.0-rc1",
			candidates: []string{"1.0.0-rc1", "1.0.0"},
			wantTag:    "1.0.0",
			wantKind:   UpdatePatch,
		},
		{
			name:       "prerelease upgrades to newer prerelease of same version",
			current:    "1.0.0-rc1",
			candidates: []string{"1.0.0-rc1", "1.0.0-rc2"},
			wantTag:    "1.0.0-rc2",
			wantKind:   UpdatePatch,
		},
		{
			name:       "prerelease numeric comparison orders rc10 after rc2",
			current:    "1.0.0-rc2",
			candidates: []string{"1.0.0-rc2", "1.0.0-rc10"},
			wantTag:    "1.0.0-rc10",
			wantKind:   UpdatePatch,
		},
		{
			name:       "prerelease upgrades from alpha to beta",
			current:    "1.0.0-alpha1",
			candidates: []string{"1.0.0-alpha1", "1.0.0-beta1"},
			wantTag:    "1.0.0-beta1",
			wantKind:   UpdatePatch,
		},
		{
			name:       "release beats prerelease of same version regardless of order",
			current:    "1.0.0-rc1",
			candidates: []string{"1.1.0-rc1", "1.1.0"},
			wantTag:    "1.1.0",
			wantKind:   UpdateMinor,
		},
		{
			name:       "release beats prerelease when release appears first",
			current:    "1.0.0-rc1",
			candidates: []string{"1.1.0", "1.1.0-rc1"},
			wantTag:    "1.1.0",
			wantKind:   UpdateMinor,
		},
		{
			name:       "older prerelease does not downgrade",
			current:    "1.0.0-rc2",
			candidates: []string{"1.0.0-rc1", "1.0.0-beta1"},
			wantTag:    "",
			wantKind:   UpdateNone,
		},
		{
			name:       "prerelease with variant keeps variant",
			current:    "1.0.0-rc1-alpine",
			candidates: []string{"1.1.0-rc1-alpine", "1.2.0-rc1", "1.3.0-rc1-slim"},
			wantTag:    "1.1.0-rc1-alpine",
			wantKind:   UpdateMinor,
		},
		{
			name:       "mismatched suffix only",
			current:    "25.0.13-apache",
			candidates: []string{"26.0.0-fpm", "26.0.0-alpine", "26.0.0"},
			wantTag:    "",
			wantKind:   UpdateNone,
		},
		{
			name:       "already latest",
			current:    "2.0.0",
			candidates: []string{"1.0.0", "2.0.0", "1.9.9"},
			wantTag:    "",
			wantKind:   UpdateNone,
		},
		{
			name:       "v prefix mismatch ignored",
			current:    "1.0.0",
			candidates: []string{"v2.0.0"},
			wantTag:    "",
			wantKind:   UpdateNone,
		},
		{
			name:       "non-semver current tag",
			current:    "latest",
			candidates: []string{"1.0.0", "2.0.0"},
			wantTag:    "",
			wantKind:   UpdateNone,
		},
		{
			name:     "no candidates",
			current:  "1.0.0",
			wantTag:  "",
			wantKind: UpdateNone,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotTag, gotKind := FindBestUpgrade(tt.current, tt.candidates)
			if gotTag != tt.wantTag || gotKind != tt.wantKind {
				t.Errorf("FindBestUpgrade(%q) = (%q, %v), want (%q, %v)",
					tt.current, gotTag, gotKind, tt.wantTag, tt.wantKind)
			}
		})
	}
}

func TestUpdateKindString(t *testing.T) {
	tests := map[UpdateKind]string{
		UpdateNone:     "none",
		UpdatePatch:    "patch",
		UpdateMinor:    "minor",
		UpdateMajor:    "major",
		UpdateDigest:   "digest",
		UpdateError:    "error",
		UpdateSkipped:  "skipped",
		UpdateKind(99): "unknown",
	}
	for kind, want := range tests {
		if got := kind.String(); got != want {
			t.Errorf("UpdateKind(%d).String() = %q, want %q", kind, got, want)
		}
	}
}
