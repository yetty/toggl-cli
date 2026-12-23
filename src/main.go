package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/syslog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

var version = "dev"

// --- Types and constants ---

type Config struct {
	Toggl struct {
		APIKey      string `yaml:"api_key"`
		WorkspaceID int    `yaml:"workspace_id"`
		ProjectID   int    `yaml:"project_id"`
	} `yaml:"toggl"`
	Claude struct {
		Command string `yaml:"command"`
		Model   string `yaml:"model"`
	} `yaml:"claude"`
	Git struct {
		User string `yaml:"user"`
	} `yaml:"git"`
	Repositories []string                 `yaml:"repositories"`
	Projects     map[string]ProjectConfig `yaml:"projects"`
	Calendar     CalendarConfig           `yaml:"calendar"`
}

type CalendarConfig struct {
	ID                string   `yaml:"id"`
	APIKey            string   `yaml:"api_key"`
	EventNames        []string `yaml:"event_names"`
	MonthlyHourBudget float64  `yaml:"monthly_hour_budget"`
	ProjectIDs        []int    `yaml:"project_ids"`
}

func (c CalendarConfig) Enabled() bool {
	return c.ID != "" && c.APIKey != "" && len(c.EventNames) > 0 && c.MonthlyHourBudget > 0
}

type ProjectConfig struct {
	ProjectID    int      `yaml:"project_id"`
	Repositories []string `yaml:"repositories"`
}

type TogglTimeEntry struct {
	ID          int       `json:"id"`
	Start       time.Time `json:"start"`
	Stop        time.Time `json:"stop"`
	Workspace   int       `json:"workspace_id"`
	Project     int       `json:"project_id"`
	Description string    `json:"description"`
}

type ProjectCommit struct {
	ProjectName string
	ProjectID   int
	RepoName    string
	RepoPath    string
	Subject     string
	Time        time.Time
}

type ProjectSplit struct {
	EntryID     int
	ProjectName string
	ProjectID   int
	Description string
	Start       time.Time
	Stop        time.Time
	Duration    time.Duration
}

type CalendarEvent struct {
	Summary string
	Start   time.Time
	End     time.Time
}

func (e CalendarEvent) Duration() time.Duration {
	if e.End.Before(e.Start) {
		return 0
	}
	return e.End.Sub(e.Start)
}

type WorkloadStatus struct {
	Worked            time.Duration
	Planned           time.Duration
	ElapsedPlanned    time.Duration
	TodayPlanned      time.Duration
	FuturePlanned     time.Duration
	RemainingRequired time.Duration
	RecommendedToday  time.Duration
	MonthlyHourBudget float64
}

type googleCalendarDateTime struct {
	DateTime string `json:"dateTime"`
	Date     string `json:"date"`
}

type googleCalendarEvent struct {
	Summary string                 `json:"summary"`
	Start   googleCalendarDateTime `json:"start"`
	End     googleCalendarDateTime `json:"end"`
}

type googleCalendarEventsResponse struct {
	Items []googleCalendarEvent `json:"items"`
}

const worklogFile = "toggl-worklog.txt"

const (
	defaultClaudeCommand = "claude"
	defaultClaudeModel   = "haiku"
	claudeTimeout        = 2 * time.Minute
)

const badSummaryText = "Sure! Please provide the details of your commits so I can generate a concise summary for you."

const summarySystemPrompt = `You summarize Git commits and work logs for Toggl time entry descriptions.
Infer the one to three highest-impact outcomes from the supplied commits and work log.
For each selected outcome, state a concrete action and the affected capability, feature, or defect.
Include an issue identifier only when it identifies a selected high-impact outcome; do not list every issue or pull request.
Prefer substantive implementation work over process noise. Ignore OpenSpec proposals and archives, merge commits, dependency updates, localisation churn, and configuration-only changes unless no substantive work is present.
Write one readable line, maximum 280 characters. Use concise clauses separated by semicolons where useful.
Avoid vague phrases such as "OpenSpec changes", "various updates", "implemented improvements", and "merged PRs" unless unavoidable.`

// --- Global vars ---

var (
	cfg             Config
	cfgPath         string
	togglBaseURL    = "https://api.track.toggl.com/api/v9/"
	calendarBaseURL = "https://www.googleapis.com/calendar/v3/"
	nowFunc         = time.Now
)

// --- Logging ---

// logOut is the destination for diagnostic logs. It is nil until initLogging
// runs (only from main), so tests and library use never emit log noise.
var logOut io.Writer

// initLogging routes logs to syslog, falling back to a file when syslog is
// unavailable. Individual command output stays on stdout/stderr; these logs
// persist separately for debugging.
func initLogging() {
	if w, err := syslog.New(syslog.LOG_INFO|syslog.LOG_USER, "toggl"); err == nil {
		logOut = w
		return
	}
	if f, err := os.OpenFile(filepath.Join(os.TempDir(), "toggl.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644); err == nil {
		logOut = f
	}
}

func logf(format string, args ...interface{}) {
	if logOut == nil {
		return
	}
	message := fmt.Sprintf(format, args...)
	if _, ok := logOut.(*syslog.Writer); ok {
		// syslog adds its own timestamp, host, tag, and pid.
		fmt.Fprintln(logOut, message)
		return
	}
	fmt.Fprintf(logOut, "%s toggl[%d]: %s\n", time.Now().Format(time.RFC3339), os.Getpid(), message)
}

// --- Config loading ---

func loadConfig() error {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	cfgPath = filepath.Join(homeDir, ".toggl.yaml")
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return err
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return err
	}
	return nil
}

// --- API clients ---

func togglRequest(method, path string, body io.Reader) ([]byte, error) {
	req, _ := http.NewRequest(method, togglBaseURL+path, body)
	req.SetBasicAuth(cfg.Toggl.APIKey, "api_token")
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

func togglRequestChecked(method, path string, body io.Reader) ([]byte, error) {
	req, _ := http.NewRequest(method, togglBaseURL+path, body)
	req.SetBasicAuth(cfg.Toggl.APIKey, "api_token")
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := strings.TrimSpace(string(data))
		if len(detail) > 300 {
			detail = detail[:300]
		}
		logf("toggl %s %s -> %s %s", method, path, resp.Status, detail)
		return nil, &togglAPIError{StatusCode: resp.StatusCode, Status: resp.Status, Detail: detail}
	}
	return data, nil
}

// togglAPIError is a non-2xx response from the Toggl API.
type togglAPIError struct {
	StatusCode int
	Status     string
	Detail     string
}

func (e *togglAPIError) Error() string {
	if e.Detail == "" {
		return fmt.Sprintf("Toggl API error: %s", e.Status)
	}
	return fmt.Sprintf("Toggl API error: %s: %s", e.Status, e.Detail)
}

