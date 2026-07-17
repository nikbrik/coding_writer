package cli

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nikbrik/coding_writer/internal/app"
	"github.com/nikbrik/coding_writer/internal/providers"
	"github.com/nikbrik/coding_writer/internal/rag"
	"github.com/nikbrik/coding_writer/internal/review"
)

const reviewCommandTimeout = 5 * time.Minute

type reviewPROptions struct {
	Repository string
	Number     int
	Publish    bool
	OutputPath string
}

func reviewCommand(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{Use: "review", Short: "Review a real GitHub pull request with repository RAG"}
	prOpts := &reviewPROptions{}
	prCmd := &cobra.Command{
		Use:   "pr",
		Short: "Fetch a PR diff and generate an evidence-based AI review",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			repository := strings.TrimSpace(prOpts.Repository)
			if repository == "" {
				var err error
				repository, err = githubRepositoryForWorkspace(cmd.Context())
				if err != nil {
					return app.ErrorWithHint(app.CategoryValidation, "review_repo_required", "GitHub repository is required", "pass --repo owner/name", err)
				}
			}
			if prOpts.Number <= 0 {
				return app.NewError(app.CategoryValidation, "review_pr_required", "--number must be a positive pull request number", nil)
			}
			rt, err := newRuntime(cmd.Context(), opts)
			if err != nil {
				return err
			}
			rt.ensureProvider()
			ensureProviderDisclosure(cmd.ErrOrStderr(), rt)
			result, client, err := runPullRequestReview(cmd.Context(), rt, repository, prOpts.Number)
			if err != nil {
				return err
			}
			display := result.Markdown
			if prOpts.Publish {
				publication, err := client.PublishReview(cmd.Context(), repository, prOpts.Number, result.PullRequest.BaseSHA, result.PullRequest.HeadSHA, result.Markdown)
				if err != nil {
					return app.NewError(app.CategoryInternal, "review_publish_failed", err.Error(), err)
				}
				result.Published = true
				result.PublicationURL = publication.CommentURL
				result.PublicationMode = publication.Action
				display += fmt.Sprintf("\nPR comment: %s (%s)\n", publication.CommentURL, publication.Action)
			}
			if strings.TrimSpace(prOpts.OutputPath) != "" {
				if err := writeReviewOutput(prOpts.OutputPath, display); err != nil {
					return app.NewError(app.CategoryStorage, "review_output_write", err.Error(), err)
				}
			}
			if opts.JSON {
				return writeOutput(cmd.OutOrStdout(), true, result, "")
			}
			_, err = io.WriteString(cmd.OutOrStdout(), display)
			return err
		},
	}
	prCmd.Flags().StringVar(&prOpts.Repository, "repo", "", "GitHub repository in owner/name form; defaults to origin")
	prCmd.Flags().IntVar(&prOpts.Number, "number", 0, "pull request number")
	prCmd.Flags().BoolVar(&prOpts.Publish, "publish", false, "create or update the Coding Writer PR comment")
	prCmd.Flags().StringVar(&prOpts.OutputPath, "output", "", "also write Markdown to this path")
	cmd.AddCommand(prCmd)
	return cmd
}

func handleReviewSlashResult(ctx context.Context, diag io.Writer, rt *runtime, parts []string) (slashContextResult, error) {
	usage := "usage: /review pr <number|URL|owner/repo#number>"
	if len(parts) == 1 {
		return slashContextResult{Output: usage}, nil
	}
	index := 1
	if strings.EqualFold(parts[index], "pr") {
		index++
	}
	if index >= len(parts) || index+1 != len(parts) {
		return slashContextResult{}, app.ErrorWithHint(app.CategoryValidation, "review_target_required", "one pull request target is required", usage, nil)
	}
	defaultRepo, _ := githubRepositoryForWorkspace(ctx)
	repository, number, err := review.ParseTarget(parts[index], defaultRepo)
	if err != nil {
		return slashContextResult{}, app.ErrorWithHint(app.CategoryValidation, "review_target_invalid", err.Error(), usage, err)
	}
	rt.ensureProvider()
	ensureProviderDisclosure(diag, rt)
	callCtx, cancel := context.WithTimeout(ctx, reviewCommandTimeout)
	defer cancel()
	result, _, err := runPullRequestReview(callCtx, rt, repository, number)
	if err != nil {
		return slashContextResult{}, err
	}
	return slashContextResult{Output: strings.TrimSpace(result.Markdown)}, nil
}

