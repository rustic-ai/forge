package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	cdx "github.com/CycloneDX/cyclonedx-go"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/app/signing"
	"github.com/rustic-ai/forge/forge-go/registry"
)

var (
	appKeygenOutput   string
	appSignKey        string
	appSignSigstore   bool
	appSignToken      string
	appSignLogin      bool
	appSignProvider   string
	appSignBundle     string
	appSignOutput     string
	appSignReplace    bool
	appVerifyTrust    string
	appVerifyNoDomain bool
	appVerifyRequire  string
	appSBOMJSON       bool
	appSBOMOSV        bool
)

func readPackageFile(path string) (*app.Package, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return app.Read(data)
}

var appKeygenCmd = &cobra.Command{
	Use:   "keygen",
	Short: "Create an Ed25519 key pair for signing packages",
	Long: `Writes <name>.key (the private key, PKCS#8 PEM, readable only by you) and
<name>.pub (the public key, base64). Keep the private key out of source
control. Put the public key in a trusted-publishers.yaml or your domain's
/.well-known/rustic-publisher.json so Forge can verify you.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		base := appKeygenOutput
		if base == "" {
			base = "rustic-signing"
		}
		base = strings.TrimSuffix(strings.TrimSuffix(base, ".key"), ".pub")
		id, err := signing.GenerateKey(base)
		if err != nil {
			return err
		}
		pub, err := os.ReadFile(base + ".pub")
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		_, _ = fmt.Fprintf(out, "Private key: %s.key (keep it secret)\n", base)
		_, _ = fmt.Fprintf(out, "Public key:  %s.pub\n", base)
		_, _ = fmt.Fprintf(out, "  %s", pub)
		_, _ = fmt.Fprintf(out, "Key id:      %s\n", id)
		return nil
	},
}

var appSignCmd = &cobra.Command{
	Use:   "sign <file.rustic>",
	Short: "Sign a package with an Ed25519 key or Sigstore",
	Long: `Adds a signature over the package's manifest, which lists the hash of every
other file. Choose one:

  --key <file.key>          sign with an Ed25519 key from 'forge app keygen'
  --sigstore                sign keylessly with Sigstore. The identity comes
                            from --identity-token (use "-" to read it from
                            stdin, so it doesn't show in the process list),
                            SIGSTORE_ID_TOKEN, GitHub
                            Actions (with id-token: write), or else a browser
                            sign-in with GitHub, Google or Microsoft (in a
                            terminal, or with --login).
  --bundle <file.json>      attach a Sigstore bundle made elsewhere, such as
                            'forge app manifest pkg.rustic > m.json &&
                            cosign sign-blob --bundle b.json m.json'

The package is rewritten in place unless -o is given.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkSignFlags(); err != nil {
			return err
		}
		pkg, err := readPackageFile(args[0])
		if err != nil {
			return err
		}
		if appSignReplace {
			pkg.RemoveSignatures()
		}
		manifest, err := pkg.ManifestJSON()
		if err != nil {
			return err
		}

		kind, signature, signer, err := makeSignature(cmd, manifest)
		if err != nil {
			return err
		}
		name, err := pkg.AddSignature(kind, signature)
		if err != nil {
			return err
		}
		data, err := pkg.Pack()
		if err != nil {
			return err
		}
		target := args[0]
		if appSignOutput != "" {
			target = appSignOutput
		}
		if err := writeFileAtomic(target, data); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Signed %s as %s (%s), written to %s\n", filepath.Base(args[0]), signer.Display, name, target)
		return nil
	},
}