// togglMayHaveApplied reports whether a failed write may still have been
// stored by Toggl: only a 4xx response says for sure that Toggl rejected it.
// Timeouts, connection resets, 5xx responses and unreadable replies can all
// follow a write that Toggl applied.
func togglMayHaveApplied(err error) bool {
	var apiErr *togglAPIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode < 400 || apiErr.StatusCode >= 500
	}
	return true
}

// runClaude executes the Claude Code CLI with args, feeding stdin, and
// returns its stdout. Tests replace it to avoid spawning a real process.
var runClaude = func(command string, args []string, stdin string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), claudeTimeout)
	defer cancel()
	// Run in a fresh private (0700) directory, outside any project, so no
	// CLAUDE.md or project settings leak in and nobody else can plant them.
	dir, err := os.MkdirTemp("", "toggl-claude-")
	if err != nil {
		return "", fmt.Errorf("claude CLI: create work dir: %w", err)
	}
	defer os.RemoveAll(dir)
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if len(detail) > 300 {
			detail = detail[:300]
		}
		if ctx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("claude CLI timed out after %s", claudeTimeout)
		}
		if detail != "" {
			return "", fmt.Errorf("claude CLI failed: %v: %s", err, detail)
		}
		return "", fmt.Errorf("claude CLI failed: %v", err)
	}
	return stdout.String(), nil
}

func claudeSummarize(text string) (string, error) {
	command := cfg.Claude.Command
	if command == "" {
		command = defaultClaudeCommand
	}
	model := cfg.Claude.Model
	if model == "" {
		model = defaultClaudeModel
	}
	args := []string{
		"--print",
		"--output-format", "text",
		"--model", model,
		"--no-session-persistence",
		"--tools", "",
		"--strict-mcp-config",
		"--setting-sources", "",
		"--system-prompt", summarySystemPrompt,
	}
	userPrompt := `Here are the commits I made in my repositories:

` + text + `

Generate a one-line Toggl description.`

	out, err := runClaude(command, args, userPrompt)
	if err != nil {
		logf("claude summarize failed model=%s: %v", model, err)
		return "", err
	}
	summary := strings.TrimSpace(out)
	if summary == "" {
		return "", fmt.Errorf("claude CLI returned an empty summary")
	}
	logf("claude summarize ok model=%s", model)
	return summary, nil
}

// --- Helper functions ---

func worklogPath() string {
	return filepath.Join(os.TempDir(), worklogFile)
}

func expandRepoPath(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	if path == "~" {
		return home
	}
	return filepath.Join(home, strings.TrimPrefix(path, "~/"))
}

func currentMonthBounds(now time.Time) (time.Time, time.Time) {
	loc := now.Location()
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc)
	return start, start.AddDate(0, 1, 0)
}

func nextMonthBounds(now time.Time) (time.Time, time.Time) {
	_, currentEnd := currentMonthBounds(now)
	return currentEnd, currentEnd.AddDate(0, 1, 0)
}

func currentDayBounds(now time.Time) (time.Time, time.Time) {
	loc := now.Location()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	return start, start.AddDate(0, 0, 1)
}

func configuredCalendarProjectIDs() []int {
	if len(cfg.Calendar.ProjectIDs) > 0 {
		return cfg.Calendar.ProjectIDs
	}
	ids := map[int]bool{}
	if cfg.Toggl.ProjectID != 0 {
		ids[cfg.Toggl.ProjectID] = true
	}
	for _, project := range cfg.Projects {
		if project.ProjectID != 0 {
			ids[project.ProjectID] = true
		}
	}
	result := make([]int, 0, len(ids))
	for id := range ids {
		result = append(result, id)
	}
	sort.Ints(result)
	return result
}

func parseCalendarDateTime(value string, loc *time.Location) (time.Time, error) {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, err
	}
	return parsed.In(loc), nil
}

func filterMatchingTimedEvents(items []googleCalendarEvent, eventNames []string, loc *time.Location) ([]CalendarEvent, error) {
	allowed := map[string]bool{}
	for _, name := range eventNames {
		allowed[name] = true
	}

	events := make([]CalendarEvent, 0, len(items))
	for _, item := range items {
		if !allowed[item.Summary] || item.Start.DateTime == "" || item.End.DateTime == "" {
			continue
		}
		start, err := parseCalendarDateTime(item.Start.DateTime, loc)
		if err != nil {
			return nil, err
		}
		end, err := parseCalendarDateTime(item.End.DateTime, loc)
		if err != nil {
			return nil, err
		}
		if !end.After(start) {
			continue
		}
		events = append(events, CalendarEvent{Summary: item.Summary, Start: start, End: end})
	}
	return events, nil
}

func fetchCalendarEvents(start, end time.Time) ([]CalendarEvent, error) {
	params := url.Values{}
	params.Set("key", cfg.Calendar.APIKey)
	params.Set("timeMin", start.Format(time.RFC3339))
	params.Set("timeMax", end.Format(time.RFC3339))
	params.Set("singleEvents", "true")
	params.Set("orderBy", "startTime")
	path := fmt.Sprintf("calendars/%s/events?%s", url.PathEscape(cfg.Calendar.ID), params.Encode())
	req, err := http.NewRequest("GET", calendarBaseURL+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Google Calendar API error: %s", resp.Status)
	}
	var result googleCalendarEventsResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return filterMatchingTimedEvents(result.Items, cfg.Calendar.EventNames, start.Location())
}

func fetchWorkedDuration(start, end time.Time, projectIDs []int) (time.Duration, error) {
	entries, err := listTimeEntries(start.Format(time.RFC3339), end.Format(time.RFC3339))
	if err != nil {
		return 0, err
	}
	allowed := map[int]bool{}
	for _, id := range projectIDs {
		allowed[id] = true
	}
	var total time.Duration
	for _, entry := range entries {
		if !allowed[entry.Project] || entry.Stop.IsZero() || !entry.Stop.After(entry.Start) {
			continue
		}
		total += entry.Stop.Sub(entry.Start)
	}
	return total, nil
}

func calculateWorkloadStatus(monthlyHourBudget float64, worked time.Duration, events []CalendarEvent, now time.Time) WorkloadStatus {
	dayStart, dayEnd := currentDayBounds(now)
	budget := time.Duration(monthlyHourBudget * float64(time.Hour))
	status := WorkloadStatus{Worked: worked, MonthlyHourBudget: monthlyHourBudget}
	for _, event := range events {
		duration := event.Duration()
		status.Planned += duration
		if event.End.After(dayStart) && event.Start.Before(dayEnd) {
			status.TodayPlanned += duration
		} else if !event.Start.Before(dayEnd) {
			status.FuturePlanned += duration
		} else {
			status.ElapsedPlanned += duration
		}
	}
	status.RemainingRequired = budget - worked
	if status.RemainingRequired < 0 {
		status.RemainingRequired = 0
	}
	status.RecommendedToday = status.RemainingRequired - status.FuturePlanned
	if status.RecommendedToday < 0 {
		status.RecommendedToday = 0
	}
	return status
}

