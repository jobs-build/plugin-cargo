package main

// Workspace mode (sibling-sources design §12.2): cargo path-dep closure
// discovery + generated-source synthesis for monorepo builds. Everything here
// reads the MOUNTED context (request.source) directly — the recipe cannot
// source.read() above its own dir, which is the point of the mode.
//
// Determinism is identity-critical: the generated files land in
// Pinned.Generated and feed KP. Same manifests + lock in ⇒ byte-identical
// bytes out — every map iteration is sorted, generated text is either
// verbatim input spans or content built from sorted lists, and nothing
// timestamps.

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// wsAnalysis is what workspace mode computes from the mounted context.
type wsAnalysis struct {
	// Sources are sorted //-rooted covered paths: the consumer's path-dep
	// closure dirs (each dep crate's WHOLE dir), ancestor .cargo/config
	// files between the workspace root and the consumer dir (single files),
	// and the workspace root's rust-toolchain file — everything the build
	// reads that the dir seed does not already cover. The real root
	// Cargo.toml/Cargo.lock are deliberately absent: the generated
	// reduced/pruned versions replace them, which is what buys cutoff.
	Sources []string
	// Generated maps //-rooted paths to synthesized file contents: the
	// REDUCED workspace root Cargo.toml and the PRUNED root Cargo.lock.
	Generated map[string][]byte
	// PrunedLock is Generated's lock, kept separately so main() feeds it
	// through the same crates.io import pipeline as a legacy call.
	PrunedLock []byte
}

// analyzeWorkspace runs the whole workspace analysis for the consumer crate
// at dir (context-relative; "" = context root) inside the mounted context at
// srcRoot.
func analyzeWorkspace(srcRoot, dir string) (wsAnalysis, error) {
	dir = cleanRel(dir)
	wsDir, rootManifest, rootText, err := findWorkspaceRoot(srcRoot, dir)
	if err != nil {
		return wsAnalysis{}, err
	}
	wsPathDeps, err := workspacePathDeps(rootManifest, wsDir)
	if err != nil {
		return wsAnalysis{}, err
	}
	closure, pkgNames, err := pathDepClosure(srcRoot, dir, wsPathDeps)
	if err != nil {
		return wsAnalysis{}, err
	}

	// Reduced root manifest: members = the closure crates that live inside
	// the workspace dir (workspace-relative paths; the root package itself
	// is an implicit member and is never listed). Closure crates OUTSIDE
	// the workspace dir are legitimate non-member path deps — covered, but
	// not members.
	var members []string
	closureHasRoot := false
	for _, c := range closure {
		switch {
		case c == wsDir:
			closureHasRoot = true
		case wsDir == "":
			members = append(members, c)
		case strings.HasPrefix(c, wsDir+"/"):
			members = append(members, c[len(wsDir)+1:])
		}
	}
	sort.Strings(members)
	_, rootIsPackage := rootManifest["package"]
	reduced, err := reduceManifest(rootText, members, rootIsPackage && !closureHasRoot)
	if err != nil {
		return wsAnalysis{}, err
	}

	// Pruned root lock: the entries reachable from the closure's package
	// names through the lock's own dependency edges.
	lockRel := path.Join(wsDir, "Cargo.lock")
	lockBytes, err := os.ReadFile(hostPath(srcRoot, lockRel))
	if err != nil {
		return wsAnalysis{}, fmt.Errorf("workspace mode requires a committed %s: %w", lockRel, err)
	}
	doc, err := parseLock(lockBytes)
	if err != nil {
		return wsAnalysis{}, err
	}
	roots := make([]string, 0, len(pkgNames))
	for _, d := range closure {
		roots = append(roots, pkgNames[d])
	}
	kept, err := pruneLock(doc, roots)
	if err != nil {
		return wsAnalysis{}, err
	}
	pruned := serializeLock(doc, kept)

	return wsAnalysis{
		Sources: coveredSources(srcRoot, closure, dir, wsDir),
		Generated: map[string][]byte{
			"//" + path.Join(wsDir, "Cargo.toml"): reduced,
			"//" + lockRel:                        pruned,
		},
		PrunedLock: pruned,
	}, nil
}

