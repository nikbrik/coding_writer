package review

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	githubAPIBaseURL      = "https://api.github.com"
	githubAPIVersion      = "2026-03-10"
	githubJSONMediaType   = "application/vnd.github+json"
	githubDiffMediaType   = "application/vnd.github.v3.diff"
	githubUserAgent       = "coding-writer-ai-review"
	defaultMaxFiles       = 200
	defaultMaxDiffBytes   = 256 * 1024
	hardMaxFiles          = 1000
	hardMaxDiffBytes      = 1024 * 1024
	maxMetadataBytes      = 2 * 1024 * 1024
	maxFilesPageBytes     = 16 * 1024 * 1024
	maxCommentsPageBytes  = 8 * 1024 * 1024
	maxMutationReplyBytes = 2 * 1024 * 1024
	maxErrorBytes         = 64 * 1024
	maxCommentPages       = 10
	maxFetchAttempts      = 2
	maxReviewCommentBytes = 60 * 1024
	maxTargetLength       = 512
)

type GitHubClient struct {
	BaseURL      string
	Token        string
	HTTPClient   *http.Client
	MaxFiles     int
	MaxDiffBytes int
}

func NewGitHubClient(token string) *GitHubClient {
	return &GitHubClient{
		BaseURL:      githubAPIBaseURL,
		Token:        strings.TrimSpace(token),
		HTTPClient:   &http.Client{Timeout: 30 * time.Second},
		MaxFiles:     defaultMaxFiles,
		MaxDiffBytes: defaultMaxDiffBytes,
	}
}

func (c *GitHubClient) FetchPullRequest(ctx context.Context, repo string, number int) (PullRequest, error) {
	if err := validateRepoAndNumber(repo, number); err != nil {
		return PullRequest{}, err
	}
	var lastDrift error
	for attempt := 1; attempt <= maxFetchAttempts; attempt++ {
		metadata, err := c.fetchPullRequestMetadata(ctx, repo, number)
		if err != nil {
			return PullRequest{}, err
		}
		files, filesTruncated, err := c.fetchPullRequestFiles(ctx, repo, number, metadata.ChangedFiles)
		if err != nil {
			return PullRequest{}, err
		}
		diff, diffBytes, diffTruncated, err := c.fetchPullRequestDiff(ctx, repo, number)
		if err != nil {
			return PullRequest{}, err
		}
		current, err := c.fetchPullRequestMetadata(ctx, repo, number)
		if err != nil {
			return PullRequest{}, err
		}
		if !samePullRequestRevision(metadata, current) {
			lastDrift = fmt.Errorf("%w: pull request revision changed while fetching input (attempt %d)", ErrHeadChanged, attempt)
			continue
		}
		current.Files = files
		current.FilesTruncated = filesTruncated
		current.Diff = diff
		current.DiffBytes = diffBytes
		current.DiffTruncated = diffTruncated
		return current, nil
	}
	return PullRequest{}, lastDrift
}