func sumCalendarEventDurations(events []CalendarEvent) time.Duration {
	var total time.Duration
	for _, event := range events {
		total += event.Duration()
	}
	return total
}

func loadWorkloadStatus() (WorkloadStatus, error) {
	return loadWorkloadStatusAt(nowFunc())
}

func loadWorkloadStatusAt(now time.Time) (WorkloadStatus, error) {
	monthStart, monthEnd := currentMonthBounds(now)
	events, err := fetchCalendarEvents(monthStart, monthEnd)
	if err != nil {
		return WorkloadStatus{}, fmt.Errorf("calendar workload: %w", err)
	}
	worked, err := fetchWorkedDuration(monthStart, monthEnd, configuredCalendarProjectIDs())
	if err != nil {
		return WorkloadStatus{}, fmt.Errorf("calendar workload: %w", err)
	}
	return calculateWorkloadStatus(cfg.Calendar.MonthlyHourBudget, worked, events, now), nil
}

func loadNextMonthPlannedDuration() (time.Duration, error) {
	return loadNextMonthPlannedDurationAt(nowFunc())
}

func loadNextMonthPlannedDurationAt(now time.Time) (time.Duration, error) {
	nextMonthStart, nextMonthEnd := nextMonthBounds(now)
	events, err := fetchCalendarEvents(nextMonthStart, nextMonthEnd)
	if err != nil {
		return 0, fmt.Errorf("calendar workload: %w", err)
	}
	return sumCalendarEventDurations(events), nil
}

func formatDurationHours(d time.Duration) string {
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	return fmt.Sprintf("%.1fh", d.Hours())
}

func printCalendarStartHint(status WorkloadStatus) {
	if status.RecommendedToday == 0 {
		fmt.Println("Work today to stay on track: no additional work needed")
		return
	}
	fmt.Printf("Work today to stay on track: %s\n", formatDurationHours(status.RecommendedToday))
}

func printCalendarOverview(status WorkloadStatus) {
	fmt.Println("┌─ Calendar workload ─────────────────────────")
	fmt.Printf("│ Worked this month:        %s / %.1fh\n", formatDurationHours(status.Worked), status.MonthlyHourBudget)
	fmt.Printf("│ Planned calendar time:    %s\n", formatDurationHours(status.Planned))
	fmt.Printf("│ Remaining required work:  %s\n", formatDurationHours(status.RemainingRequired))
	fmt.Printf("│ Future planned work:      %s\n", formatDurationHours(status.FuturePlanned))
	fmt.Printf("│ Recommended today:        %s\n", formatDurationHours(status.RecommendedToday))
	fmt.Println("└──────────────────────────────────────────────")
}

func printTrackCalendarOverview(status WorkloadStatus, nextMonthPlanned time.Duration) {
	result := "below"
	if nextMonthPlanned >= time.Duration(status.MonthlyHourBudget*float64(time.Hour)) {
		result = "meets"
	}
	fmt.Println("┌─ Calendar workload ─────────────────────────")
	fmt.Printf("│ Worked this month:        %s / %.1fh\n", formatDurationHours(status.Worked), status.MonthlyHourBudget)
	fmt.Printf("│ Planned calendar time:    %s\n", formatDurationHours(status.Planned))
	fmt.Printf("│ Remaining required work:  %s\n", formatDurationHours(status.RemainingRequired))
	fmt.Printf("│ Future planned work:      %s\n", formatDurationHours(status.FuturePlanned))
	fmt.Printf("│ Recommended today:        %s\n", formatDurationHours(status.RecommendedToday))
	fmt.Printf("│ Next month planned work: %s (%s expected %.1fh)\n", formatDurationHours(nextMonthPlanned), result, status.MonthlyHourBudget)
	fmt.Println("└──────────────────────────────────────────────")
}

func printCalendarResult(status WorkloadStatus, err error) {
	if err != nil {
		fmt.Printf("Calendar workload error: %v\n", err)
		return
	}
	printCalendarOverview(status)
}

func gitLogBaseArgs(repo string) []string {
	return []string{"-C", repo, "log", "--all"}
}

func getCurrentEntry() (TogglTimeEntry, error) {
	data, err := togglRequest("GET", "me/time_entries/current", nil)
	if err != nil {
		return TogglTimeEntry{}, err
	}
	var entry TogglTimeEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		return TogglTimeEntry{}, err
	}
	if entry.ID == 0 {
		return TogglTimeEntry{}, fmt.Errorf("no running timer")
	}
	return entry, nil
}

func stopEntry(entry *TogglTimeEntry) error {
	entry.Stop = nowFunc()
	body, _ := json.Marshal(entry)
	_, err := togglRequestChecked("PUT", fmt.Sprintf("workspaces/%d/time_entries/%d", entry.Workspace, entry.ID), bytes.NewBuffer(body))
	return err
}

func createTimeEntry(split ProjectSplit, description string, workspaceID int) (int, error) {
	// Toggl rejects entries whose duration does not exactly equal stop - start
	// ("Stop and duration mismatch"). Format and duration must be derived from
	// the same second-precision values, because split boundaries can carry
	// sub-second precision from midpoint math and nowFunc().
	start := split.Start.Truncate(time.Second)
	stop := split.Stop.Truncate(time.Second)
	if stop.Before(start) {
		stop = start
	}

	reqBody := struct {
		WorkspaceID int    `json:"workspace_id"`
		ProjectID   int    `json:"project_id"`
		Description string `json:"description"`
		CreatedWith string `json:"created_with"`
		Start       string `json:"start"`
		Stop        string `json:"stop"`
		Duration    int    `json:"duration"`
	}{
		WorkspaceID: workspaceID,
		ProjectID:   split.ProjectID,
		Description: description,
		CreatedWith: "toggl-cli",
		Start:       start.Format(time.RFC3339),
		Stop:        stop.Format(time.RFC3339),
		Duration:    int(stop.Sub(start).Seconds()),
	}

	body, _ := json.Marshal(reqBody)
	data, err := togglRequestChecked("POST", fmt.Sprintf("workspaces/%d/time_entries", workspaceID), bytes.NewBuffer(body))
	if err != nil {
		return 0, err
	}
	var created TogglTimeEntry
	if err := json.Unmarshal(data, &created); err != nil {
		return 0, err
	}
	return created.ID, nil
}

// gitCommit is one commit returned by userCommits.
type gitCommit struct {
	Hash    string
	Time    time.Time
	Subject string
}

