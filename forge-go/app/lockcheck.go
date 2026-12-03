package app

import (
	"fmt"
	"sort"
)

// LockProblems checks the contents of the package's lock files. Packing
// checks them too, but a lock can be edited before a package is signed: a
// lock may hold only pinned packages with hashes, and no installer options
// (--index-url, -r and the like), URLs or paths, which uv would obey.
func LockProblems(pkg *Package) []string {
	if pkg.Manifest.Locks == nil {
		return nil
	}
	paths := map[string]bool{}
	for _, path := range pkg.Manifest.Locks.Environments {
		paths[path] = true
	}
	for _, path := range pkg.Manifest.Locks.Agents {
		paths[path] = true
	}
	names := make([]string, 0, len(paths))
	for path := range paths {
		names = append(names, path)
	}
	sort.Strings(names)
	var problems []string
	for _, path := range names {
		if err := ValidateLockFile(pkg.files[path]); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", path, err))
		}
	}
	return problems
}
