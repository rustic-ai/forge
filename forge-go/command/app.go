package command

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/spf13/cobra"
)

var (
	appInitTemplate     string
	appInitID           string
	appInitName         string
	appInitPublisher    string
	appHostRegistry     string
	appImplementations  string
	appPackOutput       string
	appPackNoLock       bool
	appValidatePrevious string
	appPackNoLicenses   bool
	appInstallServer    string
	appInstallJSONOut   bool
	appInstallUser      string
	appInstallOrg       string
)

// AppCmd groups the commands that build and install .rustic app packages.
var AppCmd = &cobra.Command{
	Use:          "app",
	Short:        "Build, inspect and install .rustic app packages",
	SilenceUsage: true,
}

var appInitCmd = &cobra.Command{
	Use:   "init <dir>",
	Short: "Create an app source folder from a template",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := app.Init(args[0], app.InitOptions{Template: appInitTemplate, ID: appInitID, Name: appInitName, Publisher: appInitPublisher}); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Created %s from the %s template. Edit rustic-app.yaml, then run: forge app validate %s\n", args[0], appInitTemplate, args[0])
		return nil
	},
}

var appValidateCmd = &cobra.Command{
	Use:   "validate <dir>",
	Short: "Check an app source folder",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		pkg, report, _, err := buildApp(cmd, args[0])
		if err != nil {
			return err
		}
		if appValidatePrevious != "" && pkg != nil {
			previous, err := readPreviousApp(appValidatePrevious)
			if err != nil {
				return fmt.Errorf("--previous: %w", err)
			}
			report.Warnings = append(report.Warnings, app.DroppedFieldAgents(previous, pkg)...)
		}
		printReport(cmd.OutOrStdout(), pkg, report)
		if !report.OK() {
			return fmt.Errorf("%s is not valid", args[0])
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s %s is valid.\n", pkg.Manifest.ID, pkg.Manifest.Version)
		return nil
	},
}

var appPackCmd = &cobra.Command{
	Use:   "pack <dir>",
	Short: "Build a .rustic package from an app source folder",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		pkg, report, host, err := buildApp(cmd, args[0])
		if err != nil {
			return err
		}
		printReport(cmd.OutOrStdout(), pkg, report)
		if !report.OK() {
			return fmt.Errorf("not packed: fix the problems above")
		}
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "  Installing agent environments with uv to read their classes...")
		result, err := app.Lock(cmd.Context(), pkg, host, packLockOptions(appPackNoLicenses, appPackNoLock))
		if err != nil {
			return fmt.Errorf("lock: %w", err)
		}
		for _, warning := range result.Warnings {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  warning: %s\n", warning)
		}
		if appPackNoLock {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "  Not locked (--no-lock): agents will resolve their packages at launch.")
		} else {
			if pkg, err = pkg.WithLocks(result); err != nil {
				return err
			}
			bom, err := pkg.ReadSBOM()
			if err != nil {
				return err
			}
			summary := app.SummarizeSBOM(bom)
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Locked %d agent environment(s); the SBOM lists %d packages (%d provided by the host).\n",
				len(uniqueValues(result.Set.Environments)), summary.Packages, summary.HostProvided)
		}
		var platform map[string]registry.AgentRegistryEntry
		if host != nil {
			platform = host.Registry
		}
		if pkg, err = pkg.WithIntrospection(result.Read, pkg.Manifest.Needs, platform); err != nil {
			return fmt.Errorf("read agent classes: %w", err)
		}
		classesRead := 0
		for key := range result.Read {
			if !app.IsPluginKey(key) {
				classesRead++
			}
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Read needs and catalog entries from %d agent class(es).\n", classesRead)
		// With the classes' needs read, check again that no entry ships a
		// resolver for one of them.
		problems, _, err := app.ResolverPackageProblems(pkg, host)
		if err != nil {
			return err
		}
		if len(problems) > 0 {
			for _, problem := range problems {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  error: %s\n", problem)
			}
			return fmt.Errorf("not packed: fix the problems above")
		}
		data, err := pkg.Pack()
		if err != nil {
			return err
		}
		output := appPackOutput
		if output == "" {
			output = pkg.Manifest.PackageFileName()
		} else if !strings.HasSuffix(output, app.Extension) {
			// Anything not named *.rustic is a folder to write into.
			output = filepath.Join(output, pkg.Manifest.PackageFileName())
		}
		if err := os.MkdirAll(filepath.Dir(output), 0o755); err != nil {
			return err
		}
		if err := writeFileAtomic(output, data); err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Wrote %s (%d bytes, sha256 %s)\n", output, len(data), hex.EncodeToString(sum[:]))
		return nil
	},
}

