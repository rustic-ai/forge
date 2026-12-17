package command

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/app/signing"
	"github.com/rustic-ai/forge/forge-go/dependencies"
)

var (
	depPackOutput    string
	depPackPublisher string
	depSignOutput    string
	depSignReplace   bool
	depVerifyRequire string
)

// DepCmd groups the commands that build and sign .rdep dependency
// implementation packages.
var DepCmd = &cobra.Command{
	Use:          "dep",
	Short:        "Build, sign and verify .rdep dependency implementation packages",
	SilenceUsage: true,
}

var depPackCmd = &cobra.Command{
	Use:   "pack <implementation.yaml>",
	Short: "Build a .rdep package from an implementation file",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		data, err := os.ReadFile(args[0])
		if err != nil {
			return err
		}
		pkg, err := dependencies.NewDepPackage(data, depPackPublisher)
		if err != nil {
			return err
		}
		if err := app.CheckImplementationFloor(pkg.Implementation); err != nil {
			return err
		}
		if err := checkDepIdentity(pkg); err != nil {
			return err
		}
		out, err := pkg.Pack()
		if err != nil {
			return err
		}
		target, err := depOutputPath(depPackOutput, pkg.FileName())
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := writeFileAtomic(target, out); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Packed %s %s (%s) to %s. Sign it with: forge dep sign %s\n",
			pkg.Manifest.ID, pkg.Manifest.Version, pkg.Manifest.ProvidedType, target, target)
		return nil
	},
}

// readDepFile reads a .rdep package and checks its id and version.
func readDepFile(path string) (*dependencies.DepPackage, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return readDepPackage(data)
}

// readDepPackage reads .rdep package bytes and checks its id and version,
// which name the files it is written to.
func readDepPackage(data []byte) (*dependencies.DepPackage, error) {
	pkg, err := dependencies.ReadDepPackage(data)
	if err != nil {
		return nil, err
	}
	if err := checkDepIdentity(pkg); err != nil {
		return nil, err
	}
	return pkg, nil
}

// checkDepIdentity refuses an implementation whose id isn't reverse-DNS or
// whose version isn't a semantic version: both name files (<id>-<version>.rdep),
// so neither may hold a path separator or "..".
func checkDepIdentity(pkg *dependencies.DepPackage) error {
	id, version := pkg.Manifest.ID, pkg.Manifest.Version
	if !app.ValidAppID(id) {
		return fmt.Errorf("implementation id %q must be reverse-DNS, such as com.example.resolver", id)
	}
	if !app.ValidAppVersion(version) || strings.ContainsAny(version, `/\`) || strings.Contains(version, "..") {
		return fmt.Errorf("implementation %s has version %q; it must be a semantic version such as 1.0.0", id, version)
	}
	return nil
}

// depOutputPath is where pack writes a package: output itself when it names
// a .rdep file, else name inside the folder output (default: the current
// folder). The file stays inside that folder.
func depOutputPath(output, name string) (string, error) {
	if strings.HasSuffix(output, dependencies.DepExtension) {
		return output, nil
	}
	dir := filepath.Clean(valueOr(output, "."))
	target := filepath.Join(dir, name)
	if filepath.Dir(target) != dir || filepath.Base(target) != name {
		return "", fmt.Errorf("refusing to write %s outside %s", name, dir)
	}
	return target, nil
}

var depSignCmd = &cobra.Command{
	Use:   "sign <file.rdep>",
	Short: "Sign a .rdep package with an Ed25519 key or Sigstore",
	Long: `Adds a signature over the package's manifest, which lists the hash of
implementation.yaml. The flags are those of 'forge app sign'.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkSignFlags(); err != nil {
			return err
		}
		pkg, err := readDepFile(args[0])
		if err != nil {
			return err
		}
		if depSignReplace {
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
		if depSignOutput != "" {
			target = depSignOutput
		}
		if err := writeFileAtomic(target, data); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Signed %s as %s (%s), written to %s\n", filepath.Base(args[0]), signer.Display, name, target)
		return nil
	},
}

var depVerifyCmd = &cobra.Command{
	Use:   "verify <file.rdep>",
	Short: "Check a .rdep package's signatures and whether its publisher is trusted",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		require := strings.ToLower(strings.TrimSpace(depVerifyRequire))
		switch require {
		case "", requireNone, requireSigned, requireVerified:
		default:
			return fmt.Errorf("unknown --require %q (use none, signed or verified)", depVerifyRequire)
		}
		pkg, err := readDepFile(args[0])
		if err != nil {
			return err
		}
		if appVerifyTrust != "" {
			if err := os.Setenv(signing.TrustedPublishersEnv, appVerifyTrust); err != nil {
				return err
			}
		}
		if appVerifyNoDomain {
			if err := os.Setenv(signing.DomainVerifyEnv, "off"); err != nil {
				return err
			}
		}
		evaluator, err := signing.NewEvaluator()
		if err != nil {
			return err
		}
		manifest, err := pkg.ManifestJSON()
		if err != nil {
			return err
		}
		result := evaluator.Evaluate(cmd.Context(), pkg.Manifest.ID, manifest, pkg.Signatures(), nil)
		out := cmd.OutOrStdout()
		_, _ = fmt.Fprintf(out, "%s %s: %s\n", pkg.Manifest.ID, pkg.Manifest.Version, pkg.Implementation.DisplayName)
		_, _ = fmt.Fprintf(out, "  Provides: %s (%s)\n", pkg.Manifest.ProvidedType, pkg.Implementation.ClassName)
		if pkg.Implementation.Package != "" {
			_, _ = fmt.Fprintf(out, "  Package:  %s\n", pkg.Implementation.Package)
		}
		printTrust(out, result, true)
		return checkRequirement(result, require)
	},
}

