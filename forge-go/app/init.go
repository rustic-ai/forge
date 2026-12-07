package app

import (
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

//go:embed all:templates
var templates embed.FS

// Templates lists the templates `forge app init` can start from.
func Templates() []string {
	entries, err := fs.ReadDir(templates, "templates")
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	return names
}

// InitOptions fill in a template's placeholders.
type InitOptions struct {
	Template  string
	ID        string
	Name      string
	Publisher string
}

var slugUnsafe = regexp.MustCompile(`[^a-z0-9]+`)

// Slug makes a lowercase, hyphenated name.
func Slug(value string) string {
	return strings.Trim(slugUnsafe.ReplaceAllString(strings.ToLower(value), "-"), "-")
}

// Init creates an app source folder from a template. dir must not exist or be empty.
func Init(dir string, opts InitOptions) error {
	if opts.Template == "" {
		opts.Template = "chat"
	}
	base := path.Join("templates", opts.Template)
	if _, err := fs.Stat(templates, base); err != nil {
		return fmt.Errorf("unknown template %q (available: %s)", opts.Template, strings.Join(Templates(), ", "))
	}
	if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
		return fmt.Errorf("%s is not empty", dir)
	}
	if opts.Name == "" {
		opts.Name = titleWords(filepath.Base(dir))
	}
	if opts.ID == "" {
		opts.ID = "com.example." + Slug(opts.Name)
	}
	if opts.Publisher == "" {
		opts.Publisher = "Your name"
	}
	if !appIDPattern.MatchString(opts.ID) {
		return fmt.Errorf("id %q must be reverse-DNS, such as com.example.my-app", opts.ID)
	}
	replacer := strings.NewReplacer("__APP_ID__", opts.ID, "__APP_NAME__", opts.Name, "__PUBLISHER__", opts.Publisher,
		"__CREATED__", time.Now().UTC().Format(DateLayout))
	return fs.WalkDir(templates, base, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(name, base), "/")
		target := filepath.Join(dir, filepath.FromSlash(rel))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := templates.ReadFile(name)
		if err != nil {
			return err
		}
		return os.WriteFile(target, []byte(replacer.Replace(string(data))), 0o644)
	})
}

// titleWords turns "starter-chat" into "Starter Chat".
func titleWords(value string) string {
	words := strings.FieldsFunc(value, func(r rune) bool { return r == '-' || r == '_' || r == ' ' })
	for i, word := range words {
		words[i] = strings.ToUpper(word[:1]) + word[1:]
	}
	return strings.Join(words, " ")
}
