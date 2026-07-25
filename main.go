// Command cargoplugin is a JOBS build plugin (build.md §6) for Rust/Cargo
// programs. It reads a CBOR request {call:{cargo_lock:<bytes>}, source} on stdin,
// turns Cargo.lock into one crate-fetch import spec per crates.io dependency
// (fetcher "cargocrate"), and writes the CBOR response (an array of
// {name, version, input}) on stdout. With `workspace = True` it instead
// analyzes the cargo workspace mounted at source (sibling-sources design
// §12.2) and responds {crates, sources, generated} — see workspace.go. It is
// network-free and statically linked (CGO disabled), so it runs in the
// hermetic plugin sandbox.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/fxamacker/cbor/v2"
)

// request is the plugin's CBOR stdin payload (mirrors runner.pluginRequest).
// Source is the in-sandbox path of the WHOLE mounted context; Dir is the
// consumer crate's dir within it (sibling-sources design §9); "" for legacy
// narrow builds.
type request struct {
	Call   map[string]any `cbor:"call"`
	Source string         `cbor:"source"`
	Dir    string         `cbor:"dir"`
}

func main() {
	if err := run(os.Stdin, os.Stdout); err != nil {
		// A plugin error is a hard (non-retryable) failure (build.md §6, §11):
		// parsing Cargo.lock has no transient failure mode.
		fmt.Fprintln(os.Stderr, "cargoplugin:", err)
		os.Exit(1)
	}
}

func run(stdin io.Reader, stdout io.Writer) error {
	in, err := io.ReadAll(stdin)
	if err != nil {
		return fmt.Errorf("read request: %w", err)
	}
	var req request
	if err := cbor.Unmarshal(in, &req); err != nil {
		return fmt.Errorf("decode request: %w", err)
	}

	// Workspace mode (sibling-sources design §12.2): `workspace = True`
	// switches the plugin from lockfile-kwarg parsing to cargo-workspace
	// analysis against the mounted context — it reads the workspace root
	// manifest, the consumer's path-dep closure, and the root Cargo.lock
	// from the filesystem under req.Source, and responds with a map
	// {crates, sources, generated}. Legacy calls (no workspace kwarg) keep
	// the bare-array response byte-identical.
	ws, err := workspaceKwarg(req.Call)
	if err != nil {
		return err
	}
	if ws {
		return runWorkspace(req, stdout)
	}

	var cargoLock []byte
	switch v := req.Call["cargo_lock"].(type) {
	case []byte:
		cargoLock = v
	case string:
		cargoLock = []byte(v)
	default:
		return fmt.Errorf("cargo_lock kwarg missing or not bytes/string (got %T)", req.Call["cargo_lock"])
	}

	crates, err := cratesFromCargoLock(cargoLock)
	if err != nil {
		return err
	}
	out, err := crateOuts(crates)
	if err != nil {
		return err
	}

	resp, err := cbor.Marshal(out)
	if err != nil {
		return fmt.Errorf("encode response: %w", err)
	}
	if _, err := stdout.Write(resp); err != nil {
		return fmt.Errorf("write response: %w", err)
	}
	return nil
}

// workspaceKwarg reads the optional `workspace` kwarg. A cargo_lock kwarg is
// ignored in workspace mode: the workspace root Cargo.lock read from the
// mounted context is authoritative (the consumer crate's dir usually has no
// lockfile of its own).
func workspaceKwarg(call map[string]any) (bool, error) {
	v, ok := call["workspace"]
	if !ok {
		return false, nil
	}
	b, ok := v.(bool)
	if !ok {
		return false, fmt.Errorf("workspace kwarg must be a bool (got %T)", v)
	}
	return b, nil
}

// crateOuts turns crates.io lock entries into the plugin's import specs —
// shared by the legacy path and workspace mode (which feeds the PRUNED lock
// through the exact same pipeline).
func crateOuts(crates []crate) ([]crateOut, error) {
	out := make([]crateOut, 0, len(crates))
	for _, c := range crates {
		spec, err := crateInput(c)
		if err != nil {
			return nil, fmt.Errorf("crate %s@%s: %w", c.Name, c.Version, err)
		}
		out = append(out, crateOut{Name: c.Name, Version: c.Version, Input: spec})
	}
	return out, nil
}

// runWorkspace answers a workspace-mode call: covered sources + generated
// (reduced root manifest, pruned root lock) + the pruned lock's crates.io
// imports.
func runWorkspace(req request, stdout io.Writer) error {
	ws, err := analyzeWorkspace(req.Source, req.Dir)
	if err != nil {
		return err
	}
	crates, err := cratesFromCargoLock(ws.PrunedLock)
	if err != nil {
		return err
	}
	out, err := crateOuts(crates)
	if err != nil {
		return err
	}
	resp, err := cbor.Marshal(map[string]any{
		"crates":    out,
		"sources":   ws.Sources,
		"generated": ws.Generated,
	})
	if err != nil {
		return fmt.Errorf("encode response: %w", err)
	}
	if _, err := stdout.Write(resp); err != nil {
		return fmt.Errorf("write response: %w", err)
	}
	return nil
}
