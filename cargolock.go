package main

import (
	"fmt"
	"sort"

	"github.com/BurntSushi/toml"
	"github.com/jobs-build/plugin-cargo/internal/importdef"
)

// cratesIORegistry is the source string crates.io packages carry in Cargo.lock.
const cratesIORegistry = "registry+https://github.com/rust-lang/crates.io-index"

// crate is one crates.io dependency to fetch: its name, version, and the
// Cargo.lock sha256 checksum of its .crate archive.
type crate struct {
	Name     string
	Version  string
	Checksum string
}

// inputSpec is the {kind, definition} Input wire form (build.md §4, §6).
// Definition is the canonical importdef CBOR as a CBOR byte string, so the
// recipe runtime's asInputSpec rehydrates it into an Input.
type inputSpec struct {
	Kind       string `cbor:"kind"`
	Definition []byte `cbor:"definition"`
}

// crateOut is one element of the plugin response: a named crate + its import spec.
type crateOut struct {
	Name    string    `cbor:"name"`
	Version string    `cbor:"version"`
	Input   inputSpec `cbor:"input"`
}

// lockFile / lockPackage are the subset of Cargo.lock we parse.
type lockFile struct {
	Package []lockPackage `toml:"package"`
}

type lockPackage struct {
	Name     string `toml:"name"`
	Version  string `toml:"version"`
	Source   string `toml:"source"`
	Checksum string `toml:"checksum"`
	// Dependencies are the lock's own resolution edges ("name",
	// "name version", or "name version (source)") — the graph workspace
	// mode walks to prune the lock (lockgraph.go).
	Dependencies []string `toml:"dependencies"`
}

// cratesFromCargoLock returns the crates.io dependencies in Cargo.lock — every
// [[package]] whose source is the crates.io registry — sorted by (name, version)
// and deduplicated. Packages with no source (the root crate / path / workspace
// members) are skipped. A package with a non-crates.io source (git+…, or another
// registry) is a hard error: silently dropping it would miss a real dependency.
func cratesFromCargoLock(data []byte) ([]crate, error) {
	var lf lockFile
	if err := toml.Unmarshal(data, &lf); err != nil {
		return nil, fmt.Errorf("parse Cargo.lock: %w", err)
	}
	seen := map[string]bool{}
	var out []crate
	for _, p := range lf.Package {
		if p.Source == "" {
			continue // root / path / workspace member — not a fetchable dependency
		}
		if p.Source != cratesIORegistry {
			return nil, fmt.Errorf("package %s %s has unsupported source %q (only crates.io is supported)", p.Name, p.Version, p.Source)
		}
		if p.Checksum == "" {
			return nil, fmt.Errorf("crates.io package %s %s has no checksum", p.Name, p.Version)
		}
		key := p.Name + "@" + p.Version
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, crate{Name: p.Name, Version: p.Version, Checksum: p.Checksum})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Version < out[j].Version
	})
	return out, nil
}

// crateInput builds the cargocrate import spec for a crate: a canonical importdef
// for fetcher "cargocrate" with params {name, version, checksum}.
func crateInput(c crate) (inputSpec, error) {
	params, err := importdef.CanonicalParams(map[string]any{
		"name":     c.Name,
		"version":  c.Version,
		"checksum": c.Checksum,
	})
	if err != nil {
		return inputSpec{}, err
	}
	def, err := importdef.Definition{Fetcher: "cargocrate", Params: params}.Canonical()
	if err != nil {
		return inputSpec{}, err
	}
	return inputSpec{Kind: "import", Definition: def}, nil
}