// sigstoreIDToken picks the identity to sign as: --identity-token, then
// SIGSTORE_ID_TOKEN or GitHub Actions, then a browser sign-in when --login is
// given or the command runs in a terminal.
func sigstoreIDToken(cmd *cobra.Command) (string, error) {
	if appSignToken == "-" {
		data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 64<<10))
		if err != nil {
			return "", fmt.Errorf("reading the identity token from stdin: %w", err)
		}
		token := strings.TrimSpace(string(data))
		if token == "" {
			return "", errors.New("--identity-token -: stdin was empty")
		}
		return token, nil
	}
	if appSignToken != "" {
		return appSignToken, nil
	}
	ctx := cmd.Context()
	if !appSignLogin {
		token, err := signing.AmbientIDToken(ctx)
		if err == nil || !errors.Is(err, signing.ErrNoAmbientToken) || !isTerminal(os.Stdin) {
			return token, err
		}
	}
	out := cmd.ErrOrStderr()
	_, _ = fmt.Fprintln(out, "Signing in to Sigstore. The identity you sign in with (usually your email")
	_, _ = fmt.Fprintln(out, "address) goes into the signing certificate and Sigstore's public")
	_, _ = fmt.Fprintln(out, "transparency log, where anyone can see it and it can't be removed.")
	token, subject, err := signLogin(ctx, signing.LoginOptions{Provider: appSignProvider, Input: cmd.InOrStdin(), Output: out})
	if err != nil {
		return "", err
	}
	_, _ = fmt.Fprintf(out, "Signed in as %s\n", subject)
	return token, nil
}

// signLogin is swapped out in tests.
var signLogin = signing.LoginIDToken

// isTerminal reports whether f is an interactive terminal (not a pipe or
// /dev/null, as in CI). A variable so tests can set it.
var isTerminal = func(f *os.File) bool {
	return term.IsTerminal(int(f.Fd()))
}

// writeFileAtomic replaces path with data through a temporary file and a
// rename, so a reader never sees half a file. An existing file keeps its
// mode (new files get 0644). When path is a symlink, the file it points to
// is replaced and the link kept.
func writeFileAtomic(path string, data []byte) error {
	mode := os.FileMode(0o644)
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil {
				return fmt.Errorf("%s is a symlink to a missing file; not writing through it: %w", path, err)
			}
			path = resolved
			if info, err = os.Stat(path); err != nil {
				return err
			}
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s exists and is not a regular file", path)
		}
		mode = info.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Chmod(mode); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}

// Values of verify --require.
const (
	requireNone     = "none"
	requireSigned   = "signed"
	requireVerified = "verified"
)

// checkRequirement applies verify --require to a trust result. An invalid
// signature always fails.
func checkRequirement(result signing.TrustResult, require string) error {
	if result.Status == signing.StatusInvalid {
		return fmt.Errorf("the package's signature is invalid: %s", result.Problem)
	}
	switch require {
	case "", requireNone:
		return nil
	case requireVerified:
		if result.Status != signing.StatusVerified {
			reason := "its publisher isn't verified"
			switch {
			case result.Status == signing.StatusUnsigned:
				reason = "it is unsigned"
			case result.Signer == nil && result.Problem != "":
				reason = "its signature couldn't be checked: " + result.Problem
			}
			return fmt.Errorf("--require verified: %s", reason)
		}
	case requireSigned:
		switch {
		case result.Status == signing.StatusUnsigned:
			return errors.New("--require signed: it is unsigned")
		case result.Signer == nil:
			return fmt.Errorf("--require signed: its signature couldn't be checked: %s", valueOr(result.Problem, "no valid signature"))
		}
	default:
		return fmt.Errorf("unknown --require %q (use none, signed or verified)", require)
	}
	return nil
}

var appVerifyCmd = &cobra.Command{
	Use:   "verify <file.rustic>",
	Short: "Check a package's signatures and whether its publisher is trusted",
	Long: `Prints who signed the package and whether a trust source vouches for them.
It fails when a signature is invalid. With --require it also fails when:

  --require signed     the package is unsigned, or no signature could be checked
  --require verified   the publisher isn't verified`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		require := strings.ToLower(strings.TrimSpace(appVerifyRequire))
		switch require {
		case "", requireNone, requireSigned, requireVerified:
		default:
			return fmt.Errorf("unknown --require %q (use none, signed or verified)", appVerifyRequire)
		}
		pkg, err := readPackageFile(args[0])
		if err != nil {
			return err
		}
		result, err := evaluatePackage(cmd.Context(), pkg)
		if err != nil {
			return err
		}
		printTrust(cmd.OutOrStdout(), result, true)
		return checkRequirement(result, require)
	},
}