// packLockOptions are what pack builds each agent environment for. Classes
// are always read, since their needs and catalog entries go into the
// package: --no-licenses and --no-lock skip only reading licences.
func packLockOptions(noLicenses, noLock bool) app.LockOptions {
	return app.LockOptions{Licenses: !noLicenses && !noLock, Introspect: true}
}

var appInspectCmd = &cobra.Command{
	Use:   "inspect <file.rustic>",
	Short: "Show a package's manifest, requirements and contents",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		data, err := os.ReadFile(args[0])
		if err != nil {
			return err
		}
		pkg, err := app.Read(data)
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		m := pkg.Manifest
		_, _ = fmt.Fprintf(out, "%s %s by %s\n", m.ID, m.Version, valueOr(m.Publisher, "unknown publisher"))
		_, _ = fmt.Fprintf(out, "  Name:     %s\n", m.Listing.Name)
		if m.Listing.Tagline != "" {
			_, _ = fmt.Fprintf(out, "  Tagline:  %s\n", m.Listing.Tagline)
		}
		if m.Listing.Category != "" {
			_, _ = fmt.Fprintf(out, "  Category: %s\n", m.Listing.Category)
		}
		for _, engine := range sortedKeys(m.Engines) {
			_, _ = fmt.Fprintf(out, "  Needs:    %s %s\n", engine, m.Engines[engine])
		}
		if m.BuiltWith != "" {
			_, _ = fmt.Fprintf(out, "  Built with Forge %s\n", m.BuiltWith)
		}
		printPackageTrust(cmd.Context(), out, pkg)
		printRequirements(out, m.Requirements)
		if entries, err := pkg.RegistryEntries(); err == nil && len(entries) > 0 {
			_, _ = fmt.Fprintln(out, "  Agents added:")
			for _, entry := range entries {
				_, _ = fmt.Fprintf(out, "    %s (%s %s)\n", entry.ClassName, entry.Runtime, valueOr(entry.Package, entry.Image+entry.Executable))
			}
		}
		_, _ = fmt.Fprintln(out, "  Files:")
		for _, name := range pkg.FileNames() {
			_, _ = fmt.Fprintf(out, "    %s\n", name)
		}
		return nil
	},
}

var appInstallCmd = &cobra.Command{
	Use:   "install <file.rustic>",
	Short: "Install a package into a running Forge server",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		data, err := os.ReadFile(args[0])
		if err != nil {
			return err
		}
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, err := writer.CreateFormFile("file", filepath.Base(args[0]))
		if err != nil {
			return err
		}
		if _, err := part.Write(data); err != nil {
			return err
		}
		fields := [][2]string{{"source", "cli"}, {"user_id", appInstallUser}, {"organization_id", appInstallOrg}}
		for _, field := range fields {
			if value := strings.TrimSpace(field[1]); value != "" {
				if err := writer.WriteField(field[0], value); err != nil {
					return err
				}
			}
		}
		if err := writer.Close(); err != nil {
			return err
		}
		url := strings.TrimRight(appInstallServer, "/") + "/catalog/apps"
		req, err := http.NewRequestWithContext(cmd.Context(), http.MethodPost, url, &body)
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", writer.FormDataContentType())
		client := &http.Client{Timeout: 5 * time.Minute}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		respBody, _ := io.ReadAll(resp.Body)
		if appInstallJSONOut {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), string(respBody))
		}
		if resp.StatusCode >= 300 {
			return fmt.Errorf("install failed (%s): %s", resp.Status, strings.TrimSpace(string(respBody)))
		}
		if appInstallJSONOut {
			// Keep stdout pure JSON.
			return nil
		}
		var installed struct {
			AppID       string `json:"app_id"`
			Version     string `json:"version"`
			BlueprintID string `json:"blueprint_id"`
		}
		_ = json.Unmarshal(respBody, &installed)
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Installed %s %s (blueprint %s)\n", installed.AppID, installed.Version, installed.BlueprintID)
		return nil
	},
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func uniqueValues(m map[string]string) map[string]bool {
	set := map[string]bool{}
	for _, value := range m {
		set[value] = true
	}
	return set
}

// readPreviousApp reads the version an app's new one replaces: a .rustic
// package, or an app source folder.
func readPreviousApp(path string) (*app.Package, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		pkg, _, err := app.Build(path, &app.Host{})
		return pkg, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return app.Read(data)
}