// coAuthorGrepPattern matches a Co-authored-by trailer line that names the
// configured git user. It is a basic regular expression, like --author, so a
// user pattern such as `Jane Doe\|jane@example.com` works in both queries.
func coAuthorGrepPattern(user string) string {
	return `^Co-authored-by:.*\(` + user + `\)`
}

// userCommits returns the commits in repo within the entry window that the
// configured git user authored or co-authored through a Co-authored-by
// trailer. git combines --author and --grep with AND, so it runs one query for
// each and merges the results by hash. Commits are ordered newest first.
// --basic-regexp keeps both patterns basic even when the user's gitconfig sets
// grep.patternType to extended or perl.
func userCommits(repo string, entry TogglTimeEntry) ([]gitCommit, error) {
	base := append(gitLogBaseArgs(repo),
		"--basic-regexp",
		fmt.Sprintf("--since=%s", entry.Start.Format(time.RFC3339)),
		fmt.Sprintf("--until=%s", entry.Stop.Format(time.RFC3339)),
		"--pretty=format:%H%x09%cI%x09%s",
	)
	queries := [][]string{
		{fmt.Sprintf("--author=%s", cfg.Git.User)},
		{"--regexp-ignore-case", fmt.Sprintf("--grep=%s", coAuthorGrepPattern(cfg.Git.User))},
	}

	repoName := filepath.Base(repo)
	seen := map[string]bool{}
	var commits []gitCommit
	for _, query := range queries {
		args := append(append([]string(nil), base...), query...)
		out, err := exec.Command("git", args...).Output()
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if line == "" {
				continue
			}
			parts := strings.SplitN(line, "\t", 3)
			if len(parts) != 3 {
				fmt.Fprintf(os.Stderr, "Warning: skipping malformed git log line in %s: %s\n", repoName, line)
				continue
			}
			if seen[parts[0]] {
				continue
			}
			commitTime, err := time.Parse(time.RFC3339, parts[1])
			if err != nil {
				fmt.Fprintf(os.Stderr, "Warning: skipping commit with malformed timestamp in %s: %s\n", repoName, parts[1])
				continue
			}
			seen[parts[0]] = true
			commits = append(commits, gitCommit{Hash: parts[0], Time: commitTime, Subject: parts[2]})
		}
	}
	sort.SliceStable(commits, func(i, j int) bool { return commits[i].Time.After(commits[j].Time) })
	return commits, nil
}

