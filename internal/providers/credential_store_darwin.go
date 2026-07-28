//go:build darwin

package providers

import (
	"os/exec"
	"strings"

	"github.com/nikbrik/coding_writer/internal/app"
)

func LoadUserCredential() (string, bool, error) {
	cmd := exec.Command("security", "find-generic-password", "-s", openRouterKeychainService, "-a", "openrouter", "-w")
	out, err := cmd.Output()
	if err != nil {
		if _, ok := err.(*exec.ExitError); ok {
			return "", false, nil
		}
		return "", false, app.NewError(app.CategoryProvider, "credential_store", "cannot access macOS Keychain", nil)
	}
	key := strings.TrimSpace(string(out))
	return key, key != "", nil
}

func saveUserCredential(key string) error {
	// `security` receives the value only as an argument to the Keychain tool;
	// this process never logs, persists, or returns it.
	cmd := exec.Command("security", "add-generic-password", "-U", "-s", openRouterKeychainService, "-a", "openrouter", "-w", key)
	if err := cmd.Run(); err != nil {
		return app.NewError(app.CategoryProvider, "credential_store", "cannot save key in macOS Keychain", nil)
	}
	return nil
}
