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

// Installed lists the installed app versions, sorted by app id then version.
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
		return layers[i].Version < layers[j].Version
	})
	return layers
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
