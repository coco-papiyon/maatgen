package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coco-papiyon/maatgen/apps/agent-manager/internal/protocol"
	"github.com/coco-papiyon/maatgen/apps/agent-manager/internal/storage"
)

func TestSessionAndRunLifecycle(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	createdAt := time.Date(2026, 8, 15, 1, 2, 3, 4, time.UTC)
	session := protocol.AgentSession{
		ID:        "session-1",
		Agent:     protocol.AgentCodex,
		Workspace: "C:/workspace/project",
		Status:    protocol.SessionActive,
		CreatedAt: createdAt,
	}
	if err := store.CreateSession(ctx, session); err != nil {
		t.Fatalf("create session: %v", err)
	}

	gotSession, err := store.GetSession(ctx, session.ID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if gotSession.ID != session.ID || !gotSession.CreatedAt.Equal(createdAt) {
		t.Fatalf("session = %#v, want %#v", gotSession, session)
	}

	threadID := "thread-1"
	if err := store.UpdateSessionThreadID(ctx, session.ID, threadID); err != nil {
		t.Fatalf("update thread id: %v", err)
	}
	gotSession, err = store.GetSession(ctx, session.ID)
	if err != nil || gotSession.AgentThreadID == nil || *gotSession.AgentThreadID != threadID {
		t.Fatalf("updated session = %#v, err = %v", gotSession, err)
	}

	run := protocol.AgentRun{
		ID:        "run-1",
		SessionID: session.ID,
		Status:    protocol.RunQueued,
		Prompt:    "Implement the change",
	}
	if err := store.CreateRun(ctx, run); err != nil {
		t.Fatalf("create run: %v", err)
	}
	gotSession, err = store.GetSession(ctx, session.ID)
	if err != nil || gotSession.ActiveRunStatus == nil || *gotSession.ActiveRunStatus != protocol.RunQueued {
		t.Fatalf("session active run status = %v, err = %v", gotSession.ActiveRunStatus, err)
	}

	startedAt := createdAt.Add(time.Minute)
	finishedAt := startedAt.Add(2 * time.Minute)
	exitCode := 0
	run.Status = protocol.RunCompleted
	run.StartedAt = &startedAt
	run.FinishedAt = &finishedAt
	run.ExitCode = &exitCode
	if err := store.UpdateRun(ctx, run); err != nil {
		t.Fatalf("update run: %v", err)
	}
	gotSession, err = store.GetSession(ctx, session.ID)
	if err != nil || gotSession.ActiveRunStatus != nil {
		t.Fatalf("completed session active run status = %v, err = %v", gotSession.ActiveRunStatus, err)
	}

	gotRun, err := store.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if gotRun.Status != protocol.RunCompleted || gotRun.ExitCode == nil || *gotRun.ExitCode != 0 {
		t.Fatalf("run = %#v", gotRun)
	}

	closedAt := finishedAt.Add(time.Minute)
	if err := store.CloseSession(ctx, session.ID, closedAt); err != nil {
		t.Fatalf("close session: %v", err)
	}
	gotSession, err = store.GetSession(ctx, session.ID)
	if err != nil || gotSession.Status != protocol.SessionClosed || gotSession.ClosedAt == nil {
		t.Fatalf("closed session = %#v, err = %v", gotSession, err)
	}

	sessions, err := store.ListSessions(ctx, 10, nil, "", "")
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions = %#v, err = %v", sessions, err)
	}
}

func TestNotFoundAndForeignKey(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	if _, err := store.GetSession(ctx, "missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("get missing session error = %v", err)
	}

	err = store.CreateRun(ctx, protocol.AgentRun{
		ID:        "run-1",
		SessionID: "missing",
		Status:    protocol.RunQueued,
		Prompt:    "invalid",
	})
	if err == nil {
		t.Fatal("create run without session succeeded")
	}
}

