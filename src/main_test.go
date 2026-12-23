package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

var realRunClaude = runClaude

func TestMain(m *testing.M) {
	// Never spawn the real claude CLI from tests unless a test stubs it.
	runClaude = func(string, []string, string) (string, error) {
		return "", errors.New("claude CLI not stubbed in test")
	}
	os.Exit(m.Run())
}

func stubClaude(t *testing.T, fn func(command string, args []string, stdin string) (string, error)) {
	t.Helper()
	old := runClaude
	runClaude = fn
	t.Cleanup(func() { runClaude = old })
}

func argValue(args []string, flag string) (string, bool) {
	for i, arg := range args {
		if arg == flag && i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

func TestClaudeSummarizeRunsNonInteractiveCLIWithInstructions(t *testing.T) {
	oldCfg := cfg
	defer func() { cfg = oldCfg }()
	cfg = Config{}
	cfg.Claude.Model = "test-model"

	stubClaude(t, func(command string, args []string, stdin string) (string, error) {
		if command != "claude" {
			t.Errorf("command = %q, want claude", command)
		}
		for _, flag := range []string{"--print", "--no-session-persistence", "--strict-mcp-config"} {
			if !slices.Contains(args, flag) {
				t.Errorf("args missing %s: %q", flag, args)
			}
		}
		if model, _ := argValue(args, "--model"); model != "test-model" {
			t.Errorf("model = %q, want test-model", model)
		}
		if tools, ok := argValue(args, "--tools"); !ok || tools != "" {
			t.Errorf("tools must be disabled, got %q (present=%v)", tools, ok)
		}
		systemPrompt, _ := argValue(args, "--system-prompt")
		for _, instruction := range []string{
			"one to three highest-impact outcomes",
			"state a concrete action and the affected capability, feature, or defect",
			"issue identifier only when it identifies a selected high-impact outcome",
			"OpenSpec proposals and archives, merge commits, dependency updates",
			"Write one readable line",
			"maximum 280 characters",
		} {
			if !strings.Contains(systemPrompt, instruction) {
				t.Errorf("system prompt missing %q: %q", instruction, systemPrompt)
			}
		}
		if !strings.Contains(stdin, "feat: filter projects") {
			t.Errorf("stdin missing commit text: %q", stdin)
		}
		return "  Added project filtering\n", nil
	})

	description, err := claudeSummarize("feat: filter projects")
	if err != nil {
		t.Fatalf("claudeSummarize returned error: %v", err)
	}
	if description != "Added project filtering" {
		t.Fatalf("description = %q, want trimmed response", description)
	}
}

func TestClaudeSummarizeDefaultsCommandAndModel(t *testing.T) {
	oldCfg := cfg
	defer func() { cfg = oldCfg }()
	cfg = Config{}

	stubClaude(t, func(command string, args []string, stdin string) (string, error) {
		if command != defaultClaudeCommand {
			t.Errorf("command = %q, want %q", command, defaultClaudeCommand)
		}
		if model, _ := argValue(args, "--model"); model != defaultClaudeModel {
			t.Errorf("model = %q, want %q", model, defaultClaudeModel)
		}
		return "ok", nil
	})
	if _, err := claudeSummarize("x"); err != nil {
		t.Fatalf("claudeSummarize returned error: %v", err)
	}

	cfg.Claude.Command = "/opt/bin/claude"
	stubClaude(t, func(command string, args []string, stdin string) (string, error) {
		if command != "/opt/bin/claude" {
			t.Errorf("command = %q, want configured path", command)
		}
		return "ok", nil
	})
	if _, err := claudeSummarize("x"); err != nil {
		t.Fatalf("claudeSummarize returned error: %v", err)
	}
}

func TestClaudeSummarizeFailsOnErrorOrEmptyOutput(t *testing.T) {
	stubClaude(t, func(string, []string, string) (string, error) {
		return "", errors.New("boom")
	})
	if _, err := claudeSummarize("x"); err == nil {
		t.Fatal("expected error when CLI fails")
	}

	stubClaude(t, func(string, []string, string) (string, error) {
		return "  \n", nil
	})
	if _, err := claudeSummarize("x"); err == nil {
		t.Fatal("expected error on empty output")
	}
}

func TestRunClaudeUsesPrivateWorkDir(t *testing.T) {
	out, err := realRunClaude("sh", []string{"-c", "pwd; stat -c %a ."}, "")
	if err != nil {
		t.Fatalf("runClaude: %v", err)
	}
	lines := strings.Fields(out)
	if len(lines) != 2 || lines[1] != "700" || !strings.Contains(lines[0], "toggl-claude-") {
		t.Fatalf("work dir = %q, want private toggl-claude-* dir with mode 700", out)
	}
	if _, err := os.Stat(lines[0]); !os.IsNotExist(err) {
		t.Fatalf("work dir %s not removed after run", lines[0])
	}
}

func TestRunClaudeReportsStderrOnFailure(t *testing.T) {
	_, err := realRunClaude("sh", []string{"-c", "echo nope >&2; exit 3"}, "")
	if err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("err = %v, want stderr detail", err)
	}
	out, err := realRunClaude("cat", nil, "hello")
	if err != nil || out != "hello" {
		t.Fatalf("runClaude(cat) = %q, %v; want stdin echoed", out, err)
	}
}

func TestCalendarConfigEnabledOnlyWhenRequiredFieldsPresent(t *testing.T) {
	var c Config
	if c.Calendar.Enabled() {
		t.Fatal("calendar tracking should be disabled when calendar config is absent")
	}

	c.Calendar.ID = "primary@example.com"
	c.Calendar.APIKey = "calendar-api-key"
	c.Calendar.EventNames = []string{"Deep Work"}
	c.Calendar.MonthlyHourBudget = 42
	if !c.Calendar.Enabled() {
		t.Fatal("calendar tracking should be enabled when required fields are present")
	}
}

func TestFilterMappedCommitsDropsUnmapped(t *testing.T) {
	commits := []ProjectCommit{
		{ProjectName: "a", ProjectID: 1, Subject: "kept"},
		{ProjectName: "", ProjectID: 0, Subject: "dropped"},
	}
	filtered := filterMappedCommits(commits)
	if len(filtered) != 1 || filtered[0].Subject != "kept" {
		t.Fatalf("filtered = %+v, want only mapped commit", filtered)
	}
}

func TestDedupeCommitsRemovesCrossSourceDuplicates(t *testing.T) {
	when := time.Date(2026, 6, 9, 10, 30, 0, 0, time.UTC)
	commits := []ProjectCommit{
		{ProjectName: "voicesense", ProjectID: 1, RepoName: "svc", Subject: "feat: same", Time: when},
		{ProjectName: "voicesense", ProjectID: 1, RepoName: "svc", Subject: "feat: same", Time: when},
		{ProjectName: "voicesense", ProjectID: 1, RepoName: "other", Subject: "feat: same", Time: when},
		{ProjectName: "voicesense", ProjectID: 1, RepoName: "svc", Subject: "feat: other", Time: when},
	}
	deduped := dedupeCommits(commits)
	if len(deduped) != 2 {
		t.Fatalf("deduped %d commits, want 2: %+v", len(deduped), deduped)
	}
}

func TestMonthAndDayBoundariesUseLocalTime(t *testing.T) {
	loc := time.FixedZone("local", 2*60*60)
	now := time.Date(2026, time.June, 9, 15, 30, 0, 0, loc)

	monthStart, monthEnd := currentMonthBounds(now)
	if want := time.Date(2026, time.June, 1, 0, 0, 0, 0, loc); !monthStart.Equal(want) {
		t.Fatalf("month start = %s, want %s", monthStart, want)
	}
	if want := time.Date(2026, time.July, 1, 0, 0, 0, 0, loc); !monthEnd.Equal(want) {
		t.Fatalf("month end = %s, want %s", monthEnd, want)
	}

	dayStart, dayEnd := currentDayBounds(now)
	if want := time.Date(2026, time.June, 9, 0, 0, 0, 0, loc); !dayStart.Equal(want) {
		t.Fatalf("day start = %s, want %s", dayStart, want)
	}
	if want := time.Date(2026, time.June, 10, 0, 0, 0, 0, loc); !dayEnd.Equal(want) {
		t.Fatalf("day end = %s, want %s", dayEnd, want)
	}
}

func TestNextMonthBoundsUseLocalTimeAcrossYearBoundary(t *testing.T) {
	loc := time.FixedZone("local", 2*60*60)
	now := time.Date(2026, time.December, 31, 15, 30, 0, 0, loc)

	nextStart, nextEnd := nextMonthBounds(now)
	if want := time.Date(2027, time.January, 1, 0, 0, 0, 0, loc); !nextStart.Equal(want) {
		t.Fatalf("next month start = %s, want %s", nextStart, want)
	}
	if want := time.Date(2027, time.February, 1, 0, 0, 0, 0, loc); !nextEnd.Equal(want) {
		t.Fatalf("next month end = %s, want %s", nextEnd, want)
	}
}

func TestFilterMatchingTimedCalendarEvents(t *testing.T) {
	loc := time.FixedZone("local", 0)
	items := []googleCalendarEvent{
		{Summary: "Deep Work", Start: googleCalendarDateTime{DateTime: "2026-06-02T09:00:00Z"}, End: googleCalendarDateTime{DateTime: "2026-06-02T11:00:00Z"}},
		{Summary: "Meeting", Start: googleCalendarDateTime{DateTime: "2026-06-03T09:00:00Z"}, End: googleCalendarDateTime{DateTime: "2026-06-03T10:00:00Z"}},
		{Summary: "Deep Work", Start: googleCalendarDateTime{Date: "2026-06-04"}, End: googleCalendarDateTime{Date: "2026-06-05"}},
	}

	events, err := filterMatchingTimedEvents(items, []string{"Deep Work"}, loc)
	if err != nil {
		t.Fatalf("filterMatchingTimedEvents returned error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	if got := events[0].Duration(); got != 2*time.Hour {
		t.Fatalf("duration = %s, want 2h", got)
	}
}

func TestCalculateWorkloadStatusExcludesTodayFromRecommendation(t *testing.T) {
	loc := time.FixedZone("local", 0)
	now := time.Date(2026, time.June, 9, 12, 0, 0, 0, loc)
	events := []CalendarEvent{
		{Summary: "Deep Work", Start: time.Date(2026, time.June, 8, 9, 0, 0, 0, loc), End: time.Date(2026, time.June, 8, 11, 0, 0, 0, loc)},
		{Summary: "Deep Work", Start: time.Date(2026, time.June, 9, 14, 0, 0, 0, loc), End: time.Date(2026, time.June, 9, 16, 0, 0, 0, loc)},
		{Summary: "Deep Work", Start: time.Date(2026, time.June, 10, 9, 0, 0, 0, loc), End: time.Date(2026, time.June, 10, 12, 0, 0, 0, loc)},
	}

	status := calculateWorkloadStatus(10, 4*time.Hour, events, now)

	if status.Worked != 4*time.Hour {
		t.Fatalf("worked = %s, want 4h", status.Worked)
	}
	if status.Planned != 7*time.Hour {
		t.Fatalf("planned = %s, want 7h", status.Planned)
	}
	if status.RemainingRequired != 6*time.Hour {
		t.Fatalf("remaining required = %s, want 6h", status.RemainingRequired)
	}
	if status.TodayPlanned != 2*time.Hour {
		t.Fatalf("today planned = %s, want 2h", status.TodayPlanned)
	}
	if status.FuturePlanned != 3*time.Hour {
		t.Fatalf("future planned = %s, want 3h", status.FuturePlanned)
	}
	if status.RecommendedToday != 3*time.Hour {
		t.Fatalf("recommended today = %s, want 3h", status.RecommendedToday)
	}
}

func TestFetchWorkedDurationSumsStoppedConfiguredProjects(t *testing.T) {
	oldBase := togglBaseURL
	defer func() { togglBaseURL = oldBase }()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/me/time_entries") {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		json.NewEncoder(w).Encode([]TogglTimeEntry{
			{ID: 1, Project: 10, Start: time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC), Stop: time.Date(2026, 6, 1, 11, 0, 0, 0, time.UTC)},
			{ID: 2, Project: 20, Start: time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC), Stop: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)},
			{ID: 3, Project: 10, Start: time.Date(2026, 6, 2, 9, 0, 0, 0, time.UTC)},
		})
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/"

	got, err := fetchWorkedDuration(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC), []int{10})
	if err != nil {
		t.Fatalf("fetchWorkedDuration returned error: %v", err)
	}
	if got != 2*time.Hour {
		t.Fatalf("worked duration = %s, want 2h", got)
	}
}

