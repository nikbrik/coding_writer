package providers

import (
	"strings"

	"github.com/nikbrik/coding_writer/internal/app"
)

const openRouterKeychainService = "com.nikbrik.coding-writer.openrouter"

// SaveUserCredential persists only the current user's OpenRouter credential.
// Implementations must never return the supplied credential in an error.
func SaveUserCredential(key string) error {
	if strings.TrimSpace(key) == "" {
		return app.NewError(app.CategoryValidation, "missing_api_key", "provider key is required", nil)
	}
	return saveUserCredential(key)
}