func TestCloseSessionRejectsActiveRun(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	session := protocol.AgentSession{ID: "session-active", Agent: protocol.AgentCodex, Workspace: "C:/workspace", Status: protocol.SessionActive, CreatedAt: time.Now().UTC()}
	if err := store.CreateSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateRun(ctx, protocol.AgentRun{ID: "run-active", SessionID: session.ID, Status: protocol.RunRunning, Prompt: "work"}); err != nil {
		t.Fatal(err)
	}
	if err := store.CloseSession(ctx, session.ID, time.Now().UTC()); !errors.Is(err, storage.ErrRunActive) {
		t.Fatalf("close error = %v", err)
	}
}

func TestListSessionsWithKeysetCursor(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	base := time.Date(2026, 8, 15, 1, 0, 0, 0, time.UTC)
	for index := 1; index <= 3; index++ {
		session := protocol.AgentSession{
			ID: "session-" + string(rune('0'+index)), Agent: protocol.AgentCodex,
			Workspace: "C:/workspace",
			Status:    protocol.SessionActive, CreatedAt: base.Add(time.Duration(index) * time.Minute),
		}
		if err := store.CreateSession(ctx, session); err != nil {
			t.Fatalf("create session %d: %v", index, err)
		}
	}

	first, err := store.ListSessions(ctx, 2, nil, "", "")
	if err != nil || len(first) != 2 || first[0].ID != "session-3" || first[1].ID != "session-2" {
		t.Fatalf("first page = %#v, err = %v", first, err)
	}
	second, err := store.ListSessions(ctx, 2, &protocol.SessionCursor{UpdatedAt: first[1].UpdatedAt, ID: first[1].ID}, "", "")
	if err != nil || len(second) != 1 || second[0].ID != "session-1" {
		t.Fatalf("second page = %#v, err = %v", second, err)
	}
}

