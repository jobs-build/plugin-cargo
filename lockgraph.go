package main

// Cargo.lock graph pruning (sibling-sources design §7, §12.2): keep exactly
// the [[package]] entries reachable from the consumer's workspace-member
// closure through the lock's OWN dependency edges. The walk is
// resolution-aware, never textual — workspace-unified resolution means an
// unrelated member's bump can legitimately change resolved versions, and the
// graph slice catches exactly that.
//
// Determinism is identity-critical (the pruned lock lands in
// Pinned.Generated): kept entries are emitted VERBATIM — the original block
// text, in the original order — so same lock in ⇒ byte-identical pruned lock
// out. For a lock in cargo's own canonical formatting (blocks separated by
// one blank line, trailing newline), pruning with every member kept
// reproduces the input bytes exactly.

import (
	"fmt"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// lockBlock is one top-level block of a Cargo.lock: the preamble header
// (comments + `version = N`), a [[package]] entry, the legacy [metadata]
// table, or a [[patch.unused]] entry. raw is the block's text with trailing
// whitespace trimmed, reassembled verbatim on output.
type lockBlock struct {
	kind string // "header", "package", "metadata", "patch-unused"
	raw  string
	pkg  lockPackage // parsed fields when kind == "package"
}

type lockDoc struct {
	blocks []lockBlock
}

// parseLock splits a Cargo.lock into raw blocks and parses each [[package]]
// block's fields. Block boundaries are the lock format's own top-level
// headers; everything before the first one is the header block.
func parseLock(data []byte) (lockDoc, error) {
	var doc lockDoc
	var cur []string
	kind := "header"
	flush := func() error {
		raw := strings.TrimRight(strings.Join(cur, "\n"), " \t\n")
		blk := lockBlock{kind: kind, raw: raw}
		if kind == "package" {
			var one lockFile
			if err := toml.Unmarshal([]byte(raw), &one); err != nil {
				return fmt.Errorf("parse Cargo.lock package block: %w", err)
			}
			if len(one.Package) != 1 {
				return fmt.Errorf("Cargo.lock package block parsed to %d entries", len(one.Package))
			}
			blk.pkg = one.Package[0]
		}
		doc.blocks = append(doc.blocks, blk)
		return nil
	}
	for _, ln := range strings.Split(string(data), "\n") {
		switch strings.TrimSpace(ln) {
		case "[[package]]", "[metadata]", "[[patch.unused]]":
			if err := flush(); err != nil {
				return lockDoc{}, err
			}
			switch strings.TrimSpace(ln) {
			case "[[package]]":
				kind = "package"
			case "[metadata]":
				kind = "metadata"
			default:
				kind = "patch-unused"
			}
			cur = cur[:0]
			cur = append(cur, ln)
		default:
			cur = append(cur, ln)
		}
	}
	if err := flush(); err != nil {
		return lockDoc{}, err
	}
	return doc, nil
}

// pruneLock returns the block-index set reachable from the root package
// names (the consumer + its path-dep closure; source-less entries in the
// lock) through the lock's dependency edges.
func pruneLock(doc lockDoc, roots []string) (map[int]bool, error) {
	byName := map[string][]int{}
	for i, b := range doc.blocks {
		if b.kind == "package" {
			byName[b.pkg.Name] = append(byName[b.pkg.Name], i)
		}
	}

	roots = append([]string(nil), roots...)
	sort.Strings(roots)
	kept := map[int]bool{}
	var queue []int
	for i, r := range roots {
		if i > 0 && roots[i-1] == r {
			continue
		}
		var cand []int
		for _, j := range byName[r] {
			if doc.blocks[j].pkg.Source == "" {
				cand = append(cand, j)
			}
		}
		if len(cand) == 0 {
			return nil, fmt.Errorf("workspace member %q not found in Cargo.lock (refresh the lock with cargo)", r)
		}
		if len(cand) > 1 {
			return nil, fmt.Errorf("workspace member %q is ambiguous in Cargo.lock", r)
		}
		if !kept[cand[0]] {
			kept[cand[0]] = true
			queue = append(queue, cand[0])
		}
	}

	for len(queue) > 0 {
		i := queue[0]
		queue = queue[1:]
		p := doc.blocks[i].pkg
		for _, spec := range p.Dependencies {
			j, err := resolveLockDep(doc, byName, spec)
			if err != nil {
				return nil, fmt.Errorf("package %s %s: %w", p.Name, p.Version, err)
			}
			if !kept[j] {
				kept[j] = true
				queue = append(queue, j)
			}
		}
	}
	return kept, nil
}

// resolveLockDep resolves one dependency spec — "name", "name version", or
// "name version (source)" — to the block index of the package it names.
// Cargo writes the longer forms exactly when the short one is ambiguous, so
// a well-formed lock always resolves to exactly one entry.
func resolveLockDep(doc lockDoc, byName map[string][]int, spec string) (int, error) {
	f := strings.Fields(spec)
	if len(f) == 0 {
		return 0, fmt.Errorf("empty dependency spec in Cargo.lock")
	}
	cand := byName[f[0]]
	if len(f) >= 2 {
		cand = filterBlocks(doc, cand, func(p lockPackage) bool { return p.Version == f[1] })
	}
	if len(f) >= 3 {
		src := strings.Trim(strings.Join(f[2:], " "), "()")
		cand = filterBlocks(doc, cand, func(p lockPackage) bool { return p.Source == src })
	}
	switch len(cand) {
	case 1:
		return cand[0], nil
	case 0:
		return 0, fmt.Errorf("dependency %q not found in Cargo.lock", spec)
	default:
		return 0, fmt.Errorf("dependency %q is ambiguous in Cargo.lock", spec)
	}
}

func filterBlocks(doc lockDoc, idx []int, keep func(lockPackage) bool) []int {
	var out []int
	for _, i := range idx {
		if keep(doc.blocks[i].pkg) {
			out = append(out, i)
		}
	}
	return out
}

// serializeLock reassembles the lock keeping only the kept package blocks —
// verbatim, in original order. The header and any [[patch.unused]] blocks
// pass through; a legacy [metadata] table keeps only the checksum lines of
// kept packages.
func serializeLock(doc lockDoc, kept map[int]bool) []byte {
	keptNV := map[string]bool{}
	for i, ok := range kept {
		if ok && doc.blocks[i].kind == "package" {
			p := doc.blocks[i].pkg
			keptNV[p.Name+" "+p.Version] = true
		}
	}
	var parts []string
	for i, b := range doc.blocks {
		switch b.kind {
		case "package":
			if kept[i] {
				parts = append(parts, b.raw)
			}
		case "metadata":
			if m, ok := filterMetadata(b.raw, keptNV); ok {
				parts = append(parts, m)
			}
		default:
			if b.raw != "" {
				parts = append(parts, b.raw)
			}
		}
	}
	return []byte(strings.Join(parts, "\n\n") + "\n")
}

// filterMetadata keeps a v1-era [metadata] table's `"checksum name version
// (source)" = "…"` lines only for kept packages; the whole table is dropped
// when nothing remains.
func filterMetadata(raw string, keptNV map[string]bool) (string, bool) {
	var out []string
	content := false
	for _, ln := range strings.Split(raw, "\n") {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, `"checksum `) {
			// f[0] is `"checksum` — the name is f[1], the version f[2].
			f := strings.Fields(t)
			if len(f) >= 3 && !keptNV[f[1]+" "+f[2]] {
				continue
			}
		}
		out = append(out, ln)
		if t != "" && t != "[metadata]" {
			content = true
		}
	}
	if !content {
		return "", false
	}
	return strings.TrimRight(strings.Join(out, "\n"), " \t\n"), true
}
