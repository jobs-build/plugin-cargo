package main

import (
	"bytes"
	"slices"
	"testing"

	"github.com/fxamacker/cbor/v2"
)

// TestRunLegacyByteIdentical: a call without the workspace kwarg (with or
// without a dir field on the request) answers with the pre-workspace-mode
// bare array, byte-identical.
func TestRunLegacyByteIdentical(t *testing.T) {
	lock := []byte(fixtureLock("0.8.5"))
	crates, err := cratesFromCargoLock(lock)
	if err != nil {
		t.Fatal(err)
	}
	outs, err := crateOuts(crates)
	if err != nil {
		t.Fatal(err)
	}
	want, err := cbor.Marshal(outs)
	if err != nil {
		t.Fatal(err)
	}

	for _, req := range []request{
		{Call: map[string]any{"cargo_lock": lock}, Source: "/jobs/source"},
		{Call: map[string]any{"cargo_lock": lock}, Source: "/jobs/source", Dir: "app"},
	} {
		reqBytes, err := cbor.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		var stdout bytes.Buffer
		if err := run(bytes.NewReader(reqBytes), &stdout); err != nil {
			t.Fatalf("run: %v", err)
		}
		if !bytes.Equal(stdout.Bytes(), want) {
			t.Errorf("legacy response bytes changed (dir=%q)", req.Dir)
		}
	}
}

// TestRunWorkspaceEndToEnd drives the full CBOR round trip in workspace
// mode against the fixture tree.
func TestRunWorkspaceEndToEnd(t *testing.T) {
	root := writeTree(t, fixtureWorkspace("0.8.5"))
	reqBytes, err := cbor.Marshal(request{
		Call:   map[string]any{"workspace": true},
		Source: root,
		Dir:    "app",
	})
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	if err := run(bytes.NewReader(reqBytes), &stdout); err != nil {
		t.Fatalf("run: %v", err)
	}

	var resp struct {
		Crates    []crateOut        `cbor:"crates"`
		Sources   []string          `cbor:"sources"`
		Generated map[string][]byte `cbor:"generated"`
	}
	if err := cbor.Unmarshal(stdout.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	var names []string
	for _, c := range resp.Crates {
		names = append(names, c.Name)
	}
	if want := []string{"anyhow", "itoa", "ryu", "serde"}; !slices.Equal(names, want) {
		t.Errorf("crates = %v, want %v", names, want)
	}
	for _, c := range resp.Crates {
		if c.Input.Kind != "import" || len(c.Input.Definition) == 0 {
			t.Errorf("crate %s: malformed input spec %+v", c.Name, c.Input)
		}
	}
	wantSources := []string{"//.cargo/config.toml", "//crates/m1", "//crates/m2", "//rust-toolchain.toml"}
	if !slices.Equal(resp.Sources, wantSources) {
		t.Errorf("sources = %v, want %v", resp.Sources, wantSources)
	}
	if len(resp.Generated) != 2 || resp.Generated["//Cargo.toml"] == nil || resp.Generated["//Cargo.lock"] == nil {
		t.Errorf("generated keys wrong: %v", resp.Generated)
	}
}

func TestRunWorkspaceKwargMustBeBool(t *testing.T) {
	reqBytes, err := cbor.Marshal(request{
		Call:   map[string]any{"workspace": "yes"},
		Source: "/jobs/source",
	})
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	if err := run(bytes.NewReader(reqBytes), &stdout); err == nil {
		t.Fatal("want error for non-bool workspace kwarg, got nil")
	}
}
