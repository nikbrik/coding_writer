package tui

import (
	"context"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

type providerAuthBackend struct {
	*fakeBackend
	savedProvider string
	savedKey      string
}

func (b *providerAuthBackend) SaveProviderCredential(_ context.Context, providerID, key string) error {
	b.savedProvider = providerID
	b.savedKey = key
	return nil
}

func TestProviderAuthMasksKeyAndDoesNotAppendItToEvents(t *testing.T) {
	backend := &providerAuthBackend{fakeBackend: &fakeBackend{}}
	m := NewModel(context.Background(), backend)
	m.providerAuth = &ProviderAuthRequest{ProviderID: "openrouter"}
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("secret-value")})
	updated := next.(Model)
	if got := updated.input.Value(); got != strings.Repeat("•", len("secret-value")) {
		t.Fatalf("input leaked credential: %q", got)
	}
	for _, event := range updated.events {
		if strings.Contains(event.Detail, "secret-value") || strings.Contains(event.Title, "secret-value") {
			t.Fatalf("credential leaked into event: %+v", event)
		}
	}
	msg := updated.saveProviderCredential("openrouter", string(updated.providerKey))()
	if _, ok := msg.(providerCredentialSavedMsg); !ok {
		t.Fatalf("unexpected credential save message: %T", msg)
	}
	if backend.savedProvider != "openrouter" || backend.savedKey != "secret-value" {
		t.Fatalf("masked input did not reach dedicated backend: provider=%q key=%q", backend.savedProvider, backend.savedKey)
	}
}