func buildApp(cmd *cobra.Command, dir string) (*app.Package, app.Report, *app.Host, error) {
	registryPath := appHostRegistry
	if registryPath == "" {
		registryPath = os.Getenv("FORGE_AGENT_REGISTRY")
	}
	host, warnings := app.LoadHost(registryPath)
	implementationsDir := appImplementations
	if implementationsDir == "" {
		implementationsDir = os.Getenv("FORGE_IMPLEMENTATIONS_DIR")
	}
	if implementationsDir != "" {
		impls, err := dependencies.LoadDir(implementationsDir)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("dependency implementations %s not read: %v", implementationsDir, err))
		} else {
			host.Resolvers = map[string][]app.HostResolver{}
			for _, impl := range impls {
				if name := impl.PackageName(); name != "" {
					host.Resolvers[name] = append(host.Resolvers[name], app.HostResolver{ID: impl.ID, ProvidedType: impl.ProvidedType})
				}
			}
		}
	}
	for _, warning := range warnings {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", warning)
	}
	pkg, report, err := app.Build(dir, host)
	return pkg, report, host, err
}

func printReport(out io.Writer, pkg *app.Package, report app.Report) {
	if pkg != nil {
		_, _ = fmt.Fprintf(out, "%s %s: %s\n", pkg.Manifest.ID, pkg.Manifest.Version, pkg.Manifest.Listing.Name)
		printRequirements(out, &report.Requirements)
	}
	for _, warning := range report.Warnings {
		_, _ = fmt.Fprintf(out, "  warning: %s\n", warning)
	}
	for _, conflict := range report.Conflicts {
		_, _ = fmt.Fprintf(out, "  conflict: %s %s is defined differently in the %s\n", conflict.Kind, conflict.Name, conflict.With)
	}
	for _, problem := range report.Errors {
		_, _ = fmt.Fprintf(out, "  error: %s\n", problem)
	}
}

func printRequirements(out io.Writer, req *protocol.CredentialRequirements) {
	if req == nil {
		return
	}
	if len(req.Secrets) == 0 && len(req.OAuth) == 0 {
		_, _ = fmt.Fprintln(out, "  Secrets:  none needed with the default launch settings")
		return
	}
	for _, secret := range req.Secrets {
		_, _ = fmt.Fprintf(out, "  Secret:   %s (%s)%s\n", secret.Key, valueOr(secret.Label, secret.Key), optionalSuffix(secret.Optional))
	}
	for _, need := range req.OAuth {
		_, _ = fmt.Fprintf(out, "  Sign-in:  %s%s\n", valueOr(need.Label, need.Provider), optionalSuffix(need.Optional))
	}
}

func optionalSuffix(optional *bool) string {
	if optional != nil && *optional {
		return ", optional"
	}
	return ""
}

func valueOr(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func init() {
	appInitCmd.Flags().StringVar(&appInitTemplate, "template", "chat", "template to start from")
	appInitCmd.Flags().StringVar(&appInitID, "id", "", "app id, reverse-DNS (default com.example.<name>)")
	appInitCmd.Flags().StringVar(&appInitName, "name", "", "app name (default from the folder name)")
	appInitCmd.Flags().StringVar(&appInitPublisher, "publisher", "", "publisher name")
	for _, cmd := range []*cobra.Command{appValidateCmd, appPackCmd} {
		cmd.Flags().StringVar(&appHostRegistry, "registry", "", "host agent registry to check against (default $FORGE_AGENT_REGISTRY)")
		cmd.Flags().StringVar(&appImplementations, "implementations", "", "folder of dependency implementations whose packages an app may not ship (default $FORGE_IMPLEMENTATIONS_DIR)")
	}
	appValidateCmd.Flags().StringVar(&appValidatePrevious, "previous", "", "the version this one replaces (.rustic package or app folder): warn of agents its launch fields target that lose their id")
	appPackCmd.Flags().StringVarP(&appPackOutput, "output", "o", "", "output file or folder (default <id>-<version>.rustic)")
	appPackCmd.Flags().BoolVar(&appPackNoLock, "no-lock", false, "don't write locks or an SBOM; agents then resolve packages at launch (pack still installs each environment to read its classes)")
	appPackCmd.Flags().BoolVar(&appPackNoLicenses, "no-licenses", false, "skip installing each environment to read licences; faster, but the SBOM has no licences")
	appInstallCmd.Flags().StringVar(&appInstallServer, "server", "http://localhost:9090", "Forge server URL")
	appInstallCmd.Flags().BoolVar(&appInstallJSONOut, "json", false, "print only the server's JSON response")
	appInstallCmd.Flags().StringVar(&appInstallUser, "user", "", "install for this user id (default the server's local identity)")
	appInstallCmd.Flags().StringVar(&appInstallOrg, "org", "", "install into this organization id (default the server's local identity)")

	for _, cmd := range []*cobra.Command{appInitCmd, appValidateCmd, appPackCmd, appInspectCmd, appInstallCmd} {
		cmd.SilenceUsage = true
		AppCmd.AddCommand(cmd)
	}
	RootCmd.AddCommand(AppCmd)
}