// findWorkspaceRoot walks UP from dir (inclusive — a manifest may be both
// [package] and [workspace] root) to the context root, returning the nearest
// ancestor whose Cargo.toml contains a [workspace] table, with its parsed
// form and raw text.
func findWorkspaceRoot(srcRoot, dir string) (string, map[string]any, []byte, error) {
	for d := dir; ; d = parentDir(d) {
		rel := path.Join(d, "Cargo.toml")
		b, err := os.ReadFile(hostPath(srcRoot, rel))
		switch {
		case err == nil:
			var m map[string]any
			if err := toml.Unmarshal(b, &m); err != nil {
				return "", nil, nil, fmt.Errorf("parse %s: %w", rel, err)
			}
			if _, ok := m["workspace"]; ok {
				return d, m, b, nil
			}
		case !os.IsNotExist(err):
			return "", nil, nil, fmt.Errorf("read %s: %w", rel, err)
		}
		if d == "" {
			return "", nil, nil, fmt.Errorf("no ancestor Cargo.toml with a [workspace] table above %q (workspace mode needs one inside the mounted context)", dir)
		}
	}
}

// workspacePathDeps extracts [workspace.dependencies] entries that carry a
// path, keyed by dependency name and resolved to context-relative dirs —
// member manifests reference them with `dep = { workspace = true }`.
func workspacePathDeps(rootManifest map[string]any, wsDir string) (map[string]string, error) {
	deps := map[string]string{}
	ws, _ := rootManifest["workspace"].(map[string]any)
	tbl, _ := ws["dependencies"].(map[string]any)
	for _, k := range sortedKeys(tbl) {
		e, ok := tbl[k].(map[string]any)
		if !ok {
			continue
		}
		p, ok := e["path"].(string)
		if !ok {
			continue
		}
		rel, err := resolveDepPath(wsDir, p)
		if err != nil {
			return nil, fmt.Errorf("[workspace.dependencies] %s: %w", k, err)
		}
		deps[k] = rel
	}
	return deps, nil
}

// pathDepClosure walks path dependencies TRANSITIVELY from the consumer dir:
// each crate's [dependencies]/[dev-dependencies]/[build-dependencies] (plus
// their [target.*] variants), `path = "…"` entries directly and `workspace =
// true` entries through the root's [workspace.dependencies]. Returns the
// sorted closure dirs (consumer included) and each dir's package name (the
// lock-prune roots).
func pathDepClosure(srcRoot, consumerDir string, wsPathDeps map[string]string) ([]string, map[string]string, error) {
	seen := map[string]bool{consumerDir: true}
	names := map[string]string{}
	queue := []string{consumerDir}
	for len(queue) > 0 {
		d := queue[0]
		queue = queue[1:]
		rel := path.Join(d, "Cargo.toml")
		b, err := os.ReadFile(hostPath(srcRoot, rel))
		if err != nil {
			return nil, nil, fmt.Errorf("read %s: %w", rel, err)
		}
		var m map[string]any
		if err := toml.Unmarshal(b, &m); err != nil {
			return nil, nil, fmt.Errorf("parse %s: %w", rel, err)
		}
		pkg, _ := m["package"].(map[string]any)
		name, _ := pkg["name"].(string)
		if name == "" {
			return nil, nil, fmt.Errorf("%s has no [package] name (workspace mode builds packages, not virtual manifests)", rel)
		}
		names[d] = name
		deps, err := manifestPathDeps(m, d, wsPathDeps)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", rel, err)
		}
		for _, nd := range deps {
			if nd == "" {
				return nil, nil, fmt.Errorf("%s: a path dependency resolves to the context root — depending on the root package is not supported in workspace mode", rel)
			}
			if !seen[nd] {
				seen[nd] = true
				queue = append(queue, nd)
			}
		}
	}
	closure := make([]string, 0, len(seen))
	for d := range seen {
		closure = append(closure, d)
	}
	sort.Strings(closure)
	return closure, names, nil
}