// repoSkipReason explains why git could not read a configured repository.
func repoSkipReason(repo string, err error) string {
	if _, statErr := os.Stat(repo); os.IsNotExist(statErr) {
		return "path not found"
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && strings.Contains(string(exitErr.Stderr), "not a git repository") {
		return "not a git repository"
	}
	return err.Error()
}

// warnedRepos holds the repositories already warned about in this run, so a
// command that scans many entries warns about each broken repository once.
var warnedRepos = map[string]bool{}

func resetRepoWarnings() {
	warnedRepos = map[string]bool{}
}

func warnSkippedRepo(repo string, err error) {
	key := filepath.Clean(repo)
	if warnedRepos[key] {
		return
	}
	warnedRepos[key] = true
	fmt.Fprintf(os.Stderr, "Warning: skipping %s (%s)\n", filepath.Base(repo), repoSkipReason(repo, err))
}

// commitRepositories returns every configured repository: the top-level
// `repositories` list followed by each project's repositories, by project
// name. A path listed more than once is returned once.
func commitRepositories() []string {
	paths := append([]string(nil), cfg.Repositories...)
	projectNames := make([]string, 0, len(cfg.Projects))
	for projectName := range cfg.Projects {
		projectNames = append(projectNames, projectName)
	}
	sort.Strings(projectNames)
	for _, projectName := range projectNames {
		paths = append(paths, cfg.Projects[projectName].Repositories...)
	}

	seen := map[string]bool{}
	var repos []string
	for _, path := range paths {
		repo := filepath.Clean(expandRepoPath(path))
		if seen[repo] {
			continue
		}
		seen[repo] = true
		repos = append(repos, repo)
	}
	return repos
}

// collectCommits collects the user's commit subjects from every configured
// repository. It is the fallback when no commit maps to a Toggl project.
func collectCommits(entry TogglTimeEntry) []string {
	var allCommits []string
	for _, repo := range commitRepositories() {
		commits, err := userCommits(repo, entry)
		if err != nil {
			warnSkippedRepo(repo, err)
			continue
		}
		if len(commits) == 0 {
			continue
		}
		subjects := make([]string, 0, len(commits))
		for _, commit := range commits {
			subjects = append(subjects, commit.Subject)
		}
		allCommits = append(allCommits, fmt.Sprintf("Repository: %s\n%s", filepath.Base(repo), strings.Join(subjects, "\n")))
	}
	return allCommits
}

func collectProjectCommits(entry TogglTimeEntry) []ProjectCommit {
	var commits []ProjectCommit
	projectNames := make([]string, 0, len(cfg.Projects))
	for projectName := range cfg.Projects {
		projectNames = append(projectNames, projectName)
	}
	sort.Strings(projectNames)

	for _, projectName := range projectNames {
		project := cfg.Projects[projectName]
		for _, repoPath := range project.Repositories {
			repo := expandRepoPath(repoPath)
			repoCommits, err := userCommits(repo, entry)
			if err != nil {
				warnSkippedRepo(repo, err)
				continue
			}
			for _, commit := range repoCommits {
				commits = append(commits, ProjectCommit{
					ProjectName: projectName,
					ProjectID:   project.ProjectID,
					RepoName:    filepath.Base(repo),
					RepoPath:    repo,
					Subject:     commit.Subject,
					Time:        commit.Time,
				})
			}
		}
	}
	sort.Slice(commits, func(i, j int) bool {
		if !commits[i].Time.Equal(commits[j].Time) {
			return commits[i].Time.Before(commits[j].Time)
		}
		if commits[i].ProjectName != commits[j].ProjectName {
			return commits[i].ProjectName < commits[j].ProjectName
		}
		if commits[i].ProjectID != commits[j].ProjectID {
			return commits[i].ProjectID < commits[j].ProjectID
		}
		if commits[i].RepoName != commits[j].RepoName {
			return commits[i].RepoName < commits[j].RepoName
		}
		return commits[i].Subject < commits[j].Subject
	})
	return commits
}

func formatProjectCommits(commits []ProjectCommit) []string {
	formatted := make([]string, 0, len(commits))
	for _, commit := range commits {
		formatted = append(formatted, fmt.Sprintf("Project: %s\nRepository: %s\n%s", commit.ProjectName, commit.RepoName, commit.Subject))
	}
	return formatted
}

func filterProjectCommits(commits []ProjectCommit, split ProjectSplit) []ProjectCommit {
	var filtered []ProjectCommit
	for _, commit := range commits {
		if commit.ProjectName == split.ProjectName && commit.ProjectID == split.ProjectID {
			filtered = append(filtered, commit)
		}
	}
	return filtered
}

func filterMappedCommits(commits []ProjectCommit) []ProjectCommit {
	var filtered []ProjectCommit
	for _, commit := range commits {
		if commit.ProjectID != 0 {
			filtered = append(filtered, commit)
		}
	}
	return filtered
}

func dedupeCommits(commits []ProjectCommit) []ProjectCommit {
	seen := map[string]bool{}
	var result []ProjectCommit
	for _, commit := range commits {
		// Key intentionally omits RepoName: identical (project, time, subject)
		// entries from different clones describe the same commit.
		key := fmt.Sprintf("%d\x00%s\x00%s", commit.ProjectID, commit.Time.UTC().Format(time.RFC3339), commit.Subject)
		if seen[key] {
			continue
		}
		seen[key] = true
		result = append(result, commit)
	}
	return result
}

func describeProjectSplits(splits []ProjectSplit, commits []ProjectCommit, reader *bufio.Reader) ([]ProjectSplit, bool) {
	for i, split := range splits {
		projectCommits := filterProjectCommits(commits, split)
		promptText := buildPromptText(formatProjectCommits(projectCommits), "")
		description := getDescriptionFromReader(promptText, reader)
		if description == "" {
			return splits, false
		}
		splits[i].Description = description
	}
	return splits, true
}

// entryProposal is a proposed description for a time entry. When the user's
// commits map to configured projects, Splits holds one described split per
// project; otherwise Description holds a single description for the entry.
type entryProposal struct {
	Splits      []ProjectSplit
	Description string
}

// proposeEntryDescription collects the user's commits in the entry window and
// proposes a description. stop, fill-empty-descriptions and repair-summaries
// all use it, so they see the same commits. It returns false when no
// description was obtained.
func proposeEntryDescription(entry TogglTimeEntry, worklog string, reader *bufio.Reader) (entryProposal, bool) {
	if len(cfg.Projects) > 0 {
		combined := dedupeCommits(collectProjectCommits(entry))
		mapped := filterMappedCommits(combined)
		splits := calculateProjectSplits(entry, mapped)
		logf("entry %d: project commits=%d mapped=%d splits=%d", entry.ID, len(combined), len(mapped), len(splits))
		if len(splits) > 0 {
			splits, ok := describeProjectSplits(splits, mapped, reader)
			return entryProposal{Splits: splits}, ok
		}
	}

	return proposeSingleDescription(entry, worklog, reader)
}

// proposeSingleDescription proposes one description for the whole entry from
// the commits in every configured repository, without splitting it by project.
func proposeSingleDescription(entry TogglTimeEntry, worklog string, reader *bufio.Reader) (entryProposal, bool) {
	commits := collectCommits(entry)
	description := getDescriptionFromReader(buildPromptText(commits, worklog), reader)
	return entryProposal{Description: description}, description != ""
}

func calculateProjectSplits(entry TogglTimeEntry, commits []ProjectCommit) []ProjectSplit {
	if len(commits) == 0 {
		return nil
	}

	sortedCommits := append([]ProjectCommit(nil), commits...)
	sort.SliceStable(sortedCommits, func(i, j int) bool {
		if !sortedCommits[i].Time.Equal(sortedCommits[j].Time) {
			return sortedCommits[i].Time.Before(sortedCommits[j].Time)
		}
		if sortedCommits[i].ProjectName != sortedCommits[j].ProjectName {
			return sortedCommits[i].ProjectName < sortedCommits[j].ProjectName
		}
		if sortedCommits[i].ProjectID != sortedCommits[j].ProjectID {
			return sortedCommits[i].ProjectID < sortedCommits[j].ProjectID
		}
		if sortedCommits[i].RepoName != sortedCommits[j].RepoName {
			return sortedCommits[i].RepoName < sortedCommits[j].RepoName
		}
		return sortedCommits[i].Subject < sortedCommits[j].Subject
	})

	type projectKey struct {
		ProjectName string
		ProjectID   int
	}

	projectOrder := make([]projectKey, 0, len(sortedCommits))
	durations := map[projectKey]time.Duration{}
	seen := map[projectKey]bool{}
	for i, commit := range sortedCommits {
		key := projectKey{ProjectName: commit.ProjectName, ProjectID: commit.ProjectID}
		if !seen[key] {
			seen[key] = true
			projectOrder = append(projectOrder, key)
		}

		start := entry.Start
		if i > 0 {
			previous := sortedCommits[i-1]
			start = previous.Time.Add(commit.Time.Sub(previous.Time) / 2)
		}
		stop := entry.Stop
		if i < len(sortedCommits)-1 {
			next := sortedCommits[i+1]
			stop = commit.Time.Add(next.Time.Sub(commit.Time) / 2)
		}
		durations[key] += stop.Sub(start)
	}

	splits := make([]ProjectSplit, 0, len(projectOrder))
	start := entry.Start
	for _, project := range projectOrder {
		stop := start.Add(durations[project])
		splits = append(splits, ProjectSplit{
			ProjectName: project.ProjectName,
			ProjectID:   project.ProjectID,
			Start:       start,
			Stop:        stop,
			Duration:    stop.Sub(start),
		})
		start = stop
	}
	splits[len(splits)-1].Stop = entry.Stop
	splits[len(splits)-1].Duration = entry.Stop.Sub(splits[len(splits)-1].Start)
	return splits
}

func readWorklog() string {
	if data, err := os.ReadFile(worklogPath()); err == nil {
		return string(data)
	}
	return ""
}

func buildPromptText(commits []string, worklog string) string {
	var sections []string
	if len(commits) > 0 {
		sections = append(sections, fmt.Sprintf("Git commits:\n%s", strings.Join(commits, "\n\n")))
	}
	if strings.TrimSpace(worklog) != "" {
		sections = append(sections, fmt.Sprintf("Work log:\n%s", strings.TrimSpace(worklog)))
	}
	return strings.Join(sections, "\n\n")
}

func promptManualDescription(prompt string) string {
	return promptManualDescriptionFromReader(prompt, bufio.NewReader(os.Stdin))
}

func promptManualDescriptionFromReader(prompt string, reader *bufio.Reader) string {
	fmt.Print(prompt)
	line, _ := reader.ReadString('\n')
	summary := strings.TrimSpace(line)
	if summary == "" {
		fmt.Println("Skipped description.")
	}
	return summary
}

func getDescriptionFromReader(promptText string, reader *bufio.Reader) string {
	if strings.TrimSpace(promptText) == "" {
		return promptManualDescriptionFromReader("No commits or work log entries found. Enter description manually (or press Enter to skip): ", reader)
	}

	prompt := fmt.Sprintf("Summarize these git commits and work log:\n\n%s", promptText)
	summary, err := claudeSummarize(prompt)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		fmt.Printf("\nCollected data:\n%s\n\n", promptText)
		summary = promptManualDescriptionFromReader("AI summarization failed. Enter description manually (or press Enter to skip): ", reader)
		if summary == "" {
			fmt.Println("Skipped description. Check that the `claude` CLI is installed and logged in.")
		}
	}
	return summary
}