func TestStartCommandPrintsCalendarHintWhenConfigured(t *testing.T) {
	oldCfg, oldTogglBase, oldCalendarBase, oldNow := cfg, togglBaseURL, calendarBaseURL, nowFunc
	defer func() {
		cfg, togglBaseURL, calendarBaseURL, nowFunc = oldCfg, oldTogglBase, oldCalendarBase, oldNow
	}()

	nowFunc = func() time.Time { return time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC) }
	cfg.Toggl.WorkspaceID = 123
	cfg.Toggl.ProjectID = 10
	cfg.Calendar.ID = "calendar@example.com"
	cfg.Calendar.APIKey = "key"
	cfg.Calendar.EventNames = []string{"Deep Work"}
	cfg.Calendar.MonthlyHourBudget = 10
	cfg.Calendar.ProjectIDs = []int{10}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/workspaces/123/time_entries":
			w.WriteHeader(http.StatusOK)
		case r.Method == "GET" && r.URL.Path == "/api/me/time_entries":
			json.NewEncoder(w).Encode([]TogglTimeEntry{{Project: 10, Start: time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC), Stop: time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC)}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/calendar/calendars/"):
			json.NewEncoder(w).Encode(googleCalendarEventsResponse{Items: []googleCalendarEvent{{Summary: "Deep Work", Start: googleCalendarDateTime{DateTime: "2026-06-10T09:00:00Z"}, End: googleCalendarDateTime{DateTime: "2026-06-10T12:00:00Z"}}}})
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"
	calendarBaseURL = server.URL + "/calendar/"

	output, err := captureStdout(func() error { return startCmd().RunE(startCmd(), nil) })
	if err != nil {
		t.Fatalf("start command returned error: %v", err)
	}
	if !strings.Contains(output, "Started tracking") {
		t.Fatalf("output missing start confirmation: %q", output)
	}
	if !strings.Contains(output, "Work today to stay on track: 3h") {
		t.Fatalf("output missing calendar hint: %q", output)
	}
}

func TestStopCommandPrintsNoCalendarOutputWhenUnconfigured(t *testing.T) {
	oldCfg, oldTogglBase, oldNow := cfg, togglBaseURL, nowFunc
	defer func() {
		cfg, togglBaseURL, nowFunc = oldCfg, oldTogglBase, oldNow
	}()
	stubClaude(t, func(string, []string, string) (string, error) { return "Did focused work", nil })

	nowFunc = func() time.Time { return time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC) }
	cfg.Toggl.WorkspaceID = 123

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/me/time_entries/current":
			json.NewEncoder(w).Encode(TogglTimeEntry{ID: 99, Workspace: 123, Project: 10, Start: time.Date(2026, 6, 9, 10, 0, 0, 0, time.UTC)})
		case r.Method == "PUT" && r.URL.Path == "/api/workspaces/123/time_entries/99":
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	output, err := captureStdout(func() error { return stopCmd().RunE(stopCmd(), nil) })
	if err != nil {
		t.Fatalf("stop command returned error: %v", err)
	}
	if strings.Contains(output, "Calendar workload") {
		t.Fatalf("unexpected calendar output when unconfigured: %q", output)
	}
}

func TestStopCommandPrintsCalendarOverviewWhenConfigured(t *testing.T) {
	oldCfg, oldTogglBase, oldCalendarBase, oldNow := cfg, togglBaseURL, calendarBaseURL, nowFunc
	defer func() {
		cfg, togglBaseURL, calendarBaseURL, nowFunc = oldCfg, oldTogglBase, oldCalendarBase, oldNow
	}()

	nowFunc = func() time.Time { return time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC) }
	cfg.Toggl.WorkspaceID = 123
	cfg.Calendar.ID = "calendar@example.com"
	cfg.Calendar.APIKey = "key"
	cfg.Calendar.EventNames = []string{"Deep Work"}
	cfg.Calendar.MonthlyHourBudget = 10
	cfg.Calendar.ProjectIDs = []int{10}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/me/time_entries/current":
			json.NewEncoder(w).Encode(TogglTimeEntry{ID: 99, Workspace: 123, Project: 10, Start: time.Date(2026, 6, 9, 10, 0, 0, 0, time.UTC)})
		case r.Method == "PUT" && r.URL.Path == "/api/workspaces/123/time_entries/99":
			w.WriteHeader(http.StatusOK)
		case r.Method == "GET" && r.URL.Path == "/api/me/time_entries":
			json.NewEncoder(w).Encode([]TogglTimeEntry{{Project: 10, Start: time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC), Stop: time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC)}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/calendar/calendars/"):
			json.NewEncoder(w).Encode(googleCalendarEventsResponse{Items: []googleCalendarEvent{{Summary: "Deep Work", Start: googleCalendarDateTime{DateTime: "2026-06-10T09:00:00Z"}, End: googleCalendarDateTime{DateTime: "2026-06-10T12:00:00Z"}}}})
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"
	calendarBaseURL = server.URL + "/calendar/"

	output, err := captureStdout(func() error { return stopCmd().RunE(stopCmd(), nil) })
	if err != nil {
		t.Fatalf("stop command returned error: %v", err)
	}
	if !strings.Contains(output, "Calendar workload") {
		t.Fatalf("output missing calendar overview: %q", output)
	}
	if !strings.Contains(output, "Recommended today:        3h") {
		t.Fatalf("output missing recommendation: %q", output)
	}
}

func TestTrackCommandReturnsErrorWhenCalendarUnconfigured(t *testing.T) {
	oldCfg := cfg
	defer func() { cfg = oldCfg }()
	cfg = Config{}

	_, err := captureStdout(func() error { return trackCmd().RunE(trackCmd(), nil) })
	if err == nil {
		t.Fatal("track command should error when calendar workload tracking is not configured")
	}
	if !strings.Contains(err.Error(), "calendar workload tracking is not configured") {
		t.Fatalf("error = %q, want calendar workload configuration message", err.Error())
	}
}

func TestTrackCommandPrintsCalendarOverviewWhenConfigured(t *testing.T) {
	oldCfg, oldTogglBase, oldCalendarBase, oldNow := cfg, togglBaseURL, calendarBaseURL, nowFunc
	defer func() {
		cfg, togglBaseURL, calendarBaseURL, nowFunc = oldCfg, oldTogglBase, oldCalendarBase, oldNow
	}()

	nowFunc = func() time.Time { return time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC) }
	cfg = Config{}
	cfg.Calendar.ID = "calendar@example.com"
	cfg.Calendar.APIKey = "key"
	cfg.Calendar.EventNames = []string{"Deep Work"}
	cfg.Calendar.MonthlyHourBudget = 10
	cfg.Calendar.ProjectIDs = []int{10}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/me/time_entries":
			json.NewEncoder(w).Encode([]TogglTimeEntry{{Project: 10, Start: time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC), Stop: time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC)}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/calendar/calendars/"):
			json.NewEncoder(w).Encode(googleCalendarEventsResponse{Items: []googleCalendarEvent{{Summary: "Deep Work", Start: googleCalendarDateTime{DateTime: "2026-06-10T09:00:00Z"}, End: googleCalendarDateTime{DateTime: "2026-06-10T12:00:00Z"}}}})
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"
	calendarBaseURL = server.URL + "/calendar/"

	output, err := captureStdout(func() error { return trackCmd().RunE(trackCmd(), nil) })
	if err != nil {
		t.Fatalf("track command returned error: %v", err)
	}
	if !strings.Contains(output, "Calendar workload") {
		t.Fatalf("output missing calendar overview: %q", output)
	}
	if !strings.Contains(output, "Recommended today:        3h") {
		t.Fatalf("output missing recommendation: %q", output)
	}
}