func evaluatePackage(ctx context.Context, pkg *app.Package) (signing.TrustResult, error) {
	if appVerifyTrust != "" {
		if err := os.Setenv(signing.TrustedPublishersEnv, appVerifyTrust); err != nil {
			return signing.TrustResult{}, err
		}
	}
	if appVerifyNoDomain {
		if err := os.Setenv(signing.DomainVerifyEnv, "off"); err != nil {
			return signing.TrustResult{}, err
		}
	}
	evaluator, err := signing.NewEvaluator()
	if err != nil {
		return signing.TrustResult{}, err
	}
	manifest, err := pkg.ManifestJSON()
	if err != nil {
		return signing.TrustResult{}, err
	}
	signatures := map[string][]byte{}
	for _, name := range pkg.SignatureNames() {
		signatures[name] = pkg.Signature(name)
	}
	return evaluator.Evaluate(ctx, pkg.Manifest.ID, manifest, signatures, nil), nil
}

func printTrust(out io.Writer, result signing.TrustResult, detail bool) {
	switch result.Status {
	case signing.StatusVerified:
		_, _ = fmt.Fprintf(out, "  Trust:    verified: %s (via %s)\n", result.Publisher, strings.ReplaceAll(result.Source, "_", " "))
	case signing.StatusUnverified:
		_, _ = fmt.Fprintln(out, "  Trust:    signed, but the publisher isn't verified")
	case signing.StatusUnsigned:
		_, _ = fmt.Fprintln(out, "  Trust:    unsigned")
	case signing.StatusInvalid:
		_, _ = fmt.Fprintf(out, "  Trust:    INVALID SIGNATURE: %s\n", result.Problem)
	}
	if result.Signer != nil {
		_, _ = fmt.Fprintf(out, "  Signer:   %s (%s)\n", result.Signer.Display, result.Signer.Type)
	}
	if result.Problem != "" && result.Status != signing.StatusInvalid {
		_, _ = fmt.Fprintf(out, "  Note:     %s\n", result.Problem)
	}
	if !detail {
		return
	}
	for _, checked := range result.Signatures {
		switch {
		case checked.Signer != nil:
			_, _ = fmt.Fprintf(out, "    %s: valid, %s\n", checked.File, checked.Signer.Display)
			if checked.Signer.Type == signing.TypeEd25519 {
				_, _ = fmt.Fprintf(out, "      key id %s\n", checked.Signer.Identity)
			} else if checked.Signer.Issuer != "" {
				_, _ = fmt.Fprintf(out, "      issuer %s\n", checked.Signer.Issuer)
			}
		default:
			_, _ = fmt.Fprintf(out, "    %s: %s\n", checked.File, checked.Error)
		}
	}
}

var appManifestCmd = &cobra.Command{
	Use:   "manifest <file.rustic>",
	Short: "Print the exact manifest bytes a signature covers",
	Long:  "Prints manifest.json exactly as stored, for signing with other tools such as cosign sign-blob.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		pkg, err := readPackageFile(args[0])
		if err != nil {
			return err
		}
		manifest, err := pkg.ManifestJSON()
		if err != nil {
			return err
		}
		_, err = cmd.OutOrStdout().Write(manifest)
		return err
	},
}

var appSBOMCmd = &cobra.Command{
	Use:   "sbom <file.rustic>",
	Short: "List the software a package's agents run, from its SBOM",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if appSBOMJSON && appSBOMOSV {
			return errors.New("--check prints a table and can't be combined with --json")
		}
		pkg, err := readPackageFile(args[0])
		if err != nil {
			return err
		}
		if pkg.Manifest.SBOM == "" {
			return errors.New("the package has no SBOM; pack it without --no-lock to add one")
		}
		out := cmd.OutOrStdout()
		if appSBOMJSON {
			_, err := out.Write(pkg.File(pkg.Manifest.SBOM))
			return err
		}
		bom, err := pkg.ReadSBOM()
		if err != nil {
			return err
		}
		printSBOM(out, bom)
		if appSBOMOSV {
			report := app.NewOSVClient().Check(cmd.Context(), app.PackageURLs(bom))
			printVulnerabilities(out, report)
		}
		return nil
	},
}

