// Package applayers finds the app packages installed under FORGE_HOME/apps.
//
// Each installed app version lives in apps/<app id>/<version>/ and is active
// once its installed.json marker exists. Installed apps add agent registry
// entries and dependency profiles as layers below the host configuration, so
// the registry and the dependency resolvers read these files on top of their
// own. This package has no dependencies on either, which keeps it importable
// from both.
package applayers

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/rustic-ai/forge/forge-go/forgepath"
)

const (
	// MarkerFile marks an app version as fully installed.
	MarkerFile = "installed.json"
	// RegistryFile holds the agent registry entries an app adds.
	RegistryFile = "registry.yaml"
	// ProfilesFile holds the dependency profiles an app adds.
	ProfilesFile = "profiles.yaml"
)

// Layer is one installed app version.
type Layer struct {
	AppID   string
	Version string
	Dir     string
}

// Root returns the folder that holds installed apps.
func Root() string {
	if override := os.Getenv("FORGE_APPS_DIR"); override != "" {
		return override
	}
	return forgepath.Resolve("apps")
}

// Installed lists the installed app versions, sorted by app id and then
// newest version first.
// Folders without the installed marker (an install in progress, or one that
// failed) are skipped.
func Installed() []Layer {
	root := Root()
	appDirs, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var layers []Layer
	for _, appDir := range appDirs {
		if !appDir.IsDir() || appDir.Name()[0] == '.' {
			continue
		}
		versionDirs, err := os.ReadDir(filepath.Join(root, appDir.Name()))
		if err != nil {
			continue
		}
		for _, versionDir := range versionDirs {
			if !versionDir.IsDir() || versionDir.Name()[0] == '.' {
				continue
			}
			dir := filepath.Join(root, appDir.Name(), versionDir.Name())
			if _, err := os.Stat(filepath.Join(dir, MarkerFile)); err != nil {
				continue
			}
			layers = append(layers, Layer{AppID: appDir.Name(), Version: versionDir.Name(), Dir: dir})
		}
	}
	sort.Slice(layers, func(i, j int) bool {
		if layers[i].AppID != layers[j].AppID {
			return layers[i].AppID < layers[j].AppID
		}
		// Newest version first: registry and profile layers keep the first
		// definition they see, so the latest install of an app wins.
		return compareVersions(layers[i].Version, layers[j].Version) > 0
	})
	return layers
}

// compareVersions orders MAJOR.MINOR.PATCH[-PRE] versions numerically
// (1.10.0 after 1.9.0); a release sorts after its prereleases. Versions that
// don't parse compare as strings, after the ones that do.
func compareVersions(a, b string) int {
	pa, okA := parseVersion(a)
	pb, okB := parseVersion(b)
	switch {
	case okA && !okB:
		return 1
	case !okA && okB:
		return -1
	case !okA && !okB:
		return strings.Compare(a, b)
	}
	for i := 0; i < 3; i++ {
		if pa.nums[i] != pb.nums[i] {
			if pa.nums[i] < pb.nums[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case pa.pre == pb.pre:
		return 0
	case pa.pre == "":
		return 1
	case pb.pre == "":
		return -1
	}
	left, right := strings.Split(pa.pre, "."), strings.Split(pb.pre, ".")
	for i := 0; i < len(left) && i < len(right); i++ {
		ln, lerr := strconv.Atoi(left[i])
		rn, rerr := strconv.Atoi(right[i])
		switch {
		case lerr == nil && rerr == nil && ln != rn:
			if ln < rn {
				return -1
			}
			return 1
		case lerr == nil && rerr != nil:
			return -1
		case lerr != nil && rerr == nil:
			return 1
		case lerr != nil && rerr != nil && left[i] != right[i]:
			return strings.Compare(left[i], right[i])
		}
	}
	switch {
	case len(left) < len(right):
		return -1
	case len(left) > len(right):
		return 1
	}
	return 0
}

type parsedVersion struct {
	nums [3]int
	pre  string
}

func parseVersion(value string) (parsedVersion, bool) {
	core, pre, _ := strings.Cut(value, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return parsedVersion{}, false
	}
	var v parsedVersion
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return parsedVersion{}, false
		}
		v.nums[i] = n
	}
	v.pre = pre
	return v, true
}

// Files returns, for every installed app that has it, the path to name
// (RegistryFile or ProfilesFile), paired with its layer.
func Files(name string) []LayerFile {
	var files []LayerFile
	for _, layer := range Installed() {
		path := filepath.Join(layer.Dir, name)
		if _, err := os.Stat(path); err == nil {
			files = append(files, LayerFile{Layer: layer, Path: path})
		}
	}
	return files
}

// LayerFile is one file an installed app provides.
type LayerFile struct {
	Layer Layer
	Path  string
}

// FilesFor is Files as one installed app version sees it: that version's file
// first, then other apps' files. Other versions of the same app are left out,
// so a guild pinned to a version never picks up a newer version's
// definitions. With an empty appID it is Files.
func FilesFor(name, appID, version string) []LayerFile {
	all := Files(name)
	if appID == "" {
		return all
	}
	files := make([]LayerFile, 0, len(all))
	for _, file := range all {
		if file.Layer.AppID == appID && file.Layer.Version == version {
			files = append([]LayerFile{file}, files...)
		}
	}
	for _, file := range all {
		if file.Layer.AppID != appID {
			files = append(files, file)
		}
	}
	return files
}