func (c *GitHubClient) PublishReview(ctx context.Context, repo string, number int, expectedBaseSHA, expectedHeadSHA, markdown string) (PublishResult, error) {
	if err := validateRepoAndNumber(repo, number); err != nil {
		return PublishResult{}, err
	}
	expectedBaseSHA = strings.TrimSpace(expectedBaseSHA)
	expectedHeadSHA = strings.TrimSpace(expectedHeadSHA)
	if !validGitSHA(expectedBaseSHA) || !validGitSHA(expectedHeadSHA) {
		return PublishResult{}, fmt.Errorf("expected base and head SHAs must be full 40 or 64 character hexadecimal SHAs")
	}
	if strings.TrimSpace(c.Token) == "" {
		return PublishResult{}, fmt.Errorf("GitHub token is required to publish a review")
	}
	body, err := reviewCommentBody(markdown)
	if err != nil {
		return PublishResult{}, err
	}
	if err := c.requireExpectedRevision(ctx, repo, number, expectedBaseSHA, expectedHeadSHA); err != nil {
		return PublishResult{}, err
	}
	comment, found, err := c.findManagedComment(ctx, repo, number)
	if err != nil {
		return PublishResult{}, err
	}
	if err := c.requireExpectedRevision(ctx, repo, number, expectedBaseSHA, expectedHeadSHA); err != nil {
		return PublishResult{}, err
	}
	if found {
		updated, err := c.updateComment(ctx, repo, comment.ID, body)
		if err != nil {
			return PublishResult{}, err
		}
		if err := c.requireExpectedRevision(ctx, repo, number, expectedBaseSHA, expectedHeadSHA); err != nil {
			return PublishResult{}, fmt.Errorf("managed comment %s updated before revision drift was detected: %w", updated.HTMLURL, err)
		}
		return PublishResult{CommentURL: updated.HTMLURL, Action: PublishActionUpdated}, nil
	}
	created, err := c.createComment(ctx, repo, number, body)
	if err != nil {
		return PublishResult{}, err
	}
	if err := c.requireExpectedRevision(ctx, repo, number, expectedBaseSHA, expectedHeadSHA); err != nil {
		return PublishResult{}, fmt.Errorf("managed comment %s created before revision drift was detected: %w", created.HTMLURL, err)
	}
	return PublishResult{CommentURL: created.HTMLURL, Action: PublishActionCreated}, nil
}

func samePullRequestRevision(before, after PullRequest) bool {
	return strings.EqualFold(before.BaseSHA, after.BaseSHA) &&
		strings.EqualFold(before.HeadSHA, after.HeadSHA) &&
		before.ChangedFiles == after.ChangedFiles &&
		before.Additions == after.Additions &&
		before.Deletions == after.Deletions
}

func (c *GitHubClient) requireExpectedRevision(ctx context.Context, repo string, number int, expectedBaseSHA, expectedHeadSHA string) error {
	metadata, err := c.fetchPullRequestMetadata(ctx, repo, number)
	if err != nil {
		return err
	}
	if !strings.EqualFold(metadata.BaseSHA, expectedBaseSHA) || !strings.EqualFold(metadata.HeadSHA, expectedHeadSHA) {
		return fmt.Errorf("%w: expected base/head %s/%s, current %s/%s", ErrHeadChanged, expectedBaseSHA, expectedHeadSHA, metadata.BaseSHA, metadata.HeadSHA)
	}
	return nil
}

// ParseTarget accepts owner/repo#123, #123 or 123 with a default repository,
// owner/repo 123, and canonical https://github.com/owner/repo/pull/123 URLs.
func ParseTarget(input, defaultRepo string) (string, int, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", 0, fmt.Errorf("pull request target is required")
	}
	if len(input) > maxTargetLength {
		return "", 0, fmt.Errorf("pull request target is too long")
	}
	if strings.HasPrefix(input, "https://") || strings.HasPrefix(input, "http://") {
		return parseGitHubPullURL(input)
	}
	if fields := strings.Fields(input); len(fields) == 2 {
		number, err := parsePositiveNumber(fields[1])
		if err != nil {
			return "", 0, err
		}
		if err := validateRepo(fields[0]); err != nil {
			return "", 0, err
		}
		return fields[0], number, nil
	} else if len(fields) > 2 {
		return "", 0, fmt.Errorf("invalid pull request target")
	}
	if strings.Count(input, "#") == 1 {
		repoPart, numberPart, _ := strings.Cut(input, "#")
		repoPart = strings.TrimSpace(repoPart)
		if repoPart == "" {
			repoPart = strings.TrimSpace(defaultRepo)
		}
		number, err := parsePositiveNumber(numberPart)
		if err != nil {
			return "", 0, err
		}
		if err := validateRepo(repoPart); err != nil {
			return "", 0, err
		}
		return repoPart, number, nil
	}
	if strings.Contains(input, "#") {
		return "", 0, fmt.Errorf("invalid pull request target")
	}
	number, err := parsePositiveNumber(input)
	if err != nil {
		return "", 0, err
	}
	repo := strings.TrimSpace(defaultRepo)
	if err := validateRepo(repo); err != nil {
		return "", 0, err
	}
	return repo, number, nil
}