func TestTrackCommandPrintsNextMonthPlannedWorkWhenBudgetMet(t *testing.T) {
	oldCfg, oldTogglBase, oldCalendarBase, oldNow := cfg, togglBaseURL, calendarBaseURL, nowFunc
	defer func() {
		cfg, togglBaseURL, calendarBaseURL, nowFunc = oldCfg, oldTogglBase, oldCalendarBase, oldNow
	}()

	nowFunc = func() time.Time { return time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC) }
	cfg = Config{}
	cfg.Calendar.ID = "calendar@example.com"
	cfg.Calendar.APIKey = "key"
	cfg.Calendar.EventNames = []string{"Deep Work"}
	cfg.Calendar.MonthlyHourBudget = 10
	cfg.Calendar.ProjectIDs = []int{10}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/me/time_entries":
			json.NewEncoder(w).Encode([]TogglTimeEntry{{Project: 10, Start: time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC), Stop: time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC)}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/calendar/calendars/"):
			timeMin := r.URL.Query().Get("timeMin")
			switch {
			case strings.HasPrefix(timeMin, "2026-06-01"):
				json.NewEncoder(w).Encode(googleCalendarEventsResponse{Items: []googleCalendarEvent{{Summary: "Deep Work", Start: googleCalendarDateTime{DateTime: "2026-06-10T09:00:00Z"}, End: googleCalendarDateTime{DateTime: "2026-06-10T12:00:00Z"}}}})
			case strings.HasPrefix(timeMin, "2026-07-01"):
				json.NewEncoder(w).Encode(googleCalendarEventsResponse{Items: []googleCalendarEvent{
					{Summary: "Deep Work", Start: googleCalendarDateTime{DateTime: "2026-07-01T09:00:00Z"}, End: googleCalendarDateTime{DateTime: "2026-07-01T15:00:00Z"}},
					{Summary: "Deep Work", Start: googleCalendarDateTime{DateTime: "2026-07-02T09:00:00Z"}, End: googleCalendarDateTime{DateTime: "2026-07-02T13:00:00Z"}},
				}})
			default:
				t.Fatalf("unexpected calendar timeMin %q", timeMin)
			}
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"
	calendarBaseURL = server.URL + "/calendar/"

	output, err := captureStdout(func() error { return trackCmd().RunE(trackCmd(), nil) })
	if err != nil {
		t.Fatalf("track command returned error: %v", err)
	}
	if !strings.Contains(output, "Next month planned work: 10h (meets expected 10.0h)") {
		t.Fatalf("output missing next-month meets status: %q", output)
	}
}

func TestTrackCommandPrintsNextMonthPlannedWorkWhenBelowBudget(t *testing.T) {
	oldCfg, oldTogglBase, oldCalendarBase, oldNow := cfg, togglBaseURL, calendarBaseURL, nowFunc
	defer func() {
		cfg, togglBaseURL, calendarBaseURL, nowFunc = oldCfg, oldTogglBase, oldCalendarBase, oldNow
	}()

	nowFunc = func() time.Time { return time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC) }
	cfg = Config{}
	cfg.Calendar.ID = "calendar@example.com"
	cfg.Calendar.APIKey = "key"
	cfg.Calendar.EventNames = []string{"Deep Work"}
	cfg.Calendar.MonthlyHourBudget = 10
	cfg.Calendar.ProjectIDs = []int{10}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/me/time_entries":
			json.NewEncoder(w).Encode([]TogglTimeEntry{})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/calendar/calendars/"):
			timeMin := r.URL.Query().Get("timeMin")
			switch {
			case strings.HasPrefix(timeMin, "2026-12-01"):
				json.NewEncoder(w).Encode(googleCalendarEventsResponse{})
			case strings.HasPrefix(timeMin, "2027-01-01"):
				json.NewEncoder(w).Encode(googleCalendarEventsResponse{Items: []googleCalendarEvent{{Summary: "Deep Work", Start: googleCalendarDateTime{DateTime: "2027-01-03T09:00:00Z"}, End: googleCalendarDateTime{DateTime: "2027-01-03T13:00:00Z"}}}})
			default:
				t.Fatalf("unexpected calendar timeMin %q", timeMin)
			}
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"
	calendarBaseURL = server.URL + "/calendar/"

	output, err := captureStdout(func() error { return trackCmd().RunE(trackCmd(), nil) })
	if err != nil {
		t.Fatalf("track command returned error: %v", err)
	}
	if !strings.Contains(output, "Next month planned work: 4h (below expected 10.0h)") {
		t.Fatalf("output missing next-month below status: %q", output)
	}
}

func TestTrackCommandUsesSingleNowForCurrentAndNextMonth(t *testing.T) {
	oldCfg, oldTogglBase, oldCalendarBase, oldNow := cfg, togglBaseURL, calendarBaseURL, nowFunc
	defer func() {
		cfg, togglBaseURL, calendarBaseURL, nowFunc = oldCfg, oldTogglBase, oldCalendarBase, oldNow
	}()

	calls := 0
	nowFunc = func() time.Time {
		calls++
		if calls == 1 {
			return time.Date(2026, 6, 30, 23, 59, 59, 0, time.UTC)
		}
		return time.Date(2026, 7, 1, 0, 0, 1, 0, time.UTC)
	}
	cfg = Config{}
	cfg.Calendar.ID = "calendar@example.com"
	cfg.Calendar.APIKey = "key"
	cfg.Calendar.EventNames = []string{"Deep Work"}
	cfg.Calendar.MonthlyHourBudget = 10
	cfg.Calendar.ProjectIDs = []int{10}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/me/time_entries":
			json.NewEncoder(w).Encode([]TogglTimeEntry{})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/calendar/calendars/"):
			timeMin := r.URL.Query().Get("timeMin")
			switch {
			case strings.HasPrefix(timeMin, "2026-06-01"):
				json.NewEncoder(w).Encode(googleCalendarEventsResponse{})
			case strings.HasPrefix(timeMin, "2026-07-01"):
				json.NewEncoder(w).Encode(googleCalendarEventsResponse{Items: []googleCalendarEvent{{Summary: "Deep Work", Start: googleCalendarDateTime{DateTime: "2026-07-03T09:00:00Z"}, End: googleCalendarDateTime{DateTime: "2026-07-03T19:00:00Z"}}}})
			default:
				t.Fatalf("unexpected calendar timeMin %q", timeMin)
			}
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"
	calendarBaseURL = server.URL + "/calendar/"

	output, err := captureStdout(func() error { return trackCmd().RunE(trackCmd(), nil) })
	if err != nil {
		t.Fatalf("track command returned error: %v", err)
	}
	if !strings.Contains(output, "Next month planned work: 10h (meets expected 10.0h)") {
		t.Fatalf("output missing next-month status derived from initial now: %q", output)
	}
}

func TestTrackCommandReturnsCalendarErrors(t *testing.T) {
	oldCfg, oldCalendarBase, oldNow := cfg, calendarBaseURL, nowFunc
	defer func() {
		cfg, calendarBaseURL, nowFunc = oldCfg, oldCalendarBase, oldNow
	}()

	nowFunc = func() time.Time { return time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC) }
	cfg = Config{}
	cfg.Calendar.ID = "calendar@example.com"
	cfg.Calendar.APIKey = "key"
	cfg.Calendar.EventNames = []string{"Deep Work"}
	cfg.Calendar.MonthlyHourBudget = 10
	cfg.Calendar.ProjectIDs = []int{10}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "calendar unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	calendarBaseURL = server.URL + "/calendar/"

	_, err := captureStdout(func() error { return trackCmd().RunE(trackCmd(), nil) })
	if err == nil {
		t.Fatal("track command should return calendar errors")
	}
	if !strings.Contains(err.Error(), "Google Calendar API error: 503 Service Unavailable") {
		t.Fatalf("error = %q, want calendar failure reason", err.Error())
	}
}

func TestTrackCommandReturnsNextMonthCalendarErrors(t *testing.T) {
	oldCfg, oldTogglBase, oldCalendarBase, oldNow := cfg, togglBaseURL, calendarBaseURL, nowFunc
	defer func() {
		cfg, togglBaseURL, calendarBaseURL, nowFunc = oldCfg, oldTogglBase, oldCalendarBase, oldNow
	}()

	nowFunc = func() time.Time { return time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC) }
	cfg = Config{}
	cfg.Calendar.ID = "calendar@example.com"
	cfg.Calendar.APIKey = "key"
	cfg.Calendar.EventNames = []string{"Deep Work"}
	cfg.Calendar.MonthlyHourBudget = 10
	cfg.Calendar.ProjectIDs = []int{10}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/me/time_entries":
			json.NewEncoder(w).Encode([]TogglTimeEntry{})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/calendar/calendars/"):
			timeMin := r.URL.Query().Get("timeMin")
			switch {
			case strings.HasPrefix(timeMin, "2026-06-01"):
				json.NewEncoder(w).Encode(googleCalendarEventsResponse{})
			case strings.HasPrefix(timeMin, "2026-07-01"):
				http.Error(w, "calendar unavailable", http.StatusServiceUnavailable)
			default:
				t.Fatalf("unexpected calendar timeMin %q", timeMin)
			}
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"
	calendarBaseURL = server.URL + "/calendar/"

	output, err := captureStdout(func() error { return trackCmd().RunE(trackCmd(), nil) })
	if err == nil {
		t.Fatal("track command should return next-month calendar errors")
	}
	if !strings.Contains(err.Error(), "Google Calendar API error: 503 Service Unavailable") {
		t.Fatalf("error = %q, want calendar failure reason", err.Error())
	}
	if strings.Contains(output, "Calendar workload") {
		t.Fatalf("track should not print a partial overview on next-month failure: %q", output)
	}
}