func isBadSummary(description string) bool {
	description = strings.TrimSpace(description)
	if description == badSummaryText {
		return true
	}
	return description == "Sure! Please provide the details of your commits so I can generate a summary for your Toggl time entry."
}

func updateEntryDescription(entry TogglTimeEntry, description string) error {
	entry.Description = description
	workspaceID := entry.Workspace
	if workspaceID == 0 {
		workspaceID = cfg.Toggl.WorkspaceID
	}
	body, _ := json.Marshal(entry)
	_, err := togglRequestChecked("PUT", fmt.Sprintf("workspaces/%d/time_entries/%d", workspaceID, entry.ID), bytes.NewBuffer(body))
	return err
}

// applyProjectSplits writes splits to Toggl. It creates the entries for the
// later splits first and only then shortens and relabels the original entry
// with the first split, so a failed create leaves the original unchanged and a
// rerun finds it again. Entries created before a failure are deleted again.
func applyProjectSplits(entry TogglTimeEntry, splits []ProjectSplit, description string) ([]ProjectSplit, error) {
	if len(splits) == 0 {
		return nil, updateEntryDescription(entry, description)
	}
	workspaceID := entry.Workspace
	if workspaceID == 0 {
		workspaceID = cfg.Toggl.WorkspaceID
	}

	var created []int
	for i := 1; i < len(splits); i++ {
		splitDescription := splits[i].Description
		if splitDescription == "" {
			splitDescription = description
		}
		entryID, err := createTimeEntry(splits[i], splitDescription, workspaceID)
		if err != nil {
			logf("split[%d] create failed project=%s(%d) start=%s stop=%s duration=%s: %v", i, splits[i].ProjectName, splits[i].ProjectID, splits[i].Start.Format(time.RFC3339Nano), splits[i].Stop.Format(time.RFC3339Nano), splits[i].Duration, err)
			if togglMayHaveApplied(err) {
				// The entry ID is unknown, so it cannot be rolled back, and a
				// rerun would create it again.
				fmt.Fprintf(os.Stderr, "Warning: Toggl may have stored split entry for project %s (%d) %s - %s %q despite the error; check Toggl for an extra entry before rerunning\n", splits[i].ProjectName, splits[i].ProjectID, splits[i].Start.Truncate(time.Second).Format(time.RFC3339), splits[i].Stop.Truncate(time.Second).Format(time.RFC3339), splitDescription)
			}
			deleteCreatedEntries(workspaceID, created)
			return nil, fmt.Errorf("split creation failed for project %s (%d): %w", splits[i].ProjectName, splits[i].ProjectID, err)
		}
		created = append(created, entryID)
		splits[i].EntryID = entryID
		logf("split[%d] created entry=%d project=%s(%d)", i, entryID, splits[i].ProjectName, splits[i].ProjectID)
	}

	first := splits[0]
	original := entry
	entry.Project = first.ProjectID
	entry.Start = first.Start
	entry.Stop = first.Stop
	firstDescription := first.Description
	if firstDescription == "" {
		firstDescription = description
	}
	entry.Description = firstDescription
	if err := updateEntryDescription(entry, firstDescription); err != nil {
		logf("split update failed entry=%d project=%s(%d): %v", entry.ID, first.ProjectName, first.ProjectID, err)
		// The client can see an error for an update Toggl applied (a timeout
		// or reset after the write). Deleting the other splits then would lose
		// their time, so read the entry back: roll back when it still has its
		// old time range, keep the splits when it has the new one.
		stored, checkErr := fetchTimeEntry(entry.ID)
		switch {
		case checkErr != nil:
			logf("split update check failed entry=%d: %v", entry.ID, checkErr)
			fmt.Fprintf(os.Stderr, "Warning: could not check entry %d after a failed update; kept split entries %v, check them in Toggl: %v\n", entry.ID, created, checkErr)
		case sameTimeRange(stored, entry) && !sameTimeRange(entry, original):
			logf("split update applied despite error entry=%d", entry.ID)
			splits[0].EntryID = entry.ID
			return splits, nil
		case sameTimeRange(stored, original):
			deleteCreatedEntries(workspaceID, created)
		default:
			logf("split update check found unexpected range entry=%d start=%s stop=%s", entry.ID, stored.Start.Format(time.RFC3339), stored.Stop.Format(time.RFC3339))
			fmt.Fprintf(os.Stderr, "Warning: entry %d changed unexpectedly after a failed update; kept split entries %v, check them in Toggl\n", entry.ID, created)
		}
		return nil, fmt.Errorf("original split update failed for project %s (%d): %w", first.ProjectName, first.ProjectID, err)
	}
	splits[0].EntryID = entry.ID
	logf("split[0] updated entry=%d project=%s(%d) start=%s stop=%s", entry.ID, first.ProjectName, first.ProjectID, first.Start.Format(time.RFC3339), first.Stop.Format(time.RFC3339))
	return splits, nil
}

// fetchTimeEntry reads one time entry back from Toggl.
func fetchTimeEntry(id int) (TogglTimeEntry, error) {
	data, err := togglRequestChecked("GET", fmt.Sprintf("me/time_entries/%d", id), nil)
	if err != nil {
		return TogglTimeEntry{}, err
	}
	var stored TogglTimeEntry
	if err := json.Unmarshal(data, &stored); err != nil {
		return TogglTimeEntry{}, err
	}
	return stored, nil
}

// sameTimeRange compares start and stop at whole seconds, the precision Toggl
// stores, so a stop taken from nowFunc() matches what Toggl returns.
func sameTimeRange(a, b TogglTimeEntry) bool {
	return a.Start.Truncate(time.Second).Equal(b.Start.Truncate(time.Second)) &&
		a.Stop.Truncate(time.Second).Equal(b.Stop.Truncate(time.Second))
}

// deleteCreatedEntries removes split entries created before a later step
// failed, so the original entry is the only record of that time again. A
// failed delete is reported on stderr with the entry ID to remove by hand.
func deleteCreatedEntries(workspaceID int, ids []int) {
	for _, id := range ids {
		if _, err := togglRequestChecked("DELETE", fmt.Sprintf("workspaces/%d/time_entries/%d", workspaceID, id), nil); err != nil {
			logf("split rollback failed entry=%d: %v", id, err)
			fmt.Fprintf(os.Stderr, "Warning: could not delete split entry %d after a failed split; delete it in Toggl: %v\n", id, err)
		}
	}
}