func runPullRequestReview(ctx context.Context, rt *runtime, repository string, number int) (review.Result, *review.GitHubClient, error) {
	if rt == nil {
		return review.Result{}, nil, app.NewError(app.CategoryInternal, "review_runtime_missing", "review runtime is unavailable", nil)
	}
	provider := rt.ensureProvider()
	if _, fake := provider.(*providers.FakeProvider); fake {
		return review.Result{}, nil, app.ErrorWithHint(app.CategoryProvider, "review_live_provider_required", "PR review requires a live LLM provider", "unset ASSISTANT_PROVIDER and configure a live model", nil)
	}
	if strings.TrimSpace(rt.Config.ActiveModel) == "" {
		return review.Result{}, nil, app.ErrorWithHint(app.CategoryProvider, "review_model_required", "active review model is required", "set ASSISTANT_MODEL or use /model", nil)
	}
	workspace, err := gitWorkspaceRoot(ctx)
	if err != nil {
		return review.Result{}, nil, app.NewError(app.CategoryValidation, "review_workspace", "review requires a Git workspace", err)
	}
	workspaceRepository, err := githubRepositoryForGitRoot(ctx, workspace)
	if err != nil {
		return review.Result{}, nil, app.ErrorWithHint(app.CategoryValidation, "review_workspace_origin", "review requires a GitHub origin for the current workspace", "configure remote.origin.url for this checkout", err)
	}
	targetRepository, _, err := review.ParseTarget(strings.TrimSpace(repository)+"#1", "")
	if err != nil {
		return review.Result{}, nil, app.NewError(app.CategoryValidation, "review_target_invalid", err.Error(), err)
	}
	if !strings.EqualFold(targetRepository, workspaceRepository) {
		message := fmt.Sprintf("review target %s does not match workspace origin %s", targetRepository, workspaceRepository)
		return review.Result{}, nil, app.ErrorWithHint(app.CategoryValidation, "review_workspace_mismatch", message, "run cw from the matching repository checkout or review a PR from the current origin", nil)
	}
	repository = workspaceRepository
	token := firstNonEmpty(os.Getenv("GITHUB_TOKEN"), os.Getenv("GH_TOKEN"))
	client := review.NewGitHubClient(token)
	embeddingModel := firstNonEmpty(rt.Config.RAG.Model, rag.DefaultModel)
	service := review.Service{
		GitHub:     client,
		Provider:   provider,
		ProviderID: app.NormalizeProviderID(rt.Config.ActiveProviderID),
		Model:      rt.Config.ActiveModel,
		Retriever: review.WorkspaceRetriever{
			WorkspaceRoot: workspace,
			StorageRoot:   filepath.Join(workspace, ".codingwriter"),
			Embedder:      newRAGEmbedder(embeddingModel),
		},
	}
	result, err := service.Run(ctx, repository, number)
	if err != nil {
		return review.Result{}, client, app.NewError(app.CategoryInternal, "review_failed", err.Error(), err)
	}
	return result, client, nil
}

func writeReviewOutput(path, content string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to write review through symlink: %s", path)
	}
	return os.WriteFile(path, []byte(content), 0o600)
}

func githubRepositoryForWorkspace(ctx context.Context) (string, error) {
	if repository := strings.TrimSpace(os.Getenv("GITHUB_REPOSITORY")); repository != "" {
		parsed, _, err := review.ParseTarget(repository+"#1", "")
		return parsed, err
	}
	root, err := gitWorkspaceRoot(ctx)
	if err != nil {
		return "", err
	}
	return githubRepositoryForGitRoot(ctx, root)
}

func githubRepositoryForGitRoot(ctx context.Context, root string) (string, error) {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(callCtx, "git", "config", "--get", "remote.origin.url")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("read origin URL: %w", err)
	}
	return repositoryFromRemote(strings.TrimSpace(string(out)))
}

func gitWorkspaceRoot(ctx context.Context) (string, error) {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(callCtx, "git", "rev-parse", "--show-toplevel")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	root := strings.TrimSpace(string(out))
	if root == "" {
		return "", fmt.Errorf("empty Git workspace root")
	}
	return filepath.Clean(root), nil
}

func repositoryFromRemote(remote string) (string, error) {
	remote = strings.TrimSpace(strings.TrimSuffix(remote, ".git"))
	var candidate string
	switch {
	case strings.HasPrefix(remote, "git@github.com:"):
		candidate = strings.TrimPrefix(remote, "git@github.com:")
	case strings.HasPrefix(remote, "https://github.com/") || strings.HasPrefix(remote, "ssh://git@github.com/"):
		parsed, err := url.Parse(remote)
		if err != nil {
			return "", err
		}
		if !strings.EqualFold(parsed.Hostname(), "github.com") {
			return "", fmt.Errorf("origin is not github.com")
		}
		candidate = strings.Trim(parsed.Path, "/")
	default:
		return "", fmt.Errorf("unsupported GitHub origin URL")
	}
	repository, _, err := review.ParseTarget(candidate+"#1", "")
	return repository, err
}