// manifestPathDeps returns one crate manifest's path-dep dirs
// (context-relative, sorted iteration for deterministic errors).
func manifestPathDeps(m map[string]any, crateDir string, wsPathDeps map[string]string) ([]string, error) {
	var out []string
	addTable := func(tbl map[string]any) error {
		for _, k := range sortedKeys(tbl) {
			e, ok := tbl[k].(map[string]any)
			if !ok {
				continue // version-string dep — registry
			}
			if p, ok := e["path"].(string); ok {
				rel, err := resolveDepPath(crateDir, p)
				if err != nil {
					return fmt.Errorf("dependency %s: %w", k, err)
				}
				out = append(out, rel)
				continue
			}
			if w, ok := e["workspace"].(bool); ok && w {
				if rel, ok := wsPathDeps[k]; ok {
					out = append(out, rel)
				}
			}
		}
		return nil
	}
	kinds := []string{"dependencies", "dev-dependencies", "build-dependencies"}
	for _, k := range kinds {
		if tbl, ok := m[k].(map[string]any); ok {
			if err := addTable(tbl); err != nil {
				return nil, err
			}
		}
	}
	if targets, ok := m["target"].(map[string]any); ok {
		for _, cfg := range sortedKeys(targets) {
			tm, ok := targets[cfg].(map[string]any)
			if !ok {
				continue
			}
			for _, k := range kinds {
				if tbl, ok := tm[k].(map[string]any); ok {
					if err := addTable(tbl); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return out, nil
}

// coveredSources assembles the sorted //-rooted covered paths: closure dirs,
// ancestor cargo configs between the consumer dir and the workspace root
// (inclusive), and the root toolchain file. Paths inside the consumer dir
// are dropped — the dir seed covers them.
func coveredSources(srcRoot string, closure []string, consumerDir, wsDir string) []string {
	insideConsumer := func(p string) bool {
		if consumerDir == "" {
			return true
		}
		return p == consumerDir || strings.HasPrefix(p, consumerDir+"/")
	}
	var out []string
	for _, c := range closure {
		if !insideConsumer(c) {
			out = append(out, "//"+c)
		}
	}
	for d := consumerDir; ; d = parentDir(d) {
		for _, f := range []string{".cargo/config.toml", ".cargo/config"} {
			rel := path.Join(d, f)
			if isRegularFile(hostPath(srcRoot, rel)) && !insideConsumer(rel) {
				out = append(out, "//"+rel)
			}
		}
		if d == wsDir || d == "" {
			break
		}
	}
	for _, f := range []string{"rust-toolchain.toml", "rust-toolchain"} {
		rel := path.Join(wsDir, f)
		if isRegularFile(hostPath(srcRoot, rel)) && !insideConsumer(rel) {
			out = append(out, "//"+rel)
		}
	}
	sort.Strings(out)
	return dedupStrings(out)
}

// resolveDepPath resolves a manifest's path value against the manifest's
// dir, staying inside the mounted context.
func resolveDepPath(baseDir, p string) (string, error) {
	if path.IsAbs(p) || filepath.IsAbs(p) {
		return "", fmt.Errorf("absolute path dependency %q is unsupported", p)
	}
	rel := cleanRel(path.Join(baseDir, p))
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("path dependency %q escapes the mounted source context", p)
	}
	return rel, nil
}

func cleanRel(p string) string {
	c := path.Clean(strings.TrimPrefix(p, "/"))
	if c == "." {
		return ""
	}
	return c
}

func parentDir(d string) string {
	p := path.Dir(d)
	if p == "." || p == "/" {
		return ""
	}
	return p
}

func hostPath(srcRoot, rel string) string {
	return filepath.Join(srcRoot, filepath.FromSlash(rel))
}

func isRegularFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func dedupStrings(in []string) []string {
	out := in[:0]
	for i, s := range in {
		if i > 0 && in[i-1] == s {
			continue
		}
		out = append(out, s)
	}
	return out
}