func printProjectSplitSummary(splits []ProjectSplit) {
	fmt.Println("Stopped tracking. Split into:")
	printAppliedSplits(splits)
	fmt.Println("Summary saved.")
}

// printAppliedSplits lists the Toggl entries that applyProjectSplits wrote.
func printAppliedSplits(splits []ProjectSplit) {
	for _, split := range splits {
		fmt.Printf("- entry %d | %s (project %d) | %s -> %s | %s\n", split.EntryID, split.ProjectName, split.ProjectID, split.Start.Format(time.RFC3339), split.Stop.Format(time.RFC3339), split.Duration)
	}
}

func printEntrySummary(entry TogglTimeEntry) {
	fmt.Println("Stopped tracking. Entry:")
	fmt.Printf("- entry %d | project %d | %s -> %s | %s\n", entry.ID, entry.Project, entry.Start.Format(time.RFC3339), entry.Stop.Format(time.RFC3339), entry.Stop.Sub(entry.Start))
	fmt.Println("Summary saved.")
}

func listTimeEntries(start, end string) ([]TogglTimeEntry, error) {
	path := fmt.Sprintf("me/time_entries?start_date=%s&end_date=%s", url.QueryEscape(start), url.QueryEscape(end))
	data, err := togglRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}
	var entries []TogglTimeEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func isFillableEmptyDescriptionEntry(entry TogglTimeEntry) bool {
	return strings.TrimSpace(entry.Description) == "" && !entry.Stop.IsZero() && entry.Stop.After(entry.Start)
}

func confirmBackfillDescription(reader *bufio.Reader) bool {
	fmt.Print("Save this description? [y/N]: ")
	line, _ := reader.ReadString('\n')
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}

// entryHeader names an existing entry before the CLI asks anything about it.
func entryHeader(entry TogglTimeEntry) string {
	project := "no project"
	if entry.Project != 0 {
		project = fmt.Sprintf("project %d", entry.Project)
	}
	return fmt.Sprintf("Entry %d (%s - %s, %s)", entry.ID, entry.Start.Format(time.RFC3339), entry.Stop.Format(time.RFC3339), project)
}

func printEntryProposal(proposal entryProposal) {
	if len(proposal.Splits) == 0 {
		fmt.Printf("Proposed description: %s\n", proposal.Description)
		return
	}
	fmt.Println("Proposed split:")
	for _, split := range proposal.Splits {
		fmt.Printf("- %s (project %d) | %s -> %s | %s\n", split.ProjectName, split.ProjectID, split.Start.Format(time.RFC3339), split.Stop.Format(time.RFC3339), split.Description)
	}
}

func fillEmptyDescriptionsCmd() *cobra.Command {
	var startDate, endDate string
	cmd := &cobra.Command{
		Use:   "fill-empty-descriptions",
		Short: "Find empty Toggl descriptions and propose replacements",
		RunE: func(cmd *cobra.Command, args []string) error {
			resetRepoWarnings()
			if (startDate == "") != (endDate == "") {
				return fmt.Errorf("--start and --end must be provided together")
			}
			if startDate == "" {
				now := nowFunc()
				startDate = now.AddDate(0, 0, -7).Format(time.RFC3339)
				endDate = now.Format(time.RFC3339)
			}
			if _, err := time.Parse(time.RFC3339, startDate); err != nil {
				return fmt.Errorf("invalid --start: %w", err)
			}
			if _, err := time.Parse(time.RFC3339, endDate); err != nil {
				return fmt.Errorf("invalid --end: %w", err)
			}

			entries, err := listTimeEntries(startDate, endDate)
			if err != nil {
				return err
			}

			reader := bufio.NewReader(os.Stdin)
			scanned := len(entries)
			blank := 0
			proposed := 0
			updated := 0
			skipped := 0

			for _, entry := range entries {
				if strings.TrimSpace(entry.Description) != "" {
					continue
				}
				blank++
				if !isFillableEmptyDescriptionEntry(entry) {
					skipped++
					continue
				}

				fmt.Println(entryHeader(entry))
				proposal, ok := proposeEntryDescription(entry, "", reader)
				if !ok {
					fmt.Printf("Skipped entry %d.\n", entry.ID)
					skipped++
					continue
				}

				proposed++
				printEntryProposal(proposal)
				if !confirmBackfillDescription(reader) {
					skipped++
					continue
				}

				if _, err := applyProjectSplits(entry, proposal.Splits, proposal.Description); err != nil {
					return err
				}
				updated++
			}

			if blank == 0 {
				fmt.Println("No empty descriptions found.")
			}
			fmt.Printf("Scanned entries: %d\n", scanned)
			fmt.Printf("Blank descriptions: %d\n", blank)
			fmt.Printf("Proposed descriptions: %d\n", proposed)
			fmt.Printf("Updated entries: %d\n", updated)
			fmt.Printf("Skipped entries: %d\n", skipped)
			return nil
		},
	}
	cmd.Flags().StringVar(&startDate, "start", "", "start date/time to scan (RFC3339)")
	cmd.Flags().StringVar(&endDate, "end", "", "end date/time to scan (RFC3339)")
	return cmd
}

// --- Commands ---

func whoamiCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "whoami",
		Short: "Show current Toggl user info",
		RunE: func(cmd *cobra.Command, args []string) error {
			data, err := togglRequest("GET", "me", nil)
			if err != nil {
				return err
			}

			// API v9 GET /me returns the user object directly (no data envelope).
			var user struct {
				ID       int    `json:"id"`
				Email    string `json:"email"`
				Fullname string `json:"fullname"`
			}
			if err := json.Unmarshal(data, &user); err != nil {
				return err
			}

			fmt.Printf("User ID: %d\nFull Name: %s\nEmail: %s\n", user.ID, user.Fullname, user.Email)
			return nil
		},
	}
}

func projectsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "projects",
		Short: "List all projects with their IDs",
		RunE: func(cmd *cobra.Command, args []string) error {
			path := fmt.Sprintf("workspaces/%d/projects", cfg.Toggl.WorkspaceID)
			data, err := togglRequest("GET", path, nil)
			if err != nil {
				return err
			}

			var projects []struct {
				ID   int    `json:"id"`
				Name string `json:"name"`
			}

			if err := json.Unmarshal(data, &projects); err != nil {
				return err
			}

			if len(projects) == 0 {
				fmt.Println("No projects found in this workspace.")
				return nil
			}

			fmt.Println("Projects:")
			for _, p := range projects {
				fmt.Printf("ID: %d  Name: %s\n", p.ID, p.Name)
			}

			return nil
		},
	}
}

func startCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "start",
		Short: "Start Toggl tracker",
		RunE: func(cmd *cobra.Command, args []string) error {
			reqBody := struct {
				WorkspaceID int    `json:"workspace_id"`
				ProjectID   int    `json:"project_id"`
				CreatedWith string `json:"created_with"`
				Start       string `json:"start"`
				Duration    int    `json:"duration"`
			}{
				WorkspaceID: cfg.Toggl.WorkspaceID,
				ProjectID:   cfg.Toggl.ProjectID,
				CreatedWith: "toggl-cli",
				Start:       nowFunc().UTC().Format(time.RFC3339),
				Duration:    -1,
			}

			body, _ := json.Marshal(reqBody)
			_, err := togglRequest("POST", fmt.Sprintf("workspaces/%d/time_entries", cfg.Toggl.WorkspaceID), bytes.NewBuffer(body))
			if err != nil {
				return err
			}

			fmt.Println("Started tracking")
			if cfg.Calendar.Enabled() {
				status, err := loadWorkloadStatus()
				if err != nil {
					fmt.Printf("Calendar workload error: %v\n", err)
				} else {
					printCalendarStartHint(status)
				}
			}
			return nil
		},
	}
}

func stopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop Toggl tracker and summarize commits",
		RunE: func(cmd *cobra.Command, args []string) error {
			resetRepoWarnings()
			entry, err := getCurrentEntry()
			if err != nil {
				return err
			}
			logf("stop: current entry id=%d workspace=%d project=%d start=%s", entry.ID, entry.Workspace, entry.Project, entry.Start.Format(time.RFC3339))

			if err := stopEntry(&entry); err != nil {
				return err
			}
			logf("stop: stopped entry id=%d stop=%s", entry.ID, entry.Stop.Format(time.RFC3339Nano))

			var calendarStatus WorkloadStatus
			var calendarErr error
			if cfg.Calendar.Enabled() {
				calendarStatus, calendarErr = loadWorkloadStatus()
			}

			worklog := readWorklog()
			logf("stop: worklog=%d bytes", len(worklog))
			proposal, ok := proposeEntryDescription(entry, worklog, bufio.NewReader(os.Stdin))
			if !ok {
				os.Remove(worklogPath())
				fmt.Println("Stopped tracking. No summary saved.")
				if cfg.Calendar.Enabled() {
					printCalendarResult(calendarStatus, calendarErr)
				}
				return nil
			}

			appliedSplits, err := applyProjectSplits(entry, proposal.Splits, proposal.Description)
			if err != nil {
				return err
			}
			os.Remove(worklogPath())

			if len(appliedSplits) > 0 {
				printProjectSplitSummary(appliedSplits)
			} else {
				printEntrySummary(entry)
			}
			if cfg.Calendar.Enabled() {
				printCalendarResult(calendarStatus, calendarErr)
			}
			return nil
		},
	}
}

func trackCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "track",
		Short: "Show calendar workload budget status",
		RunE: func(cmd *cobra.Command, args []string) error {
			if !cfg.Calendar.Enabled() {
				return fmt.Errorf("calendar workload tracking is not configured")
			}

			now := nowFunc()
			status, err := loadWorkloadStatusAt(now)
			if err != nil {
				return err
			}
			nextMonthPlanned, err := loadNextMonthPlannedDurationAt(now)
			if err != nil {
				return err
			}
			printTrackCalendarOverview(status, nextMonthPlanned)
			return nil
		},
	}
}

func repairSummariesCmd() *cobra.Command {
	var startDate, endDate string
	cmd := &cobra.Command{
		Use:   "repair-summaries",
		Short: "Repair Toggl entries saved with the empty-commit AI response",
		RunE: func(cmd *cobra.Command, args []string) error {
			resetRepoWarnings()
			if startDate == "" || endDate == "" {
				return fmt.Errorf("--start and --end are required")
			}

			entries, err := listTimeEntries(startDate, endDate)
			if err != nil {
				return err
			}

			reader := bufio.NewReader(os.Stdin)
			repaired := 0
			for _, entry := range entries {
				if !isBadSummary(entry.Description) {
					continue
				}

				fmt.Println(entryHeader(entry))
				// An entry that already has a project may have been set by
				// hand: only replace its description, never move or split it.
				propose := proposeEntryDescription
				if entry.Project != 0 {
					propose = proposeSingleDescription
				}
				proposal, ok := propose(entry, "", reader)
				if !ok {
					fmt.Printf("Skipped entry %d.\n", entry.ID)
					continue
				}

				applied, err := applyProjectSplits(entry, proposal.Splits, proposal.Description)
				if err != nil {
					return err
				}
				if len(applied) > 0 {
					fmt.Printf("Repaired entry %d. Split into:\n", entry.ID)
					printAppliedSplits(applied)
				} else {
					fmt.Printf("Repaired entry %d.\n", entry.ID)
				}
				repaired++
			}

			fmt.Printf("Repaired %d entries.\n", repaired)
			return nil
		},
	}
	cmd.Flags().StringVar(&startDate, "start", "", "start date/time to scan (RFC3339)")
	cmd.Flags().StringVar(&endDate, "end", "", "end date/time to scan (RFC3339)")
	return cmd
}

func logCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "log [MESSAGE]",
		Short: "Log a message for current work session",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			message := args[0]
			timestamp := time.Now().Format(time.RFC3339)
			logEntry := fmt.Sprintf("[%s] %s\n", timestamp, message)

			file, err := os.OpenFile(worklogPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
			if err != nil {
				return fmt.Errorf("failed to open log file: %v", err)
			}
			defer file.Close()

			if _, err := file.WriteString(logEntry); err != nil {
				return fmt.Errorf("failed to write to log file: %v", err)
			}

			fmt.Printf("Logged: %s\n", message)
			return nil
		},
	}
}

// --- Main ---

func rootCmd() *cobra.Command {
	root := &cobra.Command{Use: "toggl", Version: version}
	root.AddCommand(startCmd(), stopCmd(), trackCmd(), logCmd(), whoamiCmd(), projectsCmd(), repairSummariesCmd(), fillEmptyDescriptionsCmd())
	return root
}

func main() {
	initLogging()
	logf("start version=%s args=%v", version, os.Args[1:])

	if err := loadConfig(); err != nil {
		logf("config load failed: %v", err)
		fmt.Println("Error loading config:", err)
		os.Exit(1)
	}
	logf("config loaded from %s (calendar enabled=%t, projects=%d)", cfgPath, cfg.Calendar.Enabled(), len(cfg.Projects))

	if err := rootCmd().Execute(); err != nil {
		logf("command failed: %v", err)
		fmt.Println("Error:", err)
		os.Exit(1)
	}
	logf("exit ok")
}