type githubPullRequest struct {
	Number       int    `json:"number"`
	HTMLURL      string `json:"html_url"`
	Title        string `json:"title"`
	Body         string `json:"body"`
	State        string `json:"state"`
	Additions    int    `json:"additions"`
	Deletions    int    `json:"deletions"`
	ChangedFiles int    `json:"changed_files"`
	Base         struct {
		SHA string `json:"sha"`
	} `json:"base"`
	Head struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

func (c *GitHubClient) fetchPullRequestMetadata(ctx context.Context, repo string, number int) (PullRequest, error) {
	endpoint, err := c.endpoint(repo, "pulls", strconv.Itoa(number))
	if err != nil {
		return PullRequest{}, err
	}
	var payload githubPullRequest
	if err := c.getJSON(ctx, endpoint, maxMetadataBytes, &payload); err != nil {
		return PullRequest{}, fmt.Errorf("fetch pull request metadata: %w", err)
	}
	if payload.Number != number {
		return PullRequest{}, fmt.Errorf("GitHub returned pull request #%d for requested #%d", payload.Number, number)
	}
	if !validGitSHA(payload.Base.SHA) || !validGitSHA(payload.Head.SHA) {
		return PullRequest{}, fmt.Errorf("GitHub returned an invalid base or head SHA")
	}
	if payload.Additions < 0 || payload.Deletions < 0 || payload.ChangedFiles < 0 {
		return PullRequest{}, fmt.Errorf("GitHub returned invalid pull request statistics")
	}
	return PullRequest{
		Repository:   repo,
		Number:       payload.Number,
		URL:          fmt.Sprintf("https://github.com/%s/pull/%d", repo, number),
		Title:        payload.Title,
		Body:         payload.Body,
		State:        payload.State,
		BaseSHA:      payload.Base.SHA,
		HeadSHA:      payload.Head.SHA,
		Additions:    payload.Additions,
		Deletions:    payload.Deletions,
		ChangedFiles: payload.ChangedFiles,
	}, nil
}

type githubPRFile struct {
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename"`
	Status           string `json:"status"`
	SHA              string `json:"sha"`
	Additions        int    `json:"additions"`
	Deletions        int    `json:"deletions"`
	Changes          int    `json:"changes"`
}

func (c *GitHubClient) fetchPullRequestFiles(ctx context.Context, repo string, number, changedFiles int) ([]PRFile, bool, error) {
	maxFiles := c.normalizedMaxFiles()
	files := make([]PRFile, 0, minInt(maxFiles, changedFiles))
	for page := 1; len(files) < maxFiles; page++ {
		perPage := minInt(100, maxFiles-len(files))
		endpoint, err := c.endpoint(repo, "pulls", strconv.Itoa(number), "files")
		if err != nil {
			return nil, false, err
		}
		query := endpoint.Query()
		query.Set("per_page", strconv.Itoa(perPage))
		query.Set("page", strconv.Itoa(page))
		endpoint.RawQuery = query.Encode()
		var payload []githubPRFile
		if err := c.getJSON(ctx, endpoint, maxFilesPageBytes, &payload); err != nil {
			return nil, false, fmt.Errorf("fetch pull request files page %d: %w", page, err)
		}
		for _, file := range payload {
			files = append(files, PRFile{
				Path:             file.Filename,
				PreviousFilename: file.PreviousFilename,
				Status:           file.Status,
				SHA:              file.SHA,
				Additions:        file.Additions,
				Deletions:        file.Deletions,
				Changes:          file.Changes,
			})
		}
		if len(payload) < perPage || len(files) >= changedFiles {
			break
		}
	}
	return files, changedFiles > len(files), nil
}

func (c *GitHubClient) fetchPullRequestDiff(ctx context.Context, repo string, number int) (string, int, bool, error) {
	endpoint, err := c.endpoint(repo, "pulls", strconv.Itoa(number))
	if err != nil {
		return "", 0, false, err
	}
	req, err := c.request(ctx, http.MethodGet, endpoint, nil, githubDiffMediaType)
	if err != nil {
		return "", 0, false, err
	}
	resp, err := c.do(req)
	if err != nil {
		return "", 0, false, fmt.Errorf("fetch pull request diff: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, false, responseError(resp)
	}
	limit := c.normalizedMaxDiffBytes()
	data, overflow, err := readBounded(resp.Body, int64(limit))
	if err != nil {
		return "", 0, false, fmt.Errorf("read pull request diff: %w", err)
	}
	diffBytes := len(data)
	if resp.ContentLength >= 0 {
		diffBytes = boundedInt64ToInt(resp.ContentLength)
	} else if overflow {
		diffBytes = limit + 1
	}
	if overflow {
		data = data[:limit]
	}
	data = sanitizeUTF8(data)
	return string(data), diffBytes, overflow || resp.ContentLength > int64(limit), nil
}

type githubComment struct {
	ID      int64  `json:"id"`
	Body    string `json:"body"`
	HTMLURL string `json:"html_url"`
	User    struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
}

func (c *GitHubClient) findManagedComment(ctx context.Context, repo string, number int) (githubComment, bool, error) {
	for page := 1; page <= maxCommentPages; page++ {
		endpoint, err := c.endpoint(repo, "issues", strconv.Itoa(number), "comments")
		if err != nil {
			return githubComment{}, false, err
		}
		query := endpoint.Query()
		query.Set("per_page", "100")
		query.Set("page", strconv.Itoa(page))
		endpoint.RawQuery = query.Encode()
		var comments []githubComment
		if err := c.getJSON(ctx, endpoint, maxCommentsPageBytes, &comments); err != nil {
			return githubComment{}, false, fmt.Errorf("list pull request comments page %d: %w", page, err)
		}
		for _, comment := range comments {
			if strings.Contains(comment.Body, ReviewCommentMarker) && managedBot(comment.User.Login, comment.User.Type) {
				return comment, true, nil
			}
		}
		if len(comments) < 100 {
			return githubComment{}, false, nil
		}
	}
	return githubComment{}, false, fmt.Errorf("pull request comment scan exceeded %d comments", maxCommentPages*100)
}

func (c *GitHubClient) createComment(ctx context.Context, repo string, number int, body string) (githubComment, error) {
	endpoint, err := c.endpoint(repo, "issues", strconv.Itoa(number), "comments")
	if err != nil {
		return githubComment{}, err
	}
	return c.mutateComment(ctx, http.MethodPost, endpoint, body, http.StatusCreated)
}

func (c *GitHubClient) updateComment(ctx context.Context, repo string, commentID int64, body string) (githubComment, error) {
	if commentID <= 0 {
		return githubComment{}, fmt.Errorf("invalid GitHub comment id")
	}
	endpoint, err := c.endpoint(repo, "issues", "comments", strconv.FormatInt(commentID, 10))
	if err != nil {
		return githubComment{}, err
	}
	return c.mutateComment(ctx, http.MethodPatch, endpoint, body, http.StatusOK)
}

func (c *GitHubClient) mutateComment(ctx context.Context, method string, endpoint *url.URL, body string, wantStatus int) (githubComment, error) {
	payload, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return githubComment{}, err
	}
	req, err := c.request(ctx, method, endpoint, bytes.NewReader(payload), githubJSONMediaType)
	if err != nil {
		return githubComment{}, err
	}
	resp, err := c.do(req)
	if err != nil {
		return githubComment{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != wantStatus {
		return githubComment{}, responseError(resp)
	}
	var comment githubComment
	if err := decodeBoundedJSON(resp.Body, maxMutationReplyBytes, &comment); err != nil {
		return githubComment{}, err
	}
	if comment.ID <= 0 || strings.TrimSpace(comment.HTMLURL) == "" {
		return githubComment{}, fmt.Errorf("GitHub returned an invalid comment response")
	}
	return comment, nil
}

func (c *GitHubClient) getJSON(ctx context.Context, endpoint *url.URL, maxBytes int64, dst any) error {
	req, err := c.request(ctx, http.MethodGet, endpoint, nil, githubJSONMediaType)
	if err != nil {
		return err
	}
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return responseError(resp)
	}
	return decodeBoundedJSON(resp.Body, maxBytes, dst)
}

func (c *GitHubClient) request(ctx context.Context, method string, endpoint *url.URL, body io.Reader, accept string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	req.Header.Set("User-Agent", githubUserAgent)
	if strings.TrimSpace(c.Token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(c.Token))
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

func (c *GitHubClient) do(req *http.Request) (*http.Response, error) {
	base, err := c.baseURL()
	if err != nil {
		return nil, err
	}
	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	clone := *client
	priorRedirect := clone.CheckRedirect
	clone.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if !sameOrigin(next.URL, base) {
			return fmt.Errorf("refusing cross-host GitHub redirect to %s", next.URL.Redacted())
		}
		if priorRedirect != nil {
			return priorRedirect(next, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return clone.Do(req)
}

func (c *GitHubClient) endpoint(repo string, parts ...string) (*url.URL, error) {
	if err := validateRepo(repo); err != nil {
		return nil, err
	}
	base, err := c.baseURL()
	if err != nil {
		return nil, err
	}
	owner, name, _ := strings.Cut(repo, "/")
	result := *base
	pathParts := []string{result.Path, "repos", owner, name}
	pathParts = append(pathParts, parts...)
	result.Path = path.Join(pathParts...)
	result.RawPath = ""
	result.RawQuery = ""
	result.Fragment = ""
	return &result, nil
}

func (c *GitHubClient) baseURL() (*url.URL, error) {
	raw := strings.TrimSpace(c.BaseURL)
	if raw == "" {
		raw = githubAPIBaseURL
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid GitHub API base URL: %w", err)
	}
	if (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("invalid GitHub API base URL")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return parsed, nil
}

func reviewCommentBody(markdown string) (string, error) {
	markdown = strings.TrimSpace(strings.ReplaceAll(markdown, ReviewCommentMarker, ""))
	if markdown == "" {
		return "", fmt.Errorf("review markdown is required")
	}
	body := ReviewCommentMarker + "\n\n" + markdown
	if len([]byte(body)) > maxReviewCommentBytes {
		return "", fmt.Errorf("review comment exceeds %d bytes", maxReviewCommentBytes)
	}
	return body, nil
}

func decodeBoundedJSON(reader io.Reader, maxBytes int64, dst any) error {
	data, overflow, err := readBounded(reader, maxBytes)
	if err != nil {
		return err
	}
	if overflow {
		return fmt.Errorf("GitHub JSON response exceeds %d bytes", maxBytes)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("decode GitHub JSON response: %w", err)
	}
	return nil
}

func readBounded(reader io.Reader, maxBytes int64) ([]byte, bool, error) {
	if maxBytes <= 0 {
		return nil, false, fmt.Errorf("response byte limit must be positive")
	}
	data, err := io.ReadAll(io.LimitReader(reader, maxBytes+1))
	if err != nil {
		return nil, false, err
	}
	return data, int64(len(data)) > maxBytes, nil
}

func responseError(resp *http.Response) error {
	body, _, _ := readBounded(resp.Body, maxErrorBytes)
	detail := strings.TrimSpace(string(sanitizeUTF8(body)))
	if detail == "" {
		detail = http.StatusText(resp.StatusCode)
	}
	return fmt.Errorf("GitHub API %s %s returned %d: %s", resp.Request.Method, resp.Request.URL.Redacted(), resp.StatusCode, detail)
}

func parseGitHubPullURL(raw string) (string, int, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", 0, fmt.Errorf("invalid GitHub pull request URL: %w", err)
	}
	if parsed.Scheme != "https" || !strings.EqualFold(parsed.Hostname(), "github.com") || parsed.Port() != "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", 0, fmt.Errorf("invalid GitHub pull request URL")
	}
	parts := strings.Split(strings.Trim(parsed.EscapedPath(), "/"), "/")
	if len(parts) != 4 || parts[2] != "pull" {
		return "", 0, fmt.Errorf("invalid GitHub pull request URL")
	}
	owner, err := url.PathUnescape(parts[0])
	if err != nil {
		return "", 0, fmt.Errorf("invalid GitHub pull request URL")
	}
	name, err := url.PathUnescape(parts[1])
	if err != nil {
		return "", 0, fmt.Errorf("invalid GitHub pull request URL")
	}
	numberPart, err := url.PathUnescape(parts[3])
	if err != nil {
		return "", 0, fmt.Errorf("invalid GitHub pull request URL")
	}
	repo := owner + "/" + name
	if err := validateRepo(repo); err != nil {
		return "", 0, err
	}
	number, err := parsePositiveNumber(numberPart)
	if err != nil {
		return "", 0, err
	}
	return repo, number, nil
}

func validateRepoAndNumber(repo string, number int) error {
	if err := validateRepo(repo); err != nil {
		return err
	}
	if number <= 0 {
		return fmt.Errorf("pull request number must be positive")
	}
	return nil
}

func validateRepo(repo string) error {
	if strings.TrimSpace(repo) != repo || strings.Count(repo, "/") != 1 {
		return fmt.Errorf("repository must be owner/repo")
	}
	owner, name, _ := strings.Cut(repo, "/")
	if len(owner) < 1 || len(owner) > 39 || owner[0] == '-' || owner[len(owner)-1] == '-' {
		return fmt.Errorf("invalid GitHub repository owner")
	}
	for _, ch := range owner {
		if !isASCIIAlphaNumeric(ch) && ch != '-' {
			return fmt.Errorf("invalid GitHub repository owner")
		}
	}
	if len(name) < 1 || len(name) > 100 || name == "." || name == ".." {
		return fmt.Errorf("invalid GitHub repository name")
	}
	for _, ch := range name {
		if !isASCIIAlphaNumeric(ch) && ch != '-' && ch != '_' && ch != '.' {
			return fmt.Errorf("invalid GitHub repository name")
		}
	}
	return nil
}

func parsePositiveNumber(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 10 {
		return 0, fmt.Errorf("pull request number must be positive")
	}
	for _, ch := range raw {
		if ch < '0' || ch > '9' {
			return 0, fmt.Errorf("pull request number must be positive")
		}
	}
	number64, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || number64 <= 0 {
		return 0, fmt.Errorf("pull request number must be positive")
	}
	return int(number64), nil
}

func validGitSHA(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for _, ch := range value {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') && (ch < 'A' || ch > 'F') {
			return false
		}
	}
	return true
}

func managedBot(login, userType string) bool {
	return strings.EqualFold(strings.TrimSpace(userType), "Bot") && strings.EqualFold(strings.TrimSpace(login), "github-actions[bot]")
}

func sameOrigin(left, right *url.URL) bool {
	return strings.EqualFold(left.Scheme, right.Scheme) && strings.EqualFold(left.Host, right.Host)
}

func sanitizeUTF8(data []byte) []byte {
	if utf8.Valid(data) {
		return data
	}
	return bytes.ToValidUTF8(data, []byte("\uFFFD"))
}

func isASCIIAlphaNumeric(ch rune) bool {
	return ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9'
}

func (c *GitHubClient) normalizedMaxFiles() int {
	value := c.MaxFiles
	if value <= 0 {
		value = defaultMaxFiles
	}
	return minInt(value, hardMaxFiles)
}

func (c *GitHubClient) normalizedMaxDiffBytes() int {
	if c.MaxDiffBytes <= 0 {
		return defaultMaxDiffBytes
	}
	return minInt(c.MaxDiffBytes, hardMaxDiffBytes)
}

func minInt(left, right int) int {
	if left < right {
		return left
	}
	return right
}

func boundedInt64ToInt(value int64) int {
	maxInt := int64(^uint(0) >> 1)
	if value > maxInt {
		return int(maxInt)
	}
	return int(value)
}
