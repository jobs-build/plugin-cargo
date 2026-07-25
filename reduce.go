package main

// Workspace root manifest reduction (sibling-sources design §7): synthesize a
// root Cargo.toml whose [workspace].members lists ONLY the consumer + its
// path-dep closure, so the pruned covered tree is a coherent little world.
// Everything except the members rewrite passes through VERBATIM — original
// text spans, original order — [workspace.package], [workspace.dependencies],
// [workspace.lints], [patch.*], [profile.*] are semantically load-bearing and
// must survive byte-for-byte. Determinism: output is a pure function of the
// input text + the sorted members list.
//
// The section scan is a minimal hand parser in the repo's style (cf.
// goplugin's go.mod parse): a top-level section starts at a line whose
// trimmed text begins with '['. That misreads a multiline-array continuation
// line starting with '[' as a header, but verbatim sections are re-emitted
// in order so the bytes are unchanged; only the (rare) dropRootPackage path
// could misjudge such a line, which real-world root manifests do not hit.

import (
	"fmt"
	"strings"
)

// pkgScopedSections are the top-level manifest tables that belong to the
// root PACKAGE, not the workspace. When the workspace root is itself a
// package OUTSIDE the consumer's closure the reduced manifest drops them:
// the covered tree carries no root-package sources, and a dangling [package]
// would make cargo look for them.
var pkgScopedSections = map[string]bool{
	"package": true, "dependencies": true, "dev-dependencies": true,
	"build-dependencies": true, "features": true, "lib": true, "bin": true,
	"test": true, "bench": true, "example": true, "target": true,
	"badges": true, "lints": true,
}

// reduceManifest rewrites the workspace root manifest text: the [workspace]
// table's members array becomes exactly `members` (sorted by the caller, one
// entry per line) and any default-members array is dropped (its entries may
// name pruned members; without it cargo defaults to all members = the
// closure). Everything else is emitted verbatim.
func reduceManifest(src []byte, members []string, dropRootPackage bool) ([]byte, error) {
	lines := strings.Split(string(src), "\n")
	var out []string
	sawWorkspace := false

	i := 0
	for ; i < len(lines); i++ { // preamble: top-level keys before any section
		if isSectionHeader(lines[i]) {
			break
		}
		out = append(out, lines[i])
	}
	for i < len(lines) {
		j := i + 1
		for j < len(lines) && !isSectionHeader(lines[j]) {
			j++
		}
		hdr := strings.TrimSpace(stripTOMLComment(lines[i]))
		switch {
		case dropRootPackage && pkgScopedSections[headerTopKey(hdr)]:
			// dropped with its whole span
		case hdr == "[workspace]":
			sawWorkspace = true
			out = append(out, lines[i])
			out = append(out, membersLines(members)...)
			for k := i + 1; k < j; k++ {
				switch assignKey(lines[k]) {
				case "members", "default-members":
					k = skipAssignment(lines, k)
				default:
					out = append(out, lines[k])
				}
			}
		default:
			out = append(out, lines[i:j]...)
		}
		i = j
	}
	if !sawWorkspace {
		return nil, fmt.Errorf("workspace root manifest has no [workspace] section (an inline `workspace = {...}` table is unsupported)")
	}
	return []byte(strings.Join(out, "\n")), nil
}

func membersLines(members []string) []string {
	if len(members) == 0 {
		return []string{"members = []"}
	}
	out := make([]string, 0, len(members)+2)
	out = append(out, "members = [")
	for _, m := range members {
		out = append(out, `    "`+m+`",`)
	}
	return append(out, "]")
}

func isSectionHeader(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "[")
}

// headerTopKey returns the first dotted component of a table header:
// "[workspace.package]" → "workspace", `[[bin]]` → "bin",
// `[target."cfg(unix)".dependencies]` → "target".
func headerTopKey(hdr string) string {
	s := strings.TrimSpace(hdr)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimPrefix(s, "[")
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '.', ']':
			return strings.Trim(strings.TrimSpace(s[:i]), `"'`)
		}
	}
	return strings.Trim(strings.TrimSpace(s), `"'`)
}

// assignKey reports whether a line starts a members/default-members
// assignment, returning the key ("" otherwise).
func assignKey(line string) string {
	t := strings.TrimSpace(line)
	for _, k := range []string{"default-members", "members"} {
		if strings.HasPrefix(t, k) && strings.HasPrefix(strings.TrimSpace(t[len(k):]), "=") {
			return k
		}
	}
	return ""
}

// skipAssignment returns the index of the LAST line of the (possibly
// multiline) array assignment starting at lines[i].
func skipAssignment(lines []string, i int) int {
	depth := bracketDelta(lines[i], 0)
	for depth > 0 && i+1 < len(lines) {
		i++
		depth = bracketDelta(lines[i], depth)
	}
	return i
}

// bracketDelta updates an array-nesting depth across one line, ignoring
// brackets inside TOML strings and after a comment marker.
func bracketDelta(s string, depth int) int {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '#':
			return depth
		case '[':
			depth++
		case ']':
			depth--
		}
	}
	return depth
}

// stripTOMLComment cuts a trailing # comment (quote-aware).
func stripTOMLComment(s string) string {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '#':
			return s[:i]
		}
	}
	return s
}