func TestRootCommandIncludesTrack(t *testing.T) {
	cmd := rootCmd()
	for _, command := range cmd.Commands() {
		if command.Name() == "track" {
			if !strings.Contains(command.Short, "calendar") && !strings.Contains(command.Short, "budget") {
				t.Fatalf("track short description should mention calendar or budget, got %q", command.Short)
			}
			return
		}
	}
	t.Fatal("root command missing track subcommand")
}

func TestRootCommandIncludesFillEmptyDescriptions(t *testing.T) {
	cmd := rootCmd()
	for _, command := range cmd.Commands() {
		if command.Name() == "fill-empty-descriptions" {
			if !strings.Contains(command.Short, "empty") || !strings.Contains(command.Short, "propose") {
				t.Fatalf("fill-empty-descriptions short description should mention empty descriptions and proposals, got %q", command.Short)
			}
			return
		}
	}
	t.Fatal("root command missing fill-empty-descriptions subcommand")
}

func TestFillEmptyDescriptionsUsesDefaultSevenDayRange(t *testing.T) {
	oldCfg, oldTogglBase, oldNow := cfg, togglBaseURL, nowFunc
	defer func() {
		cfg, togglBaseURL, nowFunc = oldCfg, oldTogglBase, oldNow
	}()

	now := time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC)
	nowFunc = func() time.Time { return now }
	cfg = Config{}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/api/me/time_entries" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
		if got, want := r.URL.Query().Get("start_date"), now.AddDate(0, 0, -7).Format(time.RFC3339); got != want {
			t.Fatalf("start_date = %q, want %q", got, want)
		}
		if got, want := r.URL.Query().Get("end_date"), now.Format(time.RFC3339); got != want {
			t.Fatalf("end_date = %q, want %q", got, want)
		}
		json.NewEncoder(w).Encode([]TogglTimeEntry{})
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	output, err := captureStdout(func() error { return fillEmptyDescriptionsCmd().Execute() })
	if err != nil {
		t.Fatalf("fill-empty-descriptions returned error: %v", err)
	}
	if !strings.Contains(output, "No empty descriptions found") {
		t.Fatalf("output missing no-empty message: %q", output)
	}
}

func TestFillEmptyDescriptionsUsesExplicitRangeAndRejectsPartialRange(t *testing.T) {
	oldCfg, oldTogglBase := cfg, togglBaseURL
	defer func() { cfg, togglBaseURL = oldCfg, oldTogglBase }()
	cfg = Config{}

	start := "2026-06-01T00:00:00Z"
	end := "2026-06-08T00:00:00Z"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("start_date"); got != start {
			t.Fatalf("start_date = %q, want %q", got, start)
		}
		if got := r.URL.Query().Get("end_date"); got != end {
			t.Fatalf("end_date = %q, want %q", got, end)
		}
		json.NewEncoder(w).Encode([]TogglTimeEntry{})
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	cmd := fillEmptyDescriptionsCmd()
	cmd.SetArgs([]string{"--start", start, "--end", end})
	if _, err := captureStdout(func() error { return cmd.Execute() }); err != nil {
		t.Fatalf("fill-empty-descriptions with explicit range returned error: %v", err)
	}

	cmd = fillEmptyDescriptionsCmd()
	cmd.SetArgs([]string{"--start", start})
	_, err := captureStdout(func() error { return cmd.Execute() })
	if err == nil {
		t.Fatal("fill-empty-descriptions should reject one-sided range flags")
	}
	if !strings.Contains(err.Error(), "--start and --end must be provided together") {
		t.Fatalf("error = %q, want paired range flag message", err.Error())
	}

	cmd = fillEmptyDescriptionsCmd()
	cmd.SetArgs([]string{"--start", "not-a-date", "--end", end})
	_, err = captureStdout(func() error { return cmd.Execute() })
	if err == nil {
		t.Fatal("fill-empty-descriptions should reject invalid RFC3339 start flag")
	}
	if !strings.Contains(err.Error(), "invalid --start") {
		t.Fatalf("error = %q, want invalid --start message", err.Error())
	}
}