func TestListSessionsOrdersByActivityAcrossPages(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	base := time.Date(2026, 8, 15, 1, 0, 0, 0, time.UTC)
	for index, id := range []string{"old", "middle", "new"} {
		if err := store.CreateSession(ctx, protocol.AgentSession{
			ID: id, Agent: protocol.AgentCodex, Workspace: "C:/repo",
			Status: protocol.SessionActive, CreatedAt: base.Add(time.Duration(index) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}

	latest := base.Add(3*time.Minute + 10*time.Millisecond)
	for _, event := range []protocol.SessionEvent{
		{ID: "first", SessionID: "old", Source: protocol.EventSourceUser, Type: protocol.EventTypeUserPrompt, Timestamp: latest},
		{ID: "late", SessionID: "old", Source: protocol.EventSourceManager, Type: protocol.EventTypeRunCompleted, Timestamp: base},
	} {
		if _, err := store.AppendEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.CloseSession(ctx, "middle", latest); err != nil {
		t.Fatal(err)
	}
	first, err := store.ListSessions(ctx, 1, nil, "", "C:/repo")
	if err != nil || len(first) != 1 || first[0].ID != "old" || !first[0].UpdatedAt.Equal(latest) {
		t.Fatalf("first page = %#v, err = %v", first, err)
	}
	cursor := &protocol.SessionCursor{UpdatedAt: first[0].UpdatedAt, ID: first[0].ID}
	second, err := store.ListSessions(ctx, 2, cursor, "", "C:/repo")
	if err != nil || len(second) != 2 || second[0].ID != "middle" || !second[0].UpdatedAt.Equal(latest) || second[1].ID != "new" {
		t.Fatalf("second page = %#v, err = %v", second, err)
	}

	reopened := latest.Add(time.Millisecond)
	if err := store.ReopenSession(ctx, "middle", reopened); err != nil {
		t.Fatal(err)
	}
	first, err = store.ListSessions(ctx, 1, nil, protocol.SessionActive, "")
	if err != nil || len(first) != 1 || first[0].ID != "middle" || !first[0].UpdatedAt.Equal(reopened) {
		t.Fatalf("first page after reopening = %#v, err = %v", first, err)
	}
}

func TestListSessionsFiltersByStatus(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	base := time.Date(2026, 8, 15, 1, 0, 0, 0, time.UTC)
	active := protocol.AgentSession{ID: "session-active", Agent: protocol.AgentCodex, Workspace: "C:/workspace", Status: protocol.SessionActive, CreatedAt: base}
	closed := protocol.AgentSession{ID: "session-closed", Agent: protocol.AgentCodex, Workspace: "C:/workspace", Status: protocol.SessionActive, CreatedAt: base.Add(time.Minute)}
	if err := store.CreateSession(ctx, active); err != nil {
		t.Fatalf("create active session: %v", err)
	}
	if err := store.CreateSession(ctx, closed); err != nil {
		t.Fatalf("create closed session: %v", err)
	}
	if err := store.CloseSession(ctx, closed.ID, base.Add(2*time.Minute)); err != nil {
		t.Fatalf("close session: %v", err)
	}

	activeOnly, err := store.ListSessions(ctx, 10, nil, protocol.SessionActive, "")
	if err != nil || len(activeOnly) != 1 || activeOnly[0].ID != active.ID {
		t.Fatalf("active only = %#v, err = %v", activeOnly, err)
	}

	closedOnly, err := store.ListSessions(ctx, 10, nil, protocol.SessionClosed, "")
	if err != nil || len(closedOnly) != 1 || closedOnly[0].ID != closed.ID {
		t.Fatalf("closed only = %#v, err = %v", closedOnly, err)
	}

	all, err := store.ListSessions(ctx, 10, nil, "", "")
	if err != nil || len(all) != 2 {
		t.Fatalf("all = %#v, err = %v", all, err)
	}
}

func TestListSessionsFiltersRepositoryBeforePagination(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	createdAt := time.Date(2026, 8, 15, 1, 0, 0, 0, time.UTC)
	items := []protocol.AgentSession{
		{ID: "older", Workspace: "C:/repo"},
		{ID: "newer", Workspace: "C:/repo"},
		{ID: "different-repository", Workspace: "C:/repo-copy"},
		{ID: "same-path-directory", Workspace: "C:/repo", WorkspaceKind: protocol.WorkspaceDirectory},
		{ID: "different-directory", Workspace: "C:/directory", WorkspaceKind: protocol.WorkspaceDirectory},
	}
	for i, session := range items {
		session.Agent = protocol.AgentCodex
		session.Status = protocol.SessionActive
		session.CreatedAt = createdAt.Add(time.Duration(i) * time.Minute)
		if err := store.CreateSession(ctx, session); err != nil {
			t.Fatal(err)
		}
	}

	workspaces, err := store.ListSessionRepositories(ctx)
	if err != nil || !slices.Equal(workspaces, []string{"C:/repo", "C:/repo-copy"}) {
		t.Fatalf("workspaces=%v, err=%v", workspaces, err)
	}
	first, err := store.ListSessions(ctx, 1, nil, protocol.SessionActive, "C:/repo")
	if err != nil || len(first) != 1 || first[0].ID != "newer" {
		t.Fatalf("first repository page=%#v, err=%v", first, err)
	}
	cursor := &protocol.SessionCursor{UpdatedAt: first[0].UpdatedAt, ID: first[0].ID}
	second, err := store.ListSessions(ctx, 1, cursor, protocol.SessionActive, "C:/repo")
	if err != nil || len(second) != 1 || second[0].ID != "older" {
		t.Fatalf("second repository page=%#v, err=%v", second, err)
	}
}

func TestSessionDetailAndListIncludeFirstPrompt(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	base := time.Date(2026, 8, 15, 1, 0, 0, 0, time.UTC)
	withRuns := protocol.AgentSession{ID: "session-with-runs", Agent: protocol.AgentCodex, Workspace: "C:/workspace", Status: protocol.SessionActive, CreatedAt: base}
	withoutRuns := protocol.AgentSession{ID: "session-without-runs", Agent: protocol.AgentCodex, Workspace: "C:/workspace", Status: protocol.SessionActive, CreatedAt: base.Add(time.Minute)}
	if err := store.CreateSession(ctx, withRuns); err != nil {
		t.Fatalf("create session with runs: %v", err)
	}
	if err := store.CreateSession(ctx, withoutRuns); err != nil {
		t.Fatalf("create session without runs: %v", err)
	}
	if err := store.CreateRun(ctx, protocol.AgentRun{ID: "run-1", SessionID: withRuns.ID, Status: protocol.RunCompleted, Prompt: "first instruction"}); err != nil {
		t.Fatalf("create first run: %v", err)
	}
	if err := store.CreateRun(ctx, protocol.AgentRun{ID: "run-2", SessionID: withRuns.ID, Status: protocol.RunCompleted, Prompt: "second instruction"}); err != nil {
		t.Fatalf("create second run: %v", err)
	}

	sessions, err := store.ListSessions(ctx, 10, nil, "", "")
	if err != nil {
		t.Fatalf("list sessions: %v", err)
	}
	var gotWithRuns, gotWithoutRuns *protocol.AgentSession
	for i := range sessions {
		switch sessions[i].ID {
		case withRuns.ID:
			gotWithRuns = &sessions[i]
		case withoutRuns.ID:
			gotWithoutRuns = &sessions[i]
		}
	}
	if gotWithRuns == nil || gotWithRuns.FirstPrompt == nil || *gotWithRuns.FirstPrompt != "first instruction" {
		t.Fatalf("session with runs first prompt = %#v", gotWithRuns)
	}
	if gotWithoutRuns == nil || gotWithoutRuns.FirstPrompt != nil {
		t.Fatalf("session without runs first prompt = %#v", gotWithoutRuns)
	}
	detail, err := store.GetSession(ctx, withRuns.ID)
	if err != nil || detail.FirstPrompt == nil || *detail.FirstPrompt != *gotWithRuns.FirstPrompt {
		t.Fatalf("session detail first prompt = %#v, err = %v", detail.FirstPrompt, err)
	}
	detail, err = store.GetSession(ctx, withoutRuns.ID)
	if err != nil || detail.FirstPrompt != nil {
		t.Fatalf("session detail without runs first prompt = %#v, err = %v", detail.FirstPrompt, err)
	}
}

func TestListSessionsIncludesActiveRunStatus(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	base := time.Date(2026, 8, 15, 1, 0, 0, 0, time.UTC)
	statuses := []protocol.RunStatus{
		protocol.RunQueued,
		protocol.RunStarting,
		protocol.RunRunning,
		protocol.RunWaitingForApproval,
		protocol.RunCompleted,
	}
	for index, status := range statuses {
		session := protocol.AgentSession{
			ID:        fmt.Sprintf("session-%d", index),
			Agent:     protocol.AgentCodex,
			Workspace: "C:/workspace",
			Status:    protocol.SessionActive,
			CreatedAt: base.Add(time.Duration(index) * time.Minute),
		}
		if err := store.CreateSession(ctx, session); err != nil {
			t.Fatalf("create session for %s: %v", status, err)
		}
		if err := store.CreateRun(ctx, protocol.AgentRun{
			ID:        fmt.Sprintf("run-%d", index),
			SessionID: session.ID,
			Status:    status,
			Prompt:    "work",
		}); err != nil {
			t.Fatalf("create %s run: %v", status, err)
		}
	}

	sessions, err := store.ListSessions(ctx, 10, nil, "", "")
	if err != nil {
		t.Fatalf("list sessions: %v", err)
	}
	for _, session := range sessions {
		index := int(session.ID[len("session-")] - '0')
		want := statuses[index]
		if want == protocol.RunCompleted {
			if session.ActiveRunStatus != nil {
				t.Fatalf("completed session active status = %q, want nil", *session.ActiveRunStatus)
			}
			continue
		}
		if session.ActiveRunStatus == nil || *session.ActiveRunStatus != want {
			t.Fatalf("session %s active status = %v, want %q", session.ID, session.ActiveRunStatus, want)
		}
	}
}

func TestFailInterruptedRuns(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	base := time.Date(2026, 8, 15, 1, 0, 0, 0, time.UTC)
	nonTerminal := []protocol.RunStatus{
		protocol.RunQueued, protocol.RunStarting, protocol.RunRunning, protocol.RunWaitingForApproval,
	}
	for index, status := range nonTerminal {
		session := protocol.AgentSession{
			ID: fmt.Sprintf("session-%d", index), Agent: protocol.AgentCodex, Workspace: "C:/workspace",
			Status: protocol.SessionActive, CreatedAt: base.Add(time.Duration(index) * time.Minute),
		}
		if err := store.CreateSession(ctx, session); err != nil {
			t.Fatalf("create session for %s: %v", status, err)
		}
		if err := store.CreateRun(ctx, protocol.AgentRun{
			ID: fmt.Sprintf("run-%d", index), SessionID: session.ID, Status: status, Prompt: "work",
		}); err != nil {
			t.Fatalf("create %s run: %v", status, err)
		}
	}
	terminalSession := protocol.AgentSession{
		ID: "session-terminal", Agent: protocol.AgentCodex, Workspace: "C:/workspace",
		Status: protocol.SessionActive, CreatedAt: base,
	}
	if err := store.CreateSession(ctx, terminalSession); err != nil {
		t.Fatalf("create terminal session: %v", err)
	}
	if err := store.CreateRun(ctx, protocol.AgentRun{
		ID: "run-terminal", SessionID: terminalSession.ID, Status: protocol.RunCompleted, Prompt: "work",
	}); err != nil {
		t.Fatalf("create terminal run: %v", err)
	}

	finishedAt := base.Add(time.Hour)
	interrupted, err := store.FailInterruptedRuns(ctx, finishedAt)
	if err != nil {
		t.Fatalf("fail interrupted runs: %v", err)
	}
	if len(interrupted) != len(nonTerminal) {
		t.Fatalf("interrupted runs = %#v, want %d entries", interrupted, len(nonTerminal))
	}
	seen := make(map[string]string, len(interrupted))
	for _, run := range interrupted {
		seen[run.ID] = run.SessionID
	}
	for index := range nonTerminal {
		runID, sessionID := fmt.Sprintf("run-%d", index), fmt.Sprintf("session-%d", index)
		if seen[runID] != sessionID {
			t.Fatalf("interrupted runs missing %s -> %s: %#v", runID, sessionID, interrupted)
		}
		gotRun, err := store.GetRun(ctx, runID)
		if err != nil {
			t.Fatalf("get run %s: %v", runID, err)
		}
		if gotRun.Status != protocol.RunFailed {
			t.Fatalf("run %s status = %q, want failed", runID, gotRun.Status)
		}
		if gotRun.FinishedAt == nil || !gotRun.FinishedAt.Equal(finishedAt) {
			t.Fatalf("run %s finished at = %v, want %v", runID, gotRun.FinishedAt, finishedAt)
		}
	}

	gotTerminalRun, err := store.GetRun(ctx, "run-terminal")
	if err != nil {
		t.Fatalf("get terminal run: %v", err)
	}
	if gotTerminalRun.Status != protocol.RunCompleted {
		t.Fatalf("terminal run status = %q, want completed (untouched)", gotTerminalRun.Status)
	}

	// A second call finds nothing left to interrupt.
	again, err := store.FailInterruptedRuns(ctx, finishedAt.Add(time.Minute))
	if err != nil {
		t.Fatalf("fail interrupted runs (second call): %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("second call interrupted = %#v, want none", again)
	}
}

func TestMigrationsAreIdempotent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "manager.db")
	first, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("first close: %v", err)
	}

	second, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	defer second.Close()
}

func TestMigrationVersionsAreUnique(t *testing.T) {
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[int]string)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		versionText, _, ok := strings.Cut(entry.Name(), "_")
		if !ok {
			t.Fatalf("invalid migration name %q", entry.Name())
		}
		version, err := strconv.Atoi(versionText)
		if err != nil {
			t.Fatalf("parse migration version %q: %v", entry.Name(), err)
		}
		if previous, exists := seen[version]; exists {
			t.Fatalf("duplicate migration version %03d: %s and %s", version, previous, entry.Name())
		}
		seen[version] = entry.Name()
	}
}

