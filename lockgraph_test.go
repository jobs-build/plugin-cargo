package main

import (
	"bytes"
	"strings"
	"testing"
)

// TestLockPruneRoundTrip: keeping every member reproduces a
// cargo-canonically-formatted lock byte-for-byte — the serializer emits kept
// blocks verbatim.
func TestLockPruneRoundTrip(t *testing.T) {
	in := []byte(fixtureLock("0.8.5"))
	doc, err := parseLock(in)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := pruneLock(doc, []string{"app", "m1", "m2", "m3"})
	if err != nil {
		t.Fatal(err)
	}
	if got := serializeLock(doc, kept); !bytes.Equal(got, in) {
		t.Errorf("full-closure prune is not the identity:\n--- in:\n%s\n--- out:\n%s", in, got)
	}
}

// TestLockPruneVersionDisambiguation: the walk follows the lock's own
// resolution edges. Two versions of the same crate coexist; the closure
// member depends on 1.0.0 via a versioned spec, so only that entry survives
// — a textual name filter would keep both.
func TestLockPruneVersionDisambiguation(t *testing.T) {
	lock := []byte(`version = 4

[[package]]
name = "dupe"
version = "1.0.0"
source = "registry+https://github.com/rust-lang/crates.io-index"
checksum = "1111111111111111111111111111111111111111111111111111111111111111"

[[package]]
name = "dupe"
version = "2.0.0"
source = "registry+https://github.com/rust-lang/crates.io-index"
checksum = "2222222222222222222222222222222222222222222222222222222222222222"

[[package]]
name = "other"
version = "0.1.0"
dependencies = [
 "dupe 2.0.0",
]

[[package]]
name = "want"
version = "0.1.0"
dependencies = [
 "dupe 1.0.0",
]
`)
	doc, err := parseLock(lock)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := pruneLock(doc, []string{"want"})
	if err != nil {
		t.Fatal(err)
	}
	out := string(serializeLock(doc, kept))
	if !strings.Contains(out, `version = "1.0.0"`) {
		t.Errorf("pruned lock lost dupe 1.0.0:\n%s", out)
	}
	for _, absent := range []string{`version = "2.0.0"`, `name = "other"`} {
		if strings.Contains(out, absent) {
			t.Errorf("pruned lock still contains %s:\n%s", absent, out)
		}
	}
}

func TestLockPruneMissingMember(t *testing.T) {
	doc, err := parseLock([]byte(fixtureLock("0.8.5")))
	if err != nil {
		t.Fatal(err)
	}
	_, err = pruneLock(doc, []string{"ghost"})
	if err == nil || !strings.Contains(err.Error(), `"ghost"`) {
		t.Fatalf("want missing-member error, got %v", err)
	}
}

// TestLockPruneSourcedRootRejected: a registry package's name is not a valid
// member root — roots must be source-less (workspace/path) entries.
func TestLockPruneSourcedRootRejected(t *testing.T) {
	doc, err := parseLock([]byte(fixtureLock("0.8.5")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pruneLock(doc, []string{"serde"}); err == nil {
		t.Fatal("want error for registry-sourced root, got nil")
	}
}

// TestLockMetadataFiltering: a v1-era [metadata] table keeps only the kept
// packages' checksum lines and disappears when empty.
func TestLockMetadataFiltering(t *testing.T) {
	lock := []byte(`[[package]]
name = "a"
version = "0.1.0"
dependencies = [
 "keepme",
]

[[package]]
name = "dropme"
version = "0.2.0"
source = "registry+https://github.com/rust-lang/crates.io-index"

[[package]]
name = "keepme"
version = "0.3.0"
source = "registry+https://github.com/rust-lang/crates.io-index"

[metadata]
"checksum dropme 0.2.0 (registry+https://github.com/rust-lang/crates.io-index)" = "dddd"
"checksum keepme 0.3.0 (registry+https://github.com/rust-lang/crates.io-index)" = "kkkk"
`)
	doc, err := parseLock(lock)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := pruneLock(doc, []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	out := string(serializeLock(doc, kept))
	if !strings.Contains(out, "checksum keepme") || strings.Contains(out, "checksum dropme") {
		t.Errorf("metadata filtering wrong:\n%s", out)
	}
	if strings.Contains(out, `name = "dropme"`) {
		t.Errorf("dropme package survived:\n%s", out)
	}
}