func TestIsFillableEmptyDescriptionEntryRequiresBlankDescriptionAndClosedWindow(t *testing.T) {
	start := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	stop := start.Add(time.Hour)

	cases := []struct {
		name  string
		entry TogglTimeEntry
		want  bool
	}{
		{name: "empty stopped", entry: TogglTimeEntry{Start: start, Stop: stop}, want: true},
		{name: "whitespace stopped", entry: TogglTimeEntry{Start: start, Stop: stop, Description: " \n\t "}, want: true},
		{name: "described stopped", entry: TogglTimeEntry{Start: start, Stop: stop, Description: "Already done"}, want: false},
		{name: "no stop", entry: TogglTimeEntry{Start: start}, want: false},
		{name: "stop before start", entry: TogglTimeEntry{Start: start, Stop: start.Add(-time.Minute)}, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isFillableEmptyDescriptionEntry(tc.entry); got != tc.want {
				t.Fatalf("isFillableEmptyDescriptionEntry() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestFillEmptyDescriptionsConfirmsUpdatesAndReportsCounts(t *testing.T) {
	oldCfg, oldTogglBase := cfg, togglBaseURL
	defer func() { cfg, togglBaseURL = oldCfg, oldTogglBase }()
	cfg = Config{}
	cfg.Toggl.WorkspaceID = 123

	start := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	entries := []TogglTimeEntry{
		{ID: 1, Workspace: 123, Project: 10, Start: start, Stop: start.Add(time.Hour)},
		{ID: 2, Workspace: 123, Project: 10, Start: start, Stop: start.Add(time.Hour), Description: "Already filled"},
		{ID: 3, Workspace: 123, Project: 10, Start: start, Stop: start.Add(time.Hour), Description: "  "},
		{ID: 4, Workspace: 123, Project: 10, Start: start},
		{ID: 5, Workspace: 123, Project: 10, Start: start, Stop: start.Add(time.Hour)},
	}
	var updated []TogglTimeEntry
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/me/time_entries":
			json.NewEncoder(w).Encode(entries)
		case r.Method == "PUT" && r.URL.Path == "/api/workspaces/123/time_entries/1":
			var entry TogglTimeEntry
			if err := json.NewDecoder(r.Body).Decode(&entry); err != nil {
				t.Fatalf("failed to decode update body: %v", err)
			}
			updated = append(updated, entry)
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	cmd := fillEmptyDescriptionsCmd()
	cmd.SetArgs([]string{"--start", "2026-06-01T00:00:00Z", "--end", "2026-06-08T00:00:00Z"})
	output, err := captureStdoutWithStdin("Manual one\ny\nManual two\nn\n\n", func() error { return cmd.Execute() })
	if err != nil {
		t.Fatalf("fill-empty-descriptions returned error: %v", err)
	}

	if len(updated) != 1 {
		t.Fatalf("updated %d entries, want 1", len(updated))
	}
	if got := updated[0].Description; got != "Manual one" {
		t.Fatalf("updated description = %q, want Manual one", got)
	}
	header := "Entry 1 (2026-06-01T09:00:00Z - 2026-06-01T10:00:00Z, project 10)"
	headerAt := strings.Index(output, header)
	promptAt := strings.Index(output, "No commits or work log entries found.")
	if headerAt < 0 || promptAt < 0 || headerAt > promptAt {
		t.Fatalf("entry header must come before the manual prompt: %q", output)
	}
	for _, want := range []string{
		"Entry 5 (2026-06-01T09:00:00Z - 2026-06-01T10:00:00Z, project 10)",
		"Proposed description: Manual one",
		"Skipped entry 5.",
		"Scanned entries: 5",
		"Blank descriptions: 4",
		"Proposed descriptions: 2",
		"Updated entries: 1",
		"Skipped entries: 3",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("output missing %q: %q", want, output)
		}
	}
}

func captureStdout(fn func() error) (string, error) {
	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		return "", err
	}
	os.Stdout = w
	err = fn()
	w.Close()
	os.Stdout = oldStdout
	var buf bytes.Buffer
	_, copyErr := io.Copy(&buf, r)
	if err != nil {
		return buf.String(), err
	}
	return buf.String(), copyErr
}

func captureStdoutWithStdin(input string, fn func() error) (string, error) {
	oldStdin := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		return "", err
	}
	if _, err := w.WriteString(input); err != nil {
		return "", err
	}
	w.Close()
	os.Stdin = r
	defer func() { os.Stdin = oldStdin }()
	return captureStdout(fn)
}

func TestCreateTimeEntryDerivesDurationFromFormattedTimes(t *testing.T) {
	oldCfg, oldBase := cfg, togglBaseURL
	defer func() { cfg, togglBaseURL = oldCfg, oldBase }()
	cfg = Config{}

	var body struct {
		Start    string `json:"start"`
		Stop     string `json:"stop"`
		Duration int    `json:"duration"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Fatalf("method = %s, want POST", r.Method)
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		json.NewEncoder(w).Encode(TogglTimeEntry{ID: 5, Workspace: 123})
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	start := time.Date(2026, 6, 9, 10, 0, 0, 900_000_000, time.UTC)
	stop := time.Date(2026, 6, 9, 11, 30, 15, 400_000_000, time.UTC)
	split := ProjectSplit{ProjectName: "cortex", ProjectID: 219802887, Start: start, Stop: stop, Duration: stop.Sub(start)}

	if _, err := createTimeEntry(split, "desc", 123); err != nil {
		t.Fatalf("createTimeEntry returned error: %v", err)
	}

	parsedStart, err := time.Parse(time.RFC3339, body.Start)
	if err != nil {
		t.Fatalf("start %q: %v", body.Start, err)
	}
	parsedStop, err := time.Parse(time.RFC3339, body.Stop)
	if err != nil {
		t.Fatalf("stop %q: %v", body.Stop, err)
	}
	if parsedStart.Nanosecond() != 0 || parsedStop.Nanosecond() != 0 {
		t.Fatalf("timestamps must be whole seconds: start=%s stop=%s", body.Start, body.Stop)
	}
	if want := int(parsedStop.Sub(parsedStart).Seconds()); body.Duration != want {
		t.Fatalf("duration %d does not match stop-start %d (start=%s stop=%s)", body.Duration, want, body.Start, body.Stop)
	}
}

func TestTogglRequestCheckedIncludesErrorBody(t *testing.T) {
	oldBase := togglBaseURL
	defer func() { togglBaseURL = oldBase }()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, "Stop and duration mismatch")
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	_, err := togglRequestChecked("POST", "workspaces/1/time_entries", nil)
	if err == nil {
		t.Fatal("expected an error for a 400 response")
	}
	if !strings.Contains(err.Error(), "Stop and duration mismatch") {
		t.Fatalf("error = %q, want the response body detail", err.Error())
	}
}

func TestLogfWritesToConfiguredWriter(t *testing.T) {
	oldOut := logOut
	defer func() { logOut = oldOut }()

	var buf bytes.Buffer
	logOut = &buf
	logf("hello %s", "world")

	if !strings.Contains(buf.String(), "hello world") {
		t.Fatalf("log output = %q, want message", buf.String())
	}
}

func TestLogfIsSilentWhenDisabled(t *testing.T) {
	oldOut := logOut
	defer func() { logOut = oldOut }()
	logOut = nil

	logf("must not panic or write anywhere")
}

func TestWhoamiCmdPrintsDirectUserObject(t *testing.T) {
	oldCfg, oldBase := cfg, togglBaseURL
	defer func() { cfg, togglBaseURL = oldCfg, oldBase }()
	cfg = Config{}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/me" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		json.NewEncoder(w).Encode(map[string]any{"id": 10765898, "email": "juda@example.com", "fullname": "Juda Kaleta"})
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	output, err := captureStdout(func() error { return whoamiCmd().RunE(whoamiCmd(), nil) })
	if err != nil {
		t.Fatalf("whoami returned error: %v", err)
	}
	for _, want := range []string{"User ID: 10765898", "Full Name: Juda Kaleta", "Email: juda@example.com"} {
		if !strings.Contains(output, want) {
			t.Fatalf("output missing %q: %q", want, output)
		}
	}
}

// isolateGit keeps fixture git commands away from the user's own git config.
func isolateGit(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

func gitFixture(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}

// commitFixture creates an empty commit with the given author, message and
// author/committer time.
func commitFixture(t *testing.T, dir, author string, when time.Time, message string) {
	t.Helper()
	stamp := when.Format(time.RFC3339)
	cmd := exec.Command("git", "-C", dir, "commit", "--allow-empty", "-q", "-m", message)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME="+author,
		"GIT_AUTHOR_EMAIL="+strings.ToLower(strings.ReplaceAll(author, " ", "."))+"@example.com",
		"GIT_COMMITTER_NAME="+author,
		"GIT_COMMITTER_EMAIL=committer@example.com",
		"GIT_AUTHOR_DATE="+stamp,
		"GIT_COMMITTER_DATE="+stamp,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit failed: %v\n%s", err, out)
	}
}

// newCoAuthorFixtureRepo builds a repository with one commit authored by the
// user, one authored by a bot with the user as a Co-authored-by trailer, one
// unrelated bot commit, and one user commit outside the session window.
func newCoAuthorFixtureRepo(t *testing.T, sessionStart time.Time) string {
	t.Helper()
	isolateGit(t)
	dir := t.TempDir()
	gitFixture(t, dir, "init", "-q")
	commitFixture(t, dir, "Jane Doe", sessionStart.Add(-2*time.Hour), "Old work outside the window")
	commitFixture(t, dir, "Jane Doe", sessionStart.Add(10*time.Minute), "Hand-written change")
	commitFixture(t, dir, "agents[bot]", sessionStart.Add(20*time.Minute),
		"Agent change for the user\n\nCo-Authored-By: Some Model <noreply@example.com>\nCo-authored-by: Jane Doe <jane@example.com>")
	commitFixture(t, dir, "agents[bot]", sessionStart.Add(30*time.Minute),
		"Agent change for someone else\n\nCo-authored-by: John Roe <john@example.com>")
	return dir
}

func TestCollectCommitsMatchesAuthorOrCoAuthorTrailer(t *testing.T) {
	oldCfg := cfg
	defer func() { cfg = oldCfg }()

	start := time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)
	repo := newCoAuthorFixtureRepo(t, start)
	cfg = Config{}
	cfg.Git.User = "Jane Doe"
	cfg.Repositories = []string{repo}
	entry := TogglTimeEntry{ID: 1, Start: start, Stop: start.Add(time.Hour)}

	commits := collectCommits(entry)
	if len(commits) != 1 {
		t.Fatalf("collectCommits returned %d sections, want 1: %q", len(commits), commits)
	}
	got := commits[0]
	for _, want := range []string{"Hand-written change", "Agent change for the user"} {
		if !strings.Contains(got, want) {
			t.Fatalf("collected commits missing %q: %q", want, got)
		}
	}
	for _, unwanted := range []string{"someone else", "Old work"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("collected commits unexpectedly include %q: %q", unwanted, got)
		}
	}
	if strings.Count(got, "Hand-written change") != 1 {
		t.Fatalf("collected commits contain duplicates: %q", got)
	}
}

func TestUserCommitsIgnoresConfiguredGrepPatternType(t *testing.T) {
	oldCfg := cfg
	defer func() { cfg = oldCfg }()

	start := time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)
	repo := newCoAuthorFixtureRepo(t, start)
	// Under extended or perl regexps, \( and \| in the BRE patterns become
	// literals, so neither query would match without --basic-regexp.
	gitFixture(t, repo, "config", "grep.patternType", "extended")
	cfg = Config{}
	cfg.Git.User = `Jane Doe\|jane@example.com`
	entry := TogglTimeEntry{ID: 1, Start: start, Stop: start.Add(time.Hour)}

	commits, err := userCommits(repo, entry)
	if err != nil {
		t.Fatalf("userCommits returned error: %v", err)
	}
	var subjects []string
	for _, commit := range commits {
		subjects = append(subjects, commit.Subject)
	}
	want := []string{"Agent change for the user", "Hand-written change"}
	if strings.Join(subjects, "|") != strings.Join(want, "|") {
		t.Fatalf("userCommits subjects = %q, want %q", subjects, want)
	}
}

func TestCollectProjectCommitsMatchesAuthorOrCoAuthorTrailer(t *testing.T) {
	oldCfg := cfg
	defer func() { cfg = oldCfg }()

	start := time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)
	repo := newCoAuthorFixtureRepo(t, start)
	cfg = Config{}
	cfg.Git.User = "Jane Doe"
	cfg.Projects = map[string]ProjectConfig{"web": {ProjectID: 42, Repositories: []string{repo}}}
	entry := TogglTimeEntry{ID: 1, Start: start, Stop: start.Add(time.Hour)}

	commits := collectProjectCommits(entry)
	var subjects []string
	for _, commit := range commits {
		if commit.ProjectID != 42 || commit.ProjectName != "web" {
			t.Fatalf("commit has wrong project: %+v", commit)
		}
		subjects = append(subjects, commit.Subject)
	}
	want := []string{"Hand-written change", "Agent change for the user"}
	if !slices.Equal(subjects, want) {
		t.Fatalf("project commit subjects = %q, want %q", subjects, want)
	}
	if !commits[1].Time.Equal(start.Add(20 * time.Minute)) {
		t.Fatalf("co-authored commit time = %s, want %s", commits[1].Time, start.Add(20*time.Minute))
	}
}

func TestCollectCommitsAcceptsAlternationInGitUser(t *testing.T) {
	oldCfg := cfg
	defer func() { cfg = oldCfg }()

	start := time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)
	repo := newCoAuthorFixtureRepo(t, start)
	cfg = Config{}
	cfg.Git.User = `Nobody\|jane@example.com`
	cfg.Repositories = []string{repo}
	entry := TogglTimeEntry{ID: 1, Start: start, Stop: start.Add(time.Hour)}

	commits := collectCommits(entry)
	if len(commits) != 1 || !strings.Contains(commits[0], "Agent change for the user") || strings.Contains(commits[0], "Hand-written") {
		t.Fatalf("collectCommits = %q, want only the trailer match", commits)
	}
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	oldStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	fn()
	w.Close()
	os.Stderr = oldStderr
	var buf bytes.Buffer
	io.Copy(&buf, r)
	return buf.String()
}

func TestMissingRepositoryIsWarnedOncePerRun(t *testing.T) {
	oldCfg := cfg
	defer func() { cfg = oldCfg }()

	missing := t.TempDir() + "/gone"
	cfg = Config{}
	cfg.Repositories = []string{missing}
	cfg.Projects = map[string]ProjectConfig{"web": {ProjectID: 42, Repositories: []string{missing}}}
	start := time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)
	entries := []TogglTimeEntry{
		{ID: 1, Start: start, Stop: start.Add(time.Hour)},
		{ID: 2, Start: start.Add(2 * time.Hour), Stop: start.Add(3 * time.Hour)},
	}

	resetRepoWarnings()
	stderr := captureStderr(t, func() {
		for _, entry := range entries {
			collectProjectCommits(entry)
			collectCommits(entry)
		}
	})
	if got := strings.Count(stderr, "Warning: skipping gone (path not found)"); got != 1 {
		t.Fatalf("warning printed %d times, want 1: %q", got, stderr)
	}

	resetRepoWarnings()
	stderr = captureStderr(t, func() { collectCommits(entries[0]) })
	if got := strings.Count(stderr, "Warning: skipping gone"); got != 1 {
		t.Fatalf("warning after reset printed %d times, want 1: %q", got, stderr)
	}
}

func TestStopCommandCountsCoAuthoredProjectCommits(t *testing.T) {
	oldCfg, oldTogglBase, oldNow := cfg, togglBaseURL, nowFunc
	defer func() { cfg, togglBaseURL, nowFunc = oldCfg, oldTogglBase, oldNow }()

	start := time.Date(2026, 12, 8, 9, 45, 0, 0, time.UTC)
	repo := newCoAuthorFixtureRepo(t, start)
	t.Setenv("TMPDIR", t.TempDir()) // no stray worklog
	cfg = Config{}
	cfg.Toggl.WorkspaceID = 123
	cfg.Git.User = "jane@example.com" // matches only the trailer
	cfg.Projects = map[string]ProjectConfig{"web": {ProjectID: 42, Repositories: []string{repo}}}
	nowFunc = func() time.Time { return start.Add(time.Hour) }

	var prompts []string
	stubClaude(t, func(_ string, _ []string, stdin string) (string, error) {
		prompts = append(prompts, stdin)
		return "Shipped the agent change", nil
	})
	var saved []TogglTimeEntry
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/me/time_entries/current":
			json.NewEncoder(w).Encode(TogglTimeEntry{ID: 99, Workspace: 123, Start: start})
		case r.Method == "PUT" && r.URL.Path == "/api/workspaces/123/time_entries/99":
			var entry TogglTimeEntry
			json.NewDecoder(r.Body).Decode(&entry)
			saved = append(saved, entry)
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	output, err := captureStdout(func() error { return stopCmd().RunE(stopCmd(), nil) })
	if err != nil {
		t.Fatalf("stop returned error: %v", err)
	}
	if len(prompts) != 1 || !strings.Contains(prompts[0], "Agent change for the user") {
		t.Fatalf("claude prompts = %q, want the co-authored commit", prompts)
	}
	last := saved[len(saved)-1]
	if last.Description != "Shipped the agent change" || last.Project != 42 {
		t.Fatalf("saved entry = %+v, want description and project 42", last)
	}
	if !strings.Contains(output, "web (project 42)") {
		t.Fatalf("output missing split summary: %q", output)
	}
}

func TestCollectCommitsScansProjectRepositoriesToo(t *testing.T) {
	oldCfg := cfg
	defer func() { cfg = oldCfg }()

	start := time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)
	repo := newCoAuthorFixtureRepo(t, start)
	cfg = Config{}
	cfg.Git.User = "Jane Doe"
	cfg.Repositories = []string{repo}
	// Listed again under a project without a Toggl project ID: the fallback
	// must still scan it, but only once.
	cfg.Projects = map[string]ProjectConfig{"unmapped": {Repositories: []string{repo}}}
	entry := TogglTimeEntry{ID: 1, Start: start, Stop: start.Add(time.Hour)}

	commits := collectCommits(entry)
	if len(commits) != 1 {
		t.Fatalf("collectCommits returned %d sections, want 1: %q", len(commits), commits)
	}

	cfg.Repositories = nil
	commits = collectCommits(entry)
	if len(commits) != 1 || !strings.Contains(commits[0], "Agent change for the user") {
		t.Fatalf("collectCommits without legacy repositories = %q, want the project repository", commits)
	}
}

func TestFillEmptyDescriptionsUsesProjectCommitsAndSplits(t *testing.T) {
	oldCfg, oldTogglBase := cfg, togglBaseURL
	defer func() { cfg, togglBaseURL = oldCfg, oldTogglBase }()

	start := time.Date(2026, 12, 8, 9, 45, 0, 0, time.UTC)
	repo := newCoAuthorFixtureRepo(t, start)
	missing := t.TempDir() + "/gone"
	cfg = Config{}
	cfg.Toggl.WorkspaceID = 123
	cfg.Git.User = "jane@example.com" // matches only the trailer
	cfg.Repositories = []string{missing}
	cfg.Projects = map[string]ProjectConfig{"web": {ProjectID: 42, Repositories: []string{repo}}}

	stubClaude(t, func(_ string, _ []string, stdin string) (string, error) {
		if !strings.Contains(stdin, "Agent change for the user") {
			t.Fatalf("prompt missing the co-authored commit: %q", stdin)
		}
		return "Shipped the agent change", nil
	})
	entries := []TogglTimeEntry{
		{ID: 1, Workspace: 123, Start: start, Stop: start.Add(time.Hour)},
		{ID: 2, Workspace: 123, Start: start.Add(2 * time.Hour), Stop: start.Add(3 * time.Hour)},
	}
	var saved []TogglTimeEntry
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/me/time_entries":
			json.NewEncoder(w).Encode(entries)
		case r.Method == "PUT" && r.URL.Path == "/api/workspaces/123/time_entries/1":
			var entry TogglTimeEntry
			json.NewDecoder(r.Body).Decode(&entry)
			saved = append(saved, entry)
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	cmd := fillEmptyDescriptionsCmd()
	cmd.SetArgs([]string{"--start", "2026-12-08T00:00:00Z", "--end", "2026-12-09T00:00:00Z"})
	var output string
	stderr := captureStderr(t, func() {
		var err error
		output, err = captureStdoutWithStdin("y\n\n", func() error { return cmd.Execute() })
		if err != nil {
			t.Fatalf("fill-empty-descriptions returned error: %v", err)
		}
	})

	if len(saved) != 1 || saved[0].Description != "Shipped the agent change" || saved[0].Project != 42 {
		t.Fatalf("saved = %+v, want entry 1 with the summary and project 42", saved)
	}
	for _, want := range []string{
		"Entry 1 (2026-12-08T09:45:00Z - 2026-12-08T10:45:00Z, no project)",
		"- web (project 42) | 2026-12-08T09:45:00Z -> 2026-12-08T10:45:00Z | Shipped the agent change",
		"Entry 2 (2026-12-08T11:45:00Z - 2026-12-08T12:45:00Z, no project)",
		"Skipped entry 2.",
		"Updated entries: 1",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("output missing %q: %q", want, output)
		}
	}
	if got := strings.Count(stderr, "Warning: skipping gone"); got != 1 {
		t.Fatalf("missing-repository warning printed %d times, want 1: %q", got, stderr)
	}
}

func TestRepairSummariesUsesProjectCommitsAndSplits(t *testing.T) {
	oldCfg, oldTogglBase := cfg, togglBaseURL
	defer func() { cfg, togglBaseURL = oldCfg, oldTogglBase }()

	start := time.Date(2026, 12, 8, 9, 45, 0, 0, time.UTC)
	repo := newCoAuthorFixtureRepo(t, start)
	cfg = Config{}
	cfg.Toggl.WorkspaceID = 123
	cfg.Git.User = "jane@example.com" // matches only the trailer
	cfg.Projects = map[string]ProjectConfig{"web": {ProjectID: 42, Repositories: []string{repo}}}

	stubClaude(t, func(_ string, _ []string, stdin string) (string, error) {
		if !strings.Contains(stdin, "Agent change for the user") {
			t.Fatalf("prompt missing the co-authored commit: %q", stdin)
		}
		return "Shipped the agent change", nil
	})
	entries := []TogglTimeEntry{
		{ID: 1, Workspace: 123, Start: start, Stop: start.Add(time.Hour), Description: badSummaryText},
		{ID: 2, Workspace: 123, Start: start, Stop: start.Add(time.Hour), Description: "Fine"},
	}
	var saved []TogglTimeEntry
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/me/time_entries":
			json.NewEncoder(w).Encode(entries)
		case r.Method == "PUT" && r.URL.Path == "/api/workspaces/123/time_entries/1":
			var entry TogglTimeEntry
			json.NewDecoder(r.Body).Decode(&entry)
			saved = append(saved, entry)
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	cmd := repairSummariesCmd()
	cmd.SetArgs([]string{"--start", "2026-12-08T00:00:00Z", "--end", "2026-12-09T00:00:00Z"})
	output, err := captureStdout(func() error { return cmd.Execute() })
	if err != nil {
		t.Fatalf("repair-summaries returned error: %v", err)
	}
	if len(saved) != 1 || saved[0].Description != "Shipped the agent change" || saved[0].Project != 42 {
		t.Fatalf("saved = %+v, want entry 1 with the summary and project 42", saved)
	}
	for _, want := range []string{
		"Entry 1 (2026-12-08T09:45:00Z - 2026-12-08T10:45:00Z, no project)",
		"Repaired entry 1. Split into:",
		"- entry 1 | web (project 42) | 2026-12-08T09:45:00Z -> 2026-12-08T10:45:00Z | 1h0m0s",
		"Repaired 1 entries.",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("output missing %q: %q", want, output)
		}
	}
}

func twoProjectSplits(start time.Time) []ProjectSplit {
	return []ProjectSplit{
		{ProjectName: "web", ProjectID: 42, Description: "Web work", Start: start, Stop: start.Add(time.Hour), Duration: time.Hour},
		{ProjectName: "api", ProjectID: 43, Description: "API work", Start: start.Add(time.Hour), Stop: start.Add(2 * time.Hour), Duration: time.Hour},
		{ProjectName: "ops", ProjectID: 44, Description: "Ops work", Start: start.Add(2 * time.Hour), Stop: start.Add(3 * time.Hour), Duration: time.Hour},
	}
}

func TestApplyProjectSplitsCreatesNewEntriesBeforeShorteningOriginal(t *testing.T) {
	oldCfg, oldTogglBase := cfg, togglBaseURL
	defer func() { cfg, togglBaseURL = oldCfg, oldTogglBase }()
	cfg = Config{}

	start := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	var requests []string
	nextID := 100
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/workspaces/123/time_entries":
			nextID++
			json.NewEncoder(w).Encode(TogglTimeEntry{ID: nextID})
		case r.Method == "PUT" && r.URL.Path == "/api/workspaces/123/time_entries/1":
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	entry := TogglTimeEntry{ID: 1, Workspace: 123, Start: start, Stop: start.Add(3 * time.Hour)}
	applied, err := applyProjectSplits(entry, twoProjectSplits(start), "")
	if err != nil {
		t.Fatalf("applyProjectSplits returned error: %v", err)
	}
	want := []string{
		"POST /api/workspaces/123/time_entries",
		"POST /api/workspaces/123/time_entries",
		"PUT /api/workspaces/123/time_entries/1",
	}
	if strings.Join(requests, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests = %q, want %q", requests, want)
	}
	if applied[0].EntryID != 1 || applied[1].EntryID != 101 || applied[2].EntryID != 102 {
		t.Fatalf("applied entry IDs = %d, %d, %d; want 1, 101, 102", applied[0].EntryID, applied[1].EntryID, applied[2].EntryID)
	}
}

func TestApplyProjectSplitsLeavesOriginalUnchangedWhenCreateFails(t *testing.T) {
	oldCfg, oldTogglBase := cfg, togglBaseURL
	defer func() { cfg, togglBaseURL = oldCfg, oldTogglBase }()
	cfg = Config{}

	start := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	var requests []string
	posts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/workspaces/123/time_entries":
			posts++
			if posts == 2 {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			json.NewEncoder(w).Encode(TogglTimeEntry{ID: 101})
		case r.Method == "DELETE" && r.URL.Path == "/api/workspaces/123/time_entries/101":
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	entry := TogglTimeEntry{ID: 1, Workspace: 123, Start: start, Stop: start.Add(3 * time.Hour)}
	if _, err := applyProjectSplits(entry, twoProjectSplits(start), ""); err == nil || !strings.Contains(err.Error(), "split creation failed for project ops (44)") {
		t.Fatalf("applyProjectSplits error = %v, want ops split creation failure", err)
	}
	want := []string{
		"POST /api/workspaces/123/time_entries",
		"POST /api/workspaces/123/time_entries",
		"DELETE /api/workspaces/123/time_entries/101",
	}
	if strings.Join(requests, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests = %q, want %q (original entry must not be updated)", requests, want)
	}
}

func TestApplyProjectSplitsDeletesCreatedEntriesWhenOriginalUpdateFails(t *testing.T) {
	oldCfg, oldTogglBase := cfg, togglBaseURL
	defer func() { cfg, togglBaseURL = oldCfg, oldTogglBase }()
	cfg = Config{}

	start := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	var deleted []string
	nextID := 100
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/workspaces/123/time_entries":
			nextID++
			json.NewEncoder(w).Encode(TogglTimeEntry{ID: nextID})
		case r.Method == "PUT" && r.URL.Path == "/api/workspaces/123/time_entries/1":
			http.Error(w, "boom", http.StatusInternalServerError)
		case r.Method == "GET" && r.URL.Path == "/api/me/time_entries/1":
			json.NewEncoder(w).Encode(TogglTimeEntry{ID: 1, Workspace: 123, Start: start, Stop: start.Add(3 * time.Hour)})
		case r.Method == "DELETE":
			deleted = append(deleted, r.URL.Path)
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	entry := TogglTimeEntry{ID: 1, Workspace: 123, Start: start, Stop: start.Add(3 * time.Hour)}
	if _, err := applyProjectSplits(entry, twoProjectSplits(start), ""); err == nil {
		t.Fatal("applyProjectSplits returned nil error, want original update failure")
	}
	want := []string{"/api/workspaces/123/time_entries/101", "/api/workspaces/123/time_entries/102"}
	if strings.Join(deleted, " ") != strings.Join(want, " ") {
		t.Fatalf("deleted = %q, want %q", deleted, want)
	}
}

func TestRepairSummariesKeepsProjectOfEntryThatHasOne(t *testing.T) {
	oldCfg, oldTogglBase := cfg, togglBaseURL
	defer func() { cfg, togglBaseURL = oldCfg, oldTogglBase }()

	start := time.Date(2026, 12, 8, 9, 45, 0, 0, time.UTC)
	repo := newCoAuthorFixtureRepo(t, start)
	cfg = Config{}
	cfg.Toggl.WorkspaceID = 123
	cfg.Git.User = "jane@example.com" // matches only the trailer
	cfg.Projects = map[string]ProjectConfig{"web": {ProjectID: 42, Repositories: []string{repo}}}

	stubClaude(t, func(_ string, _ []string, stdin string) (string, error) {
		if !strings.Contains(stdin, "Agent change for the user") {
			t.Fatalf("prompt missing the co-authored commit: %q", stdin)
		}
		return "Shipped the agent change", nil
	})
	entry := TogglTimeEntry{ID: 1, Workspace: 123, Project: 7, Start: start, Stop: start.Add(time.Hour), Description: badSummaryText}
	var saved []TogglTimeEntry
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/me/time_entries":
			json.NewEncoder(w).Encode([]TogglTimeEntry{entry})
		case r.Method == "PUT" && r.URL.Path == "/api/workspaces/123/time_entries/1":
			var got TogglTimeEntry
			json.NewDecoder(r.Body).Decode(&got)
			saved = append(saved, got)
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	cmd := repairSummariesCmd()
	cmd.SetArgs([]string{"--start", "2026-12-08T00:00:00Z", "--end", "2026-12-09T00:00:00Z"})
	output, err := captureStdout(func() error { return cmd.Execute() })
	if err != nil {
		t.Fatalf("repair-summaries returned error: %v", err)
	}
	if len(saved) != 1 {
		t.Fatalf("saved = %+v, want one update of entry 1", saved)
	}
	got := saved[0]
	if got.Description != "Shipped the agent change" || got.Project != 7 || !got.Start.Equal(entry.Start) || !got.Stop.Equal(entry.Stop) {
		t.Fatalf("saved entry = %+v, want new description with project 7 and the original time range", got)
	}
	for _, want := range []string{"Entry 1 (2026-12-08T09:45:00Z - 2026-12-08T10:45:00Z, project 7)", "Repaired entry 1.\n", "Repaired 1 entries."} {
		if !strings.Contains(output, want) {
			t.Fatalf("output missing %q: %q", want, output)
		}
	}
	if strings.Contains(output, "Split into") {
		t.Fatalf("entry with a project was split: %q", output)
	}
}

func TestRepairSummariesLeavesOriginalWhenSplitCreateFails(t *testing.T) {
	oldCfg, oldTogglBase := cfg, togglBaseURL
	defer func() { cfg, togglBaseURL = oldCfg, oldTogglBase }()

	start := time.Date(2026, 12, 8, 9, 45, 0, 0, time.UTC)
	webRepo := newCoAuthorFixtureRepo(t, start)
	apiRepo := t.TempDir()
	gitFixture(t, apiRepo, "init", "-q")
	commitFixture(t, apiRepo, "Jane Doe", start.Add(50*time.Minute), "API change")
	cfg = Config{}
	cfg.Toggl.WorkspaceID = 123
	cfg.Git.User = "Jane Doe"
	cfg.Projects = map[string]ProjectConfig{
		"web": {ProjectID: 42, Repositories: []string{webRepo}},
		"api": {ProjectID: 43, Repositories: []string{apiRepo}},
	}
	stubClaude(t, func(_ string, _ []string, _ string) (string, error) { return "Work", nil })

	entry := TogglTimeEntry{ID: 1, Workspace: 123, Start: start, Stop: start.Add(time.Hour), Description: badSummaryText}
	var writes []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/me/time_entries":
			json.NewEncoder(w).Encode([]TogglTimeEntry{entry})
		case r.Method == "POST" && r.URL.Path == "/api/workspaces/123/time_entries":
			writes = append(writes, r.Method+" "+r.URL.Path)
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			writes = append(writes, r.Method+" "+r.URL.Path)
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	cmd := repairSummariesCmd()
	cmd.SetArgs([]string{"--start", "2026-12-08T00:00:00Z", "--end", "2026-12-09T00:00:00Z"})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	if _, err := captureStdout(func() error { return cmd.Execute() }); err == nil || !strings.Contains(err.Error(), "split creation failed for project api (43)") {
		t.Fatalf("repair-summaries error = %v, want the api split creation failure", err)
	}
	if len(writes) != 1 || writes[0] != "POST /api/workspaces/123/time_entries" {
		t.Fatalf("writes = %q, want only the failed create and no update of entry 1", writes)
	}
}

func TestApplyProjectSplitsKeepsCreatedEntriesWhenFailedUpdateWasApplied(t *testing.T) {
	oldCfg, oldTogglBase := cfg, togglBaseURL
	defer func() { cfg, togglBaseURL = oldCfg, oldTogglBase }()
	cfg = Config{}

	start := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	entry, splits := subSecondSplits(start)
	stored := TogglTimeEntry{ID: 1, Workspace: 123, Start: start, Stop: entry.Stop.Truncate(time.Second)}
	var deleted []string
	nextID := 100
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/workspaces/123/time_entries":
			nextID++
			json.NewEncoder(w).Encode(TogglTimeEntry{ID: nextID})
		case r.Method == "PUT" && r.URL.Path == "/api/workspaces/123/time_entries/1":
			// Toggl applies the update, but the connection drops before the
			// client reads the response.
			json.NewDecoder(r.Body).Decode(&stored)
			stored.Start, stored.Stop = stored.Start.Truncate(time.Second), stored.Stop.Truncate(time.Second)
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
		case r.Method == "GET" && r.URL.Path == "/api/me/time_entries/1":
			json.NewEncoder(w).Encode(stored)
		case r.Method == "DELETE":
			deleted = append(deleted, r.URL.Path)
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	applied, err := applyProjectSplits(entry, splits, "")
	if err != nil {
		t.Fatalf("applyProjectSplits returned error %v, want success because Toggl applied the update", err)
	}
	if len(deleted) != 0 {
		t.Fatalf("deleted = %q, want no rollback after an applied update", deleted)
	}
	if applied[0].EntryID != 1 || applied[1].EntryID != 101 || applied[2].EntryID != 102 {
		t.Fatalf("applied entry IDs = %d, %d, %d; want 1, 101, 102", applied[0].EntryID, applied[1].EntryID, applied[2].EntryID)
	}
}

func TestApplyProjectSplitsKeepsCreatedEntriesWhenUpdateCheckFails(t *testing.T) {
	oldCfg, oldTogglBase := cfg, togglBaseURL
	defer func() { cfg, togglBaseURL = oldCfg, oldTogglBase }()
	cfg = Config{}

	start := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	nextID := 100
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/workspaces/123/time_entries":
			nextID++
			json.NewEncoder(w).Encode(TogglTimeEntry{ID: nextID})
		case r.Method == "PUT" || r.Method == "GET":
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	entry, splits := subSecondSplits(start)
	stderr := captureStderr(t, func() {
		if _, err := applyProjectSplits(entry, splits, ""); err == nil {
			t.Error("applyProjectSplits returned nil error, want original update failure")
		}
	})
	if !strings.Contains(stderr, "kept split entries [101 102]") {
		t.Fatalf("stderr = %q, want a warning naming the kept entries", stderr)
	}
}

func TestApplyProjectSplitsWarnsWhenRollbackDeleteFails(t *testing.T) {
	oldCfg, oldTogglBase := cfg, togglBaseURL
	defer func() { cfg, togglBaseURL = oldCfg, oldTogglBase }()
	cfg = Config{}

	start := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	posts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/workspaces/123/time_entries":
			posts++
			if posts == 2 {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			json.NewEncoder(w).Encode(TogglTimeEntry{ID: 101})
		case r.Method == "DELETE" && r.URL.Path == "/api/workspaces/123/time_entries/101":
			http.Error(w, "nope", http.StatusInternalServerError)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	entry := TogglTimeEntry{ID: 1, Workspace: 123, Start: start, Stop: start.Add(3 * time.Hour)}
	stderr := captureStderr(t, func() {
		if _, err := applyProjectSplits(entry, twoProjectSplits(start), ""); err == nil {
			t.Error("applyProjectSplits returned nil error, want create failure")
		}
	})
	if !strings.Contains(stderr, "could not delete split entry 101") {
		t.Fatalf("stderr = %q, want a warning naming entry 101", stderr)
	}
}

// failSecondSplitCreate serves a split run whose second create fails with
// fail; the first create returns entry 101 and its rollback delete succeeds.
func failSecondSplitCreate(t *testing.T, fail func(w http.ResponseWriter)) *httptest.Server {
	t.Helper()
	posts := 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/workspaces/123/time_entries":
			posts++
			if posts == 2 {
				fail(w)
				return
			}
			json.NewEncoder(w).Encode(TogglTimeEntry{ID: 101})
		case r.Method == "DELETE" && r.URL.Path == "/api/workspaces/123/time_entries/101":
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
}

func TestApplyProjectSplitsHintsAtExtraEntryWhenCreateOutcomeIsUnknown(t *testing.T) {
	cases := map[string]func(w http.ResponseWriter){
		"server error": func(w http.ResponseWriter) { http.Error(w, "boom", http.StatusBadGateway) },
		"connection reset": func(w http.ResponseWriter) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			conn.Close()
		},
	}
	for name, fail := range cases {
		t.Run(name, func(t *testing.T) {
			oldCfg, oldTogglBase := cfg, togglBaseURL
			defer func() { cfg, togglBaseURL = oldCfg, oldTogglBase }()
			cfg = Config{}

			start := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
			server := failSecondSplitCreate(t, fail)
			defer server.Close()
			togglBaseURL = server.URL + "/api/"

			entry := TogglTimeEntry{ID: 1, Workspace: 123, Start: start, Stop: start.Add(3 * time.Hour)}
			stderr := captureStderr(t, func() {
				if _, err := applyProjectSplits(entry, twoProjectSplits(start), ""); err == nil {
					t.Error("applyProjectSplits returned nil error, want create failure")
				}
			})
			for _, want := range []string{"ops (44)", "2026-12-08T11:00:00Z", "2026-12-08T12:00:00Z", `"Ops work"`, "check Toggl for an extra entry"} {
				if !strings.Contains(stderr, want) {
					t.Fatalf("stderr = %q, want it to contain %q", stderr, want)
				}
			}
		})
	}
}

func TestApplyProjectSplitsGivesNoExtraEntryHintWhenTogglRejectsCreate(t *testing.T) {
	oldCfg, oldTogglBase := cfg, togglBaseURL
	defer func() { cfg, togglBaseURL = oldCfg, oldTogglBase }()
	cfg = Config{}

	start := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	server := failSecondSplitCreate(t, func(w http.ResponseWriter) {
		http.Error(w, "Stop and duration mismatch", http.StatusBadRequest)
	})
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	entry := TogglTimeEntry{ID: 1, Workspace: 123, Start: start, Stop: start.Add(3 * time.Hour)}
	stderr := captureStderr(t, func() {
		if _, err := applyProjectSplits(entry, twoProjectSplits(start), ""); err == nil {
			t.Error("applyProjectSplits returned nil error, want create failure")
		}
	})
	if strings.Contains(stderr, "extra entry") {
		t.Fatalf("stderr = %q, want no extra-entry hint for a rejected create", stderr)
	}
}

// subSecondSplits mirrors toggl stop: the entry stop comes from nowFunc() and
// carries nanoseconds, while Toggl stores and returns whole seconds.
func subSecondSplits(start time.Time) (TogglTimeEntry, []ProjectSplit) {
	stop := start.Add(3*time.Hour + 123456789*time.Nanosecond)
	splits := twoProjectSplits(start)
	splits[2].Stop = stop
	splits[2].Duration = stop.Sub(splits[2].Start)
	return TogglTimeEntry{ID: 1, Workspace: 123, Start: start, Stop: stop}, splits
}

func TestApplyProjectSplitsRollsBackSubSecondEntryWhenUpdateFails(t *testing.T) {
	oldCfg, oldTogglBase := cfg, togglBaseURL
	defer func() { cfg, togglBaseURL = oldCfg, oldTogglBase }()
	cfg = Config{}

	start := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	entry, splits := subSecondSplits(start)
	var deleted []string
	nextID := 100
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/workspaces/123/time_entries":
			nextID++
			json.NewEncoder(w).Encode(TogglTimeEntry{ID: nextID})
		case r.Method == "PUT" && r.URL.Path == "/api/workspaces/123/time_entries/1":
			http.Error(w, "boom", http.StatusInternalServerError)
		case r.Method == "GET" && r.URL.Path == "/api/me/time_entries/1":
			// Unchanged, in the whole seconds Toggl stores.
			json.NewEncoder(w).Encode(TogglTimeEntry{ID: 1, Workspace: 123, Start: entry.Start, Stop: entry.Stop.Truncate(time.Second)})
		case r.Method == "DELETE":
			deleted = append(deleted, r.URL.Path)
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	if _, err := applyProjectSplits(entry, splits, ""); err == nil {
		t.Fatal("applyProjectSplits returned nil error, want the failed update reported")
	}
	want := []string{"/api/workspaces/123/time_entries/101", "/api/workspaces/123/time_entries/102"}
	if strings.Join(deleted, " ") != strings.Join(want, " ") {
		t.Fatalf("deleted = %q, want %q", deleted, want)
	}
}

func TestApplyProjectSplitsKeepsCreatedEntriesWhenEntryChangedUnexpectedly(t *testing.T) {
	oldCfg, oldTogglBase := cfg, togglBaseURL
	defer func() { cfg, togglBaseURL = oldCfg, oldTogglBase }()
	cfg = Config{}

	start := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	entry, splits := subSecondSplits(start)
	var deleted []string
	nextID := 100
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/workspaces/123/time_entries":
			nextID++
			json.NewEncoder(w).Encode(TogglTimeEntry{ID: nextID})
		case r.Method == "PUT" && r.URL.Path == "/api/workspaces/123/time_entries/1":
			http.Error(w, "boom", http.StatusInternalServerError)
		case r.Method == "GET" && r.URL.Path == "/api/me/time_entries/1":
			// Neither the old nor the new range: someone else edited it.
			json.NewEncoder(w).Encode(TogglTimeEntry{ID: 1, Workspace: 123, Start: start, Stop: start.Add(30 * time.Minute)})
		case r.Method == "DELETE":
			deleted = append(deleted, r.URL.Path)
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	togglBaseURL = server.URL + "/api/"

	stderr := captureStderr(t, func() {
		if _, err := applyProjectSplits(entry, splits, ""); err == nil {
			t.Error("applyProjectSplits returned nil error, want the failed update reported")
		}
	})
	if len(deleted) != 0 {
		t.Fatalf("deleted = %q, want the split entries kept", deleted)
	}
	if !strings.Contains(stderr, "entry 1 changed unexpectedly") || !strings.Contains(stderr, "kept split entries [101 102]") {
		t.Fatalf("stderr = %q, want a warning naming the kept entries", stderr)
	}
}