func TestRuleItemUniqueMigrationPreservesHistoryAndBlocksFutureDuplicates(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "manager.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if entry.Name() >= "017_" || entry.IsDir() {
			continue
		}
		content, readErr := migrationsFS.ReadFile("migrations/" + entry.Name())
		if readErr != nil {
			t.Fatal(readErr)
		}
		if _, err = db.ExecContext(ctx, string(content)); err != nil {
			t.Fatalf("apply %s: %v", entry.Name(), err)
		}
		versionText, _, _ := strings.Cut(entry.Name(), "_")
		version, _ := strconv.Atoi(versionText)
		if _, err = db.ExecContext(ctx, "INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?)", version, "2026-08-24T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO github_repository_monitors(
		repository, host, owner, name, remote_name, enabled, poll_interval_seconds,
		coalesce_queue_limit, created_at, updated_at
	) VALUES ('C:/repo', 'github.com', 'owner', 'repo', 'origin', 1, 300, 20,
		'2026-08-24T00:00:00Z', '2026-08-24T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO github_trigger_rules(
		id, repository, name, enabled, event_kinds_json, filters_json,
		prompt_template, provider, concurrency_policy, created_at, updated_at
	) VALUES ('rule-1', 'C:/repo', 'Rule', 1, '["issue"]', '{}',
		'Run', 'codex', 'coalesce', '2026-08-24T00:00:00Z', '2026-08-24T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	for _, values := range []struct{ id, action, key, created string }{
		{"event-opened", "opened", "old-opened-key", "2026-08-24T01:00:00Z"},
		{"event-closed", "closed", "old-closed-key", "2026-08-24T02:00:00Z"},
	} {
		if _, err = db.ExecContext(ctx, `INSERT INTO github_monitor_events(
			id, repository, rule_id, kind, number, action, after_state_hash,
			delivery_key, status, item_snapshot_json, created_at, updated_at
		) VALUES (?, 'C:/repo', 'rule-1', 'issue', 7, ?, 'hash', ?, 'completed', '{}', ?, ?)`,
			values.id, values.action, values.key, values.created, values.created); err != nil {
			t.Fatal(err)
		}
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("upgrade store: %v", err)
	}
	defer store.Close()
	var total, keyed int
	if err = store.db.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(delivery_key)
		FROM github_monitor_events WHERE rule_id = 'rule-1' AND kind = 'issue' AND number = 7`).Scan(&total, &keyed); err != nil {
		t.Fatal(err)
	}
	if total != 2 || keyed != 1 {
		t.Fatalf("migrated events: total=%d keyed=%d, want preserved total=2 keyed=1", total, keyed)
	}

	ruleID := "rule-1"
	event := testMonitorEvent("event-reopened", "C:/repo", time.Date(2026, 8, 24, 3, 0, 0, 0, time.UTC))
	event.RuleID = &ruleID
	event.Number = 7
	event.Action = "reopened"
	if inserted, insertErr := store.InsertMonitorEvent(ctx, event); insertErr != nil || inserted {
		t.Fatalf("post-migration duplicate: inserted=%v err=%v, want silent deduplication", inserted, insertErr)
	}
}

func TestMultiAgentMigrationPreservesCodexSessions(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "manager.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for version, name := range []string{"001_initial.sql", "002_change_store.sql", "003_session_cleanup.sql", "004_direct_checkpoints.sql"} {
		content, readErr := migrationsFS.ReadFile("migrations/" + name)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if _, err = db.ExecContext(ctx, string(content)); err != nil {
			t.Fatalf("apply %s: %v", name, err)
		}
		if _, err = db.ExecContext(ctx, "INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?)", version+1, formatTime(time.Now().UTC())); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO sessions(id, agent, workspace, codex_thread_id, status, created_at) VALUES ('session-old', 'codex', 'C:/repo', 'thread-old', 'active', '2026-08-15T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO runs(id, session_id, status, prompt, created_at) VALUES ('run-old', 'session-old', 'completed', 'done', '2026-08-15T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO events(id, session_id, run_id, sequence, source, event_type, schema_version, payload_json, created_at) VALUES ('event-old', 'session-old', 'run-old', 1, 'codex', 'run_completed', 1, '{}', '2026-08-15T01:00:00.123Z')`); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("upgrade store: %v", err)
	}
	defer store.Close()
	session, err := store.GetSession(ctx, "session-old")
	if err != nil || session.AgentThreadID == nil || *session.AgentThreadID != "thread-old" {
		t.Fatalf("session = %#v, err = %v", session, err)
	}
	if want := time.Date(2026, 8, 15, 1, 0, 0, int(123*time.Millisecond), time.UTC); !session.UpdatedAt.Equal(want) {
		t.Fatalf("migrated session updatedAt = %v, want %v", session.UpdatedAt, want)
	}
	if _, err = store.GetRun(ctx, "run-old"); err != nil {
		t.Fatalf("preserved run: %v", err)
	}
	events, err := store.ListEventsAfter(ctx, "session-old", 0, 10)
	if err != nil || len(events) != 1 || events[0].Source != protocol.EventSourceCodex {
		t.Fatalf("events = %#v, err = %v", events, err)
	}
}

