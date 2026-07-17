package review

import "errors"

const (
	// ReviewCommentMarker identifies the single comment managed by the PR review pipeline.
	ReviewCommentMarker = "<!-- coding-writer-ai-review -->"

	PublishActionCreated = "created"
	PublishActionUpdated = "updated"
)

var ErrHeadChanged = errors.New("pull request head changed")

// PullRequest is the bounded, review-safe GitHub pull request input.
type PullRequest struct {
	Repository     string   `json:"repository"`
	Number         int      `json:"number"`
	URL            string   `json:"url"`
	Title          string   `json:"title"`
	Body           string   `json:"body,omitempty"`
	State          string   `json:"state"`
	BaseSHA        string   `json:"base_sha"`
	HeadSHA        string   `json:"head_sha"`
	Additions      int      `json:"additions"`
	Deletions      int      `json:"deletions"`
	ChangedFiles   int      `json:"changed_files"`
	Files          []PRFile `json:"files"`
	Diff           string   `json:"diff"`
	DiffBytes      int      `json:"diff_bytes"`
	DiffTruncated  bool     `json:"diff_truncated"`
	FilesTruncated bool     `json:"files_truncated"`
}

// PRFile describes one changed file without retaining the per-file patch.
// The unified diff is held once in PullRequest.Diff.
type PRFile struct {
	Path             string `json:"path"`
	PreviousFilename string `json:"previous_filename,omitempty"`
	Status           string `json:"status"`
	SHA              string `json:"sha,omitempty"`
	Additions        int    `json:"additions"`
	Deletions        int    `json:"deletions"`
	Changes          int    `json:"changes"`
}

type PublishResult struct {
	CommentURL string `json:"comment_url"`
	Action     string `json:"action"`
}
