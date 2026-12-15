package manifest

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestValidateIDAndAssetName(t *testing.T) {
	good := map[string]string{
		"kernel/linux_arm64":    "kernel__linux_arm64.tar.gz",
		"initramfs/uroot_amd64": "initramfs__uroot_amd64.tar.gz",
		"simple":                "simple.tar.gz",
		"a/b.c-1_2":             "a__b.c-1_2.tar.gz",
	}
	for id, want := range good {
		got, err := AssetName(id)
		if err != nil {
			t.Errorf("AssetName(%q) unexpected error: %v", id, err)
		}
		if got != want {
			t.Errorf("AssetName(%q) = %q, want %q", id, got, want)
		}
	}

	bad := []string{
		"",
		"/leading",
		"trailing/",
		"a//b",
		"a/../b",
		".",
		"..",
		"a/b__c",
		"a_/b",
		"a/_b",
		"a/has space",
		"a/b:c",
	}
	for _, id := range bad {
		if err := ValidateID(id); err == nil {
			t.Errorf("ValidateID(%q) succeeded, want error", id)
		}
	}
}

func TestManifestRoundTripAndChecksums(t *testing.T) {
	shaA := strings.Repeat("a", 64)
	shaB := strings.Repeat("b", 64)
	m := &Manifest{
		SchemaVersion: SchemaVersion,
		Release:       "v2026.12.11",
		Commit:        "0123456789abcdef0123456789abcdef01234567",
		CreatedAt:     time.Date(2026, 12, 11, 18, 0, 0, 0, time.UTC),
		Artifacts: map[string]Artifact{
			"kernel/linux_arm64": {
				ID:             "kernel/linux_arm64",
				Builder:        "linux",
				BuildKey:       "sha256:" + shaA,
				BuiltInRelease: "v2026.12.11",
				AssetName:      "kernel__linux_arm64.tar.gz",
				URL:            "https://example.com/v2026.12.11/kernel__linux_arm64.tar.gz",
				SHA256:         shaA,
				Size:           1024,
				Files:          []string{"Image"},
			},
			"initramfs/uroot_amd64": {
				ID:             "initramfs/uroot_amd64",
				Builder:        "uroot",
				BuildKey:       "sha256:" + shaB,
				BuiltInRelease: "v2026.12.01",
				AssetName:      "initramfs__uroot_amd64.tar.gz",
				URL:            "https://example.com/v2026.12.11/initramfs__uroot_amd64.tar.gz",
				SHA256:         shaB,
				Size:           2048,
				Files:          []string{"initramfs.cpio.gz"},
			},
		},
	}

	var buf bytes.Buffer
	if err := Write(&buf, m); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := Read(&buf)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got.Release != m.Release || len(got.Artifacts) != 2 {
		t.Fatalf("round-trip mismatch: got %+v", got)
	}

	var sums bytes.Buffer
	if err := WriteSHA256SUMS(&sums, got); err != nil {
		t.Fatalf("WriteSHA256SUMS: %v", err)
	}
	wantSums := shaB + "  initramfs__uroot_amd64.tar.gz\n" +
		shaA + "  kernel__linux_arm64.tar.gz\n"
	if sums.String() != wantSums {
		t.Errorf("SHA256SUMS =\n%s\nwant:\n%s", sums.String(), wantSums)
	}
}

func TestManifestValidationErrors(t *testing.T) {
	validSHA := strings.Repeat("0", 64)
	cases := []struct {
		name string
		m    Manifest
	}{
		{
			name: "bad schema",
			m:    Manifest{SchemaVersion: 99, Release: "v1"},
		},
		{
			name: "empty release",
			m:    Manifest{SchemaVersion: SchemaVersion},
		},
		{
			name: "bad sha256",
			m: Manifest{
				SchemaVersion: SchemaVersion,
				Release:       "v1",
				Artifacts: map[string]Artifact{
					"a/b": {AssetName: "a__b.tar.gz", BuildKey: "k", URL: "https://x/y", SHA256: "short"},
				},
			},
		},
		{
			name: "traversal file path",
			m: Manifest{
				SchemaVersion: SchemaVersion,
				Release:       "v1",
				Artifacts: map[string]Artifact{
					"a/b": {AssetName: "a__b.tar.gz", BuildKey: "k", URL: "https://x/y", SHA256: validSHA, Files: []string{"../evil"}},
				},
			},
		},
		{
			name: "traversal release",
			m:    Manifest{SchemaVersion: SchemaVersion, Release: "../evil"},
		},
		{
			name: "newline in asset name",
			m: Manifest{
				SchemaVersion: SchemaVersion,
				Release:       "v1",
				Artifacts: map[string]Artifact{
					"a/b": {AssetName: "a__b.tar.gz\nforged", BuildKey: "k", URL: "https://x/y", SHA256: validSHA},
				},
			},
		},
		{
			name: "dot in files",
			m: Manifest{
				SchemaVersion: SchemaVersion,
				Release:       "v1",
				Artifacts: map[string]Artifact{
					"a/b": {AssetName: "a__b.tar.gz", BuildKey: "k", URL: "https://x/y", SHA256: validSHA, Files: []string{"."}},
				},
			},
		},
		{
			name: "backslash in files",
			m: Manifest{
				SchemaVersion: SchemaVersion,
				Release:       "v1",
				Artifacts: map[string]Artifact{
					"a/b": {AssetName: "a__b.tar.gz", BuildKey: "k", URL: "https://x/y", SHA256: validSHA, Files: []string{`a\b`}},
				},
			},
		},
	}
	for _, tc := range cases {
		if err := tc.m.Validate(); err == nil {
			t.Errorf("%s: Validate() succeeded, want error", tc.name)
		}
	}
}
