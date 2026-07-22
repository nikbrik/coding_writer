package process

import "strings"

func hasNonEmpty(items []string) bool {
	for _, item := range items {
		if strings.TrimSpace(item) != "" {
			return true
		}
	}
	return false
}

// Artifact paths are exact identifiers. Whitespace may be part of a legal
// repository path, so callers must not trim it when checking presence.
func hasExactNonEmpty(items []string) bool {
	for _, item := range items {
		if item != "" {
			return true
		}
	}
	return false
}

func hasAnyNonEmpty(items ...[]string) bool {
	for _, group := range items {
		if hasNonEmpty(group) {
			return true
		}
	}
	return false
}
