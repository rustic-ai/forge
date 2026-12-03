package registry

import (
	"fmt"
	"os"
	"strings"
)

// App trust modes decide which app packages Forge installs and how strictly
// it holds locked environments.
const (
	// AppTrustWarn installs unsigned and unverified packages and shows their
	// status. Locked environments may be re-resolved if the platform moved.
	AppTrustWarn = "warn"
	// AppTrustSigned requires a valid signature; the signer is pinned.
	AppTrustSigned = "signed"
	// AppTrustTrusted requires a signer the trust sources accept, and
	// refuses to re-resolve locked environments.
	AppTrustTrusted = "trusted"
)

// AppTrustModeEnv holds the app trust mode, set by --app-trust-mode.
const AppTrustModeEnv = "FORGE_APP_TRUST_MODE"

// AppTrustMode returns the configured app trust mode, warn by default.
func AppTrustMode() string {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv(AppTrustModeEnv)))
	switch mode {
	case AppTrustSigned, AppTrustTrusted:
		return mode
	}
	return AppTrustWarn
}

// ValidateAppTrustMode checks a --app-trust-mode value.
func ValidateAppTrustMode(mode string) error {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", AppTrustWarn, AppTrustSigned, AppTrustTrusted:
		return nil
	}
	return fmt.Errorf("unknown app trust mode %q (expected warn, signed or trusted)", mode)
}