func init() {
	depPackCmd.Flags().StringVarP(&depPackOutput, "output", "o", "", "output file or folder (default <id>-<version>.rdep)")
	depPackCmd.Flags().StringVar(&depPackPublisher, "publisher", "", "publisher name to record in the manifest")
	depSignCmd.Flags().StringVar(&appSignKey, "key", "", "Ed25519 private key (PKCS#8 PEM) to sign with")
	depSignCmd.Flags().BoolVar(&appSignSigstore, "sigstore", false, "sign keylessly with Sigstore's public instance")
	depSignCmd.Flags().StringVar(&appSignToken, "identity-token", "", "OIDC identity token for --sigstore, or - to read it from stdin")
	depSignCmd.Flags().BoolVar(&appSignLogin, "login", false, "with --sigstore, sign in through the browser")
	depSignCmd.Flags().StringVar(&appSignProvider, "oidc-provider", "", "with --sigstore sign-in, go straight to github, google or microsoft")
	depSignCmd.Flags().StringVar(&appSignBundle, "bundle", "", "attach a Sigstore bundle made with cosign sign-blob --bundle")
	depSignCmd.Flags().StringVarP(&depSignOutput, "output", "o", "", "write the signed package here instead of in place")
	depSignCmd.Flags().BoolVar(&depSignReplace, "replace", false, "remove existing signatures first")
	depVerifyCmd.Flags().StringVar(&appVerifyTrust, "trust", "", "trusted publishers file (default $FORGE_TRUSTED_PUBLISHERS or FORGE_HOME/trusted-publishers.yaml)")
	depVerifyCmd.Flags().BoolVar(&appVerifyNoDomain, "no-domain-check", false, "don't check the publisher's /.well-known/rustic-publisher.json")
	depVerifyCmd.Flags().StringVar(&depVerifyRequire, "require", requireNone, "fail unless the package is at least: none, signed or verified")
	for _, cmd := range []*cobra.Command{depPackCmd, depSignCmd, depVerifyCmd} {
		cmd.SilenceUsage = true
		DepCmd.AddCommand(cmd)
	}
	RootCmd.AddCommand(DepCmd)
}