func printSBOM(out io.Writer, bom *cdx.BOM) {
	summary := app.SummarizeSBOM(bom)
	_, _ = fmt.Fprintf(out, "%d packages, %d provided by the host\n", summary.Packages, summary.HostProvided)
	for _, agent := range summary.Agents {
		_, _ = fmt.Fprintf(out, "\n%s\n", agent.ClassName)
		for _, p := range agent.Packages {
			host := ""
			if p.FromHost {
				host = "  (host)"
			}
			_, _ = fmt.Fprintf(out, "  %-32s %-14s %s%s\n", p.Name, p.Version, valueOr(p.License, "licence unknown"), host)
		}
	}
	if len(summary.Images) > 0 {
		_, _ = fmt.Fprintln(out, "\nImages")
		for _, image := range summary.Images {
			_, _ = fmt.Fprintf(out, "  %s\n", image)
		}
	}
}

func printVulnerabilities(out io.Writer, report *app.VulnerabilityReport) {
	switch report.Status {
	case app.VulnStatusOK:
		_, _ = fmt.Fprintf(out, "\nNo known vulnerabilities in %d packages (OSV)\n", report.Checked)
	case app.VulnStatusUnavailable:
		_, _ = fmt.Fprintf(out, "\nVulnerability check unavailable: %s\n", report.Problem)
	case app.VulnStatusFound:
		_, _ = fmt.Fprintf(out, "\n%d known vulnerabilities (OSV):\n", max(report.Total, len(report.Items)))
		for _, v := range report.Items {
			summary := v.Summary
			if v.DetailsMissing {
				summary = "(details unavailable)"
			}
			_, _ = fmt.Fprintf(out, "  %-8s %s %s: %s %s\n", v.Severity, v.Package, v.Version, v.ID, summary)
		}
		if report.Truncated {
			_, _ = fmt.Fprintf(out, "  ...and %d more; see https://osv.dev\n", report.Total-len(report.Items))
		}
	case app.VulnStatusOff:
		_, _ = fmt.Fprintln(out, "\nVulnerability check is off")
	}
}

// printPackageTrust adds trust and software lines to `forge app inspect`.
func printPackageTrust(ctx context.Context, out io.Writer, pkg *app.Package) {
	if result, err := evaluatePackage(ctx, pkg); err == nil {
		printTrust(out, result, false)
	} else {
		_, _ = fmt.Fprintf(out, "  Trust:    couldn't check: %v\n", err)
	}
	if pkg.Manifest.Locks != nil {
		_, _ = fmt.Fprintf(out, "  Locked:   %d agent environment(s), Python %s\n", len(uniqueValues(pkg.Manifest.Locks.Environments)), pkg.Manifest.Locks.Python)
	}
	if bom, err := pkg.ReadSBOM(); err == nil && bom != nil {
		summary := app.SummarizeSBOM(bom)
		_, _ = fmt.Fprintf(out, "  SBOM:     %d packages (%d provided by the host); see forge app sbom\n", summary.Packages, summary.HostProvided)
	}
}

func init() {
	appKeygenCmd.Flags().StringVarP(&appKeygenOutput, "output", "o", "", "path and name of the key files, without extension (default ./rustic-signing)")
	appSignCmd.Flags().StringVar(&appSignKey, "key", "", "Ed25519 private key (PKCS#8 PEM) to sign with")
	appSignCmd.Flags().BoolVar(&appSignSigstore, "sigstore", false, "sign keylessly with Sigstore's public instance")
	appSignCmd.Flags().StringVar(&appSignToken, "identity-token", "", "OIDC identity token for --sigstore, or - to read it from stdin (default $SIGSTORE_ID_TOKEN or GitHub Actions)")
	appSignCmd.Flags().BoolVar(&appSignLogin, "login", false, "with --sigstore, sign in through the browser even when another identity is available")
	appSignCmd.Flags().StringVar(&appSignProvider, "oidc-provider", "", "with --sigstore sign-in, go straight to github, google or microsoft")
	appSignCmd.Flags().StringVar(&appSignBundle, "bundle", "", "attach a Sigstore bundle made with cosign sign-blob --bundle")
	appSignCmd.Flags().StringVarP(&appSignOutput, "output", "o", "", "write the signed package here instead of in place")
	appSignCmd.Flags().BoolVar(&appSignReplace, "replace", false, "remove existing signatures first")
	for _, cmd := range []*cobra.Command{appVerifyCmd, appInspectCmd} {
		cmd.Flags().StringVar(&appVerifyTrust, "trust", "", "trusted publishers file (default $FORGE_TRUSTED_PUBLISHERS or FORGE_HOME/trusted-publishers.yaml)")
		cmd.Flags().BoolVar(&appVerifyNoDomain, "no-domain-check", false, "don't check the publisher's /.well-known/rustic-publisher.json")
	}
	appVerifyCmd.Flags().StringVar(&appVerifyRequire, "require", requireNone, "fail unless the package is at least: none, signed or verified")
	appSBOMCmd.Flags().BoolVar(&appSBOMJSON, "json", false, "print the CycloneDX JSON as stored")
	appSBOMCmd.Flags().BoolVar(&appSBOMOSV, "check", false, "look up known vulnerabilities on OSV (sends package names and versions to osv.dev)")

	for _, cmd := range []*cobra.Command{appKeygenCmd, appSignCmd, appVerifyCmd, appManifestCmd, appSBOMCmd} {
		cmd.SilenceUsage = true
		AppCmd.AddCommand(cmd)
	}
}

