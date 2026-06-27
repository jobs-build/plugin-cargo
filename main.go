// Command cargoplugin is a JOBS build plugin (build.md §6) for Rust/Cargo
// programs. It reads a CBOR request {call:{cargo_lock:<bytes>}, source} on stdin,
// turns Cargo.lock into one crate-fetch import spec per crates.io dependency
// (fetcher "cargocrate"), and writes the CBOR response (an array of
// {name, version, input}) on stdout. It is network-free and statically linked
// (CGO disabled), so it runs in the hermetic plugin sandbox.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/fxamacker/cbor/v2"
)

// request is the plugin's CBOR stdin payload (mirrors runner.pluginRequest).
type request struct {
	Call   map[string]any `cbor:"call"`
	Source string         `cbor:"source"`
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
	out := make([]crateOut, 0, len(crates))
	for _, c := range crates {
		spec, err := crateInput(c)
		if err != nil {
			return fmt.Errorf("crate %s@%s: %w", c.Name, c.Version, err)
		}
		out = append(out, crateOut{Name: c.Name, Version: c.Version, Input: spec})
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
