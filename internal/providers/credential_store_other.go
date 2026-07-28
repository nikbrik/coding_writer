//go:build !darwin

package providers

import "github.com/nikbrik/coding_writer/internal/app"

func LoadUserCredential() (string, bool, error) { return "", false, nil }

func saveUserCredential(string) error {
	return app.NewError(app.CategoryProvider, "credential_store_unsupported", "persistent provider credentials are supported through macOS Keychain only", nil)
}