// applyAppTrustMode validates --app-trust-mode and exports it as
// FORGE_APP_TRUST_MODE for this process and the in-process client.
func applyAppTrustMode(mode string) error {
	if mode == "" {
		mode = os.Getenv(registry.AppTrustModeEnv)
	}
	if err := registry.ValidateAppTrustMode(mode); err != nil {
		return err
	}
	if mode == "" {
		return nil
	}
	return os.Setenv(registry.AppTrustModeEnv, strings.ToLower(strings.TrimSpace(mode)))
}

// checkSignFlags checks that the sign flags choose one way to sign.
func checkSignFlags() error {
	chosen := 0
	for _, set := range []bool{appSignKey != "", appSignSigstore, appSignBundle != ""} {
		if set {
			chosen++
		}
	}
	if chosen != 1 {
		return errors.New("choose exactly one of --key, --sigstore or --bundle")
	}
	if (appSignLogin || appSignProvider != "" || appSignToken != "") && !appSignSigstore {
		return errors.New("--login, --oidc-provider and --identity-token go with --sigstore")
	}
	if appSignLogin && appSignToken != "" {
		return errors.New("choose --login or --identity-token, not both")
	}
	if appSignProvider != "" {
		if _, ok := signing.LoginProviders[strings.ToLower(appSignProvider)]; !ok {
			return fmt.Errorf("unknown --oidc-provider %q (use github, google or microsoft)", appSignProvider)
		}
	}
	return nil
}

// makeSignature signs manifest as the sign flags say and checks the new
// signature before it is written.
func makeSignature(cmd *cobra.Command, manifest []byte) (string, []byte, *signing.Signer, error) {
	var kind string
	var signature []byte
	switch {
	case appSignKey != "":
		key, err := signing.LoadPrivateKey(appSignKey)
		if err != nil {
			return "", nil, nil, err
		}
		kind = signing.TypeEd25519
		if signature, err = signing.SignEd25519(manifest, key); err != nil {
			return "", nil, nil, err
		}
	case appSignBundle != "":
		bundle, err := os.ReadFile(appSignBundle)
		if err != nil {
			return "", nil, nil, err
		}
		kind = signing.TypeSigstore
		if signature, err = signing.SigstoreBundleSignature(bundle); err != nil {
			return "", nil, nil, err
		}
	default:
		token, err := sigstoreIDToken(cmd)
		if err != nil {
			return "", nil, nil, err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 3*time.Minute)
		defer cancel()
		kind = signing.TypeSigstore
		if signature, err = signing.SignSigstore(ctx, manifest, token); err != nil {
			return "", nil, nil, err
		}
	}

	// Check the new signature before writing it.
	verifier := signing.VerifierFor(kind)
	signer, err := verifier.Verify(cmd.Context(), manifest, signature)
	if err != nil {
		return "", nil, nil, fmt.Errorf("the new signature doesn't verify: %w", err)
	}
	return kind, signature, signer, nil
}