func TestPriorityMigrationPreservesExistingSettings(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("CREATE TABLE github_trigger_rules (id TEXT PRIMARY KEY, name TEXT, priority TEXT NOT NULL DEFAULT 'medium' CHECK (priority IN ('high','medium','low'))); INSERT INTO github_trigger_rules VALUES ('a','A','high'),('b','B','medium'),('c','C','low')"); err != nil {
		t.Fatal(err)
	}
	migration, err := migrationsFS.ReadFile("migrations/023_github_priority_five_levels.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(string(migration)); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"a": "1", "b": "3", "c": "5"} {
		var got, name string
		if err = db.QueryRow("SELECT priority, name FROM github_trigger_rules WHERE id = ?", id).Scan(&got, &name); err != nil {
			t.Fatal(err)
		}
		if got != want || name == "" {
			t.Fatalf("%s priority=%s name=%s", id, got, name)
		}
	}
	for _, priority := range []string{"1", "2", "3", "4", "5"} {
		if _, err = db.Exec("INSERT INTO github_trigger_rules(id, priority) VALUES (?, ?)", "new-"+priority, priority); err != nil {
			t.Fatal(err)
		}
	}
	for _, priority := range []string{"0", "6", "high", "medium", "low"} {
		if _, err = db.Exec("INSERT INTO github_trigger_rules(id, priority) VALUES (?, ?)", "invalid-"+priority, priority); err == nil {
			t.Fatalf("accepted %s", priority)
		}
	}
	if _, err = db.Exec("INSERT INTO github_trigger_rules(id) VALUES ('default')"); err != nil {
		t.Fatal(err)
	}
	var got string
	if err = db.QueryRow("SELECT priority FROM github_trigger_rules WHERE id = 'default'").Scan(&got); err != nil || got != "3" {
		t.Fatalf("default=%s err=%v", got, err)
	}
}
