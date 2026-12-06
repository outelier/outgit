package txn

// Focused contract tests for parseIndexEntries. Git documents the `--stage`
// record as `[<tag> ]<mode> <object> <stage> <file>` and object IDs as full
// SHA-1 (40) or SHA-256 (64) hexadecimal hashes, so abbreviated, empty, or
// non-hex IDs are malformed evidence and must fail closed.

import (
	"strings"
	"testing"
)

func TestParseIndexEntriesAcceptsFullSHA1AndSHA256(t *testing.T) {
	t.Parallel()
	sha1 := strings.Repeat("0123456789abcdef", 2) + "01234567"
	sha256 := strings.Repeat("0123456789abcdef", 4)
	if len(sha1) != 40 || len(sha256) != 64 {
		t.Fatalf("fixture widths = %d, %d; want 40, 64", len(sha1), len(sha256))
	}
	output := []byte("100644 " + sha1 + " 0\tsha1.txt\x00100755 " + sha256 + " 0\tbin/sha256 file\x00")

	entries, err := parseIndexEntries(output)
	if err != nil {
		t.Fatalf("parseIndexEntries rejected valid records: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	if entries[0].OID != sha1 || entries[0].Stage != "0" || entries[0].Path != "sha1.txt" {
		t.Fatalf("SHA-1 entry = %#v", entries[0])
	}
	if entries[1].OID != sha256 || entries[1].Stage != "0" || entries[1].Path != "bin/sha256 file" {
		t.Fatalf("SHA-256 entry = %#v", entries[1])
	}
}

func TestParseIndexEntriesRejectsMalformedObjectIDs(t *testing.T) {
	t.Parallel()
	sha1 := strings.Repeat("a", 40)
	sha256 := strings.Repeat("b", 64)
	cases := []struct {
		name   string
		oid    string
		reason string
	}{
		{name: "empty", oid: "", reason: "object ID"},
		{name: "short hex", oid: "abc123", reason: "object ID"},
		{name: "sha1 one short", oid: sha1[:39], reason: "object ID"},
		{name: "sha1 one long", oid: sha1 + "a", reason: "object ID"},
		{name: "sha256 one short", oid: sha256[:63], reason: "object ID"},
		{name: "sha256 one long", oid: sha256 + "b", reason: "object ID"},
		{name: "sha1 non-hex", oid: "g" + sha1[1:], reason: "not hexadecimal"},
		{name: "sha256 non-hex", oid: "z" + sha256[1:], reason: "not hexadecimal"},
		{name: "sha1 uppercase", oid: strings.ToUpper(sha1), reason: "lowercase"},
		{name: "sha256 mixed case", oid: "A" + sha256[1:], reason: "lowercase"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			output := []byte("100644 " + tc.oid + " 0\tfile.txt\x00")
			_, err := parseIndexEntries(output)
			if err == nil {
				t.Fatalf("parseIndexEntries accepted object ID %q", tc.oid)
			}
			if !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("error = %q, want it to mention %q", err, tc.reason)
			}
		})
	}
}

func TestParseIndexEntriesRejectsMalformedStageAndPath(t *testing.T) {
	t.Parallel()
	sha1 := strings.Repeat("a", 40)
	cases := []struct {
		name   string
		output []byte
	}{
		{name: "empty stage", output: []byte("100644 " + sha1 + " \tfile.txt\x00")},
		{name: "multi-character stage", output: []byte("100644 " + sha1 + " 00\tfile.txt\x00")},
		{name: "stage above three", output: []byte("100644 " + sha1 + " 4\tfile.txt\x00")},
		{name: "non-digit stage", output: []byte("100644 " + sha1 + " x\tfile.txt\x00")},
		{name: "empty path", output: []byte("100644 " + sha1 + " 0\t\x00")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseIndexEntries(tc.output); err == nil {
				t.Fatalf("parseIndexEntries accepted a malformed record %q", tc.output)
			}
		})
	}
}
