package process

import "github.com/nikbrik/coding_writer/internal/app"

// ExchangeResult is the outcome of a process-controlled chat exchange.
type ExchangeResult struct {
	Answer         string
	Model          string
	Messages       []app.ChatMessage
	RenderedPrompt string
	Proposal       *app.MemoryProposal
	Transition     *TransitionResult
	Warnings       []string
	StagedChanges  []StagedFileChange
}

// StagedFileChange is an accepted, non-mutating proposal returned by the
// dedicated project MCP tool. The CLI turns the complete set into one PatchSet.
type StagedFileChange struct{ Path, Content, IfSHA256 string }
