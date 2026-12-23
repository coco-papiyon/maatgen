package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/coco-papiyon/maatgen/apps/agent-manager/internal/protocol"
	"github.com/coco-papiyon/maatgen/apps/agent-manager/internal/storage"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

type Store struct {
	db             *sql.DB
	eventPublisher EventPublisher
}

type EventPublisher interface {
	Publish(sessionID string)
}

type Option func(*Store)

func WithEventPublisher(publisher EventPublisher) Option {
	return func(store *Store) {
		store.eventPublisher = publisher
	}
}

func Open(ctx context.Context, path string, options ...Option) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)

	store := &Store{db: db}
	for _, option := range options {
		option(store)
	}
	if err := store.initialize(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) initialize(ctx context.Context) error {
	for _, pragma := range []string{
		"PRAGMA busy_timeout = 5000",
		"PRAGMA journal_mode = WAL",
		"PRAGMA foreign_keys = OFF",
		// Migrations that rebuild a parent table keep child foreign keys bound
		// to the final table name rather than following the temporary rename.
		"PRAGMA legacy_alter_table = ON",
	} {
		if _, err := s.db.ExecContext(ctx, pragma); err != nil {
			return fmt.Errorf("configure sqlite: %w", err)
		}
	}
	if err := s.migrate(ctx); err != nil {
		_, _ = s.db.ExecContext(context.WithoutCancel(ctx), "PRAGMA legacy_alter_table = OFF")
		_, _ = s.db.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys = ON")
		return err
	}
	var foreignKeyViolation string
	if err := s.db.QueryRowContext(ctx, "SELECT COALESCE((SELECT `table` FROM pragma_foreign_key_check LIMIT 1), '')").Scan(&foreignKeyViolation); err != nil {
		return fmt.Errorf("check migrated sqlite foreign keys: %w", err)
	}
	if foreignKeyViolation != "" {
		return fmt.Errorf("check migrated sqlite foreign keys: table %s has an invalid reference", foreignKeyViolation)
	}
	if _, err := s.db.ExecContext(ctx, "PRAGMA legacy_alter_table = OFF"); err != nil {
		return fmt.Errorf("restore sqlite alter-table behavior: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, "PRAGMA foreign_keys = ON"); err != nil {
		return fmt.Errorf("enable sqlite foreign keys: %w", err)
	}
	return nil
}

// DeleteEmptySessions removes sessions that have no runs and no events.
// Returns the number of deleted sessions.
func (s *Store) DeleteEmptySessions(ctx context.Context) (int64, error) {
	result, err := s.db.ExecContext(ctx, `
		DELETE FROM sessions WHERE id IN (
			SELECT s.id FROM sessions s
			LEFT JOIN runs r ON r.session_id = s.id
			LEFT JOIN events e ON e.session_id = s.id
			WHERE r.id IS NULL AND e.id IS NULL
		)`)
	if err != nil {
		return 0, fmt.Errorf("delete empty sessions: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("delete empty sessions rows affected: %w", err)
	}
	return affected, nil
}

// InterruptedRun identifies a Run that FailInterruptedRuns moved to the
// failed status.
type InterruptedRun struct {
	ID        string
	SessionID string
}

// FailInterruptedRuns marks every Run left in a non-terminal status (queued,
// starting, running, waiting_for_approval) as failed. Those statuses are
// only ever set by the process that started the Run, so finding one at
// startup means the previous process exited (crash or restart) before
// recording a terminal state for it. It returns the affected runs so the
// caller can also append a run_failed event to each one's Session: the Web
// UI reconstructs whether a Session's composer should stay disabled purely
// from event history (see restoreActiveRun in App.vue), so the status flip
// alone would leave a stale "running" Session with no terminal event ever
// stuck as unusable after a restart.
func (s *Store) FailInterruptedRuns(ctx context.Context, finishedAt time.Time) ([]InterruptedRun, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("fail interrupted runs: begin: %w", err)
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `SELECT id, session_id FROM runs
		WHERE status IN ('queued', 'starting', 'running', 'waiting_for_approval')`)
	if err != nil {
		return nil, fmt.Errorf("list interrupted runs: %w", err)
	}
	var interrupted []InterruptedRun
	for rows.Next() {
		var run InterruptedRun
		if err := rows.Scan(&run.ID, &run.SessionID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan interrupted run: %w", err)
		}
		interrupted = append(interrupted, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list interrupted runs: %w", err)
	}
	if len(interrupted) > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE runs SET status = 'failed', finished_at = COALESCE(finished_at, ?)
			WHERE status IN ('queued', 'starting', 'running', 'waiting_for_approval')`, formatTime(finishedAt)); err != nil {
			return nil, fmt.Errorf("fail interrupted runs: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("fail interrupted runs: commit: %w", err)
	}
	return interrupted, nil
}

func (s *Store) migrate(ctx context.Context) error {
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return fmt.Errorf("read migrations: %w", err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		versionText, _, ok := strings.Cut(entry.Name(), "_")
		if !ok {
			return fmt.Errorf("invalid migration name %q", entry.Name())
		}
		version, err := strconv.Atoi(versionText)
		if err != nil {
			return fmt.Errorf("parse migration version %q: %w", entry.Name(), err)
		}

		var applied int
		err = s.db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'",
		).Scan(&applied)
		if err != nil {
			return fmt.Errorf("check migration table: %w", err)
		}
		if applied > 0 {
			err = s.db.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM schema_migrations WHERE version = ?", version,
			).Scan(&applied)
			if err != nil {
				return fmt.Errorf("check migration %d: %w", version, err)
			}
			if applied > 0 {
				continue
			}
		}

		content, err := migrationsFS.ReadFile("migrations/" + entry.Name())
		if err != nil {
			return fmt.Errorf("read migration %q: %w", entry.Name(), err)
		}

		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration %d: %w", version, err)
		}
		if _, err := tx.ExecContext(ctx, string(content)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply migration %d: %w", version, err)
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?)",
			version, formatTime(time.Now().UTC()),
		); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration %d: %w", version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %d: %w", version, err)
		}
	}
	return nil
}

func (s *Store) CreateSession(ctx context.Context, session protocol.AgentSession) error {
	triggerSource := session.TriggerSource
	if triggerSource == "" {
		triggerSource = protocol.TriggerSourceManual
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO sessions(
			id, agent, workspace, workspace_kind, agent_thread_id, status, trigger_source,
			github_monitor_event, github_rule_id, github_item_kind, github_item_number,
			created_at, closed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		session.ID,
		session.Agent,
		session.Workspace,
		workspaceKind(session.WorkspaceKind),
		nullableString(session.AgentThreadID),
		session.Status,
		triggerSource,
		session.GitHubMonitorEvent,
		session.GitHubRuleID,
		(*string)(session.GitHubItemKind),
		session.GitHubItemNumber,
		formatTime(session.CreatedAt),
		nullableTime(session.ClosedAt),
	)
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	return nil
}

func (s *Store) GetSession(ctx context.Context, id string) (protocol.AgentSession, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, agent, workspace, workspace_kind, agent_thread_id, status, trigger_source,
			github_monitor_event, github_rule_id, github_item_kind, github_item_number,
			created_at, closed_at,
			(SELECT status FROM runs WHERE runs.session_id = sessions.id
				AND status IN ('queued', 'starting', 'running', 'waiting_for_approval')
				ORDER BY julianday(runs.created_at) DESC, runs.id DESC LIMIT 1) AS active_run_status
		FROM sessions WHERE id = ?`, id)
	var activeRunStatus sql.NullString
	return scanSessionRow(row, nil, &activeRunStatus)
}

func (s *Store) ListSessions(ctx context.Context, limit int, before *protocol.SessionCursor, status protocol.SessionStatus, workspace string) ([]protocol.AgentSession, error) {
	if limit <= 0 || limit > 501 {
		limit = 100
	}
	query := `
		SELECT id, agent, workspace, workspace_kind, agent_thread_id, status, trigger_source,
			github_monitor_event, github_rule_id, github_item_kind, github_item_number,
			created_at, closed_at,
			(SELECT prompt FROM runs WHERE runs.session_id = sessions.id
				ORDER BY julianday(runs.created_at) ASC, runs.id ASC LIMIT 1) AS first_prompt,
			(SELECT status FROM runs WHERE runs.session_id = sessions.id
				AND status IN ('queued', 'starting', 'running', 'waiting_for_approval')
				ORDER BY julianday(runs.created_at) DESC, runs.id DESC LIMIT 1) AS active_run_status
		FROM sessions`
	conditions := []string{}
	args := []any{}
	if status != "" {
		conditions = append(conditions, "status = ?")
		args = append(args, status)
	}
	if workspace != "" {
		conditions = append(conditions, "workspace = ? AND workspace_kind = 'git_repository'")
		args = append(args, workspace)
	}
	if before != nil {
		conditions = append(conditions, `(julianday(created_at) < julianday(?)
			OR (julianday(created_at) = julianday(?) AND id < ?))`)
		formatted := formatTime(before.CreatedAt)
		args = append(args, formatted, formatted, before.ID)
	}
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	query += ` ORDER BY julianday(created_at) DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()

	var sessions []protocol.AgentSession
	for rows.Next() {
		var firstPrompt, activeRunStatus sql.NullString
		session, err := scanSessionRow(rows, &firstPrompt, &activeRunStatus)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, session)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	return sessions, nil
}

func (s *Store) ListSessionRepositories(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT workspace FROM sessions
		WHERE workspace_kind = 'git_repository'
		ORDER BY workspace`)
	if err != nil {
		return nil, fmt.Errorf("list session repositories: %w", err)
	}
	defer rows.Close()
	workspaces := []string{}
	for rows.Next() {
		var workspace string
		if err := rows.Scan(&workspace); err != nil {
			return nil, err
		}
		workspaces = append(workspaces, workspace)
	}
	return workspaces, rows.Err()
}

func (s *Store) UpdateSessionThreadID(ctx context.Context, id, threadID string) error {
	result, err := s.db.ExecContext(ctx,
		"UPDATE sessions SET agent_thread_id = ? WHERE id = ?", threadID, id,
	)
	return updateResult("update session thread", result, err)
}

func (s *Store) CloseSession(ctx context.Context, id string, closedAt time.Time) error {
	result, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET status = ?, closed_at = COALESCE(closed_at, ?)
		 WHERE id = ? AND NOT EXISTS (
		   SELECT 1 FROM runs WHERE session_id = ? AND status IN ('queued', 'starting', 'running', 'waiting_for_approval')
		 )`,
		protocol.SessionClosed, formatTime(closedAt), id, id,
	)
	if err != nil {
		return fmt.Errorf("close session: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		var exists, active int
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id = ?", id).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return storage.ErrNotFound
		}
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM runs WHERE session_id = ? AND status IN ('queued','starting','running','waiting_for_approval')`, id).Scan(&active); err != nil {
			return err
		}
		if active > 0 {
			return storage.ErrRunActive
		}
	}
	return nil
}

func (s *Store) ReopenSession(ctx context.Context, id string) error {
	result, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET status = ?, closed_at = NULL
		 WHERE id = ? AND status = ?`,
		protocol.SessionActive, id, protocol.SessionClosed,
	)
	if err != nil {
		return fmt.Errorf("reopen session: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		var exists int
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id = ?", id).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return storage.ErrNotFound
		}
		return fmt.Errorf("session is not closed or does not exist")
	}
	return nil
}

func (s *Store) CreateRun(ctx context.Context, run protocol.AgentRun) error {
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO runs(
			id, session_id, status, prompt, started_at, finished_at, exit_code, auto_retry_of_run_id, created_at
		)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?
		FROM sessions
		WHERE id = ? AND status = ?`,
		run.ID,
		run.SessionID,
		run.Status,
		run.Prompt,
		nullableTime(run.StartedAt),
		nullableTime(run.FinishedAt),
		nullableInt(run.ExitCode),
		nullableString(run.AutoRetryOfRunID),
		formatTime(time.Now().UTC()),
		run.SessionID,
		protocol.SessionActive,
	)
	if err != nil {
		return fmt.Errorf("create run: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("create run rows affected: %w", err)
	}
	if affected == 0 {
		var exists int
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id = ?", run.SessionID).Scan(&exists); err != nil {
			return fmt.Errorf("check run session: %w", err)
		}
		if exists == 0 {
			return storage.ErrNotFound
		}
		return storage.ErrSessionClosed
	}
	return nil
}

func (s *Store) GetRun(ctx context.Context, id string) (protocol.AgentRun, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, session_id, status, prompt, started_at, finished_at, exit_code,
			auto_retry_of_run_id, usage_limit_retry_pending_at
		FROM runs WHERE id = ?`, id)
	return scanRun(row)
}

func (s *Store) UpdateRun(ctx context.Context, run protocol.AgentRun) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE runs
		SET status = ?, started_at = ?, finished_at = ?, exit_code = ?, usage_limit_retry_pending_at = ?
		WHERE id = ?`,
		run.Status,
		nullableTime(run.StartedAt),
		nullableTime(run.FinishedAt),
		nullableInt(run.ExitCode),
		nullableTime(run.UsageLimitRetryPendingAt),
		run.ID,
	)
	return updateResult("update run", result, err)
}

// ListRunsPendingUsageLimitRetry returns Runs that stopped after their
// output indicated a provider usage/session limit and are still awaiting
// the one automatic retry ADR-008 allows.
func (s *Store) ListRunsPendingUsageLimitRetry(ctx context.Context) ([]protocol.AgentRun, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, session_id, status, prompt, started_at, finished_at, exit_code,
			auto_retry_of_run_id, usage_limit_retry_pending_at
		FROM runs WHERE usage_limit_retry_pending_at IS NOT NULL
		ORDER BY julianday(usage_limit_retry_pending_at) ASC`)
	if err != nil {
		return nil, fmt.Errorf("list runs pending usage limit retry: %w", err)
	}
	defer rows.Close()

	var runs []protocol.AgentRun
	for rows.Next() {
		run, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list runs pending usage limit retry: %w", err)
	}
	return runs, nil
}

type scanner interface {
	Scan(dest ...any) error
}

// execer abstracts over *sql.DB and *sql.Tx so a write helper can run
// either standalone or as part of a caller-managed transaction (see
// ApplyItemObservation, which needs the latter for atomicity).
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// scanSession scans a session row that has no derived run columns.
func scanSession(row scanner) (protocol.AgentSession, error) {
	return scanSessionRow(row, nil, nil)
}

// scanSessionRow scans a session row, optionally including a trailing
// first_prompt and active_run_status columns when their destinations are non-nil
// (used by ListSessions).
func scanSessionRow(row scanner, firstPrompt, activeRunStatus *sql.NullString) (protocol.AgentSession, error) {
	var session protocol.AgentSession
	var threadID, closedAt, triggerSource, itemKind sql.NullString
	var createdAt string
	dest := []any{
		&session.ID,
		&session.Agent,
		&session.Workspace,
		&session.WorkspaceKind,
		&threadID,
		&session.Status,
		&triggerSource,
		&session.GitHubMonitorEvent,
		&session.GitHubRuleID,
		&itemKind,
		&session.GitHubItemNumber,
		&createdAt,
		&closedAt,
	}
	if firstPrompt != nil {
		dest = append(dest, firstPrompt)
	}
	if activeRunStatus != nil {
		dest = append(dest, activeRunStatus)
	}
	if err := row.Scan(dest...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return protocol.AgentSession{}, storage.ErrNotFound
		}
		return protocol.AgentSession{}, fmt.Errorf("scan session: %w", err)
	}
	if firstPrompt != nil && firstPrompt.Valid {
		session.FirstPrompt = &firstPrompt.String
	}
	if activeRunStatus != nil && activeRunStatus.Valid {
		status := protocol.RunStatus(activeRunStatus.String)
		session.ActiveRunStatus = &status
	}
	if triggerSource.Valid {
		session.TriggerSource = protocol.TriggerSource(triggerSource.String)
	} else {
		session.TriggerSource = protocol.TriggerSourceManual
	}
	if itemKind.Valid {
		session.GitHubItemKind = (*protocol.GitHubItemKind)(&itemKind.String)
	}
	parsedCreatedAt, err := parseTime(createdAt)
	if err != nil {
		return protocol.AgentSession{}, fmt.Errorf("scan session created_at: %w", err)
	}
	session.CreatedAt = parsedCreatedAt
	if threadID.Valid {
		session.AgentThreadID = &threadID.String
	}
	if closedAt.Valid {
		parsed, err := parseTime(closedAt.String)
		if err != nil {
			return protocol.AgentSession{}, fmt.Errorf("scan session closed_at: %w", err)
		}
		session.ClosedAt = &parsed
	}
	return session, nil
}

func workspaceKind(kind protocol.WorkspaceKind) protocol.WorkspaceKind {
	if kind == "" {
		return protocol.WorkspaceGitRepository
	}
	return kind
}

func scanRun(row scanner) (protocol.AgentRun, error) {
	var run protocol.AgentRun
	var startedAt, finishedAt, autoRetryOfRunID, usageLimitRetryPendingAt sql.NullString
	var exitCode sql.NullInt64
	if err := row.Scan(
		&run.ID,
		&run.SessionID,
		&run.Status,
		&run.Prompt,
		&startedAt,
		&finishedAt,
		&exitCode,
		&autoRetryOfRunID,
		&usageLimitRetryPendingAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return protocol.AgentRun{}, storage.ErrNotFound
		}
		return protocol.AgentRun{}, fmt.Errorf("scan run: %w", err)
	}
	var err error
	if run.StartedAt, err = parseNullableTime(startedAt); err != nil {
		return protocol.AgentRun{}, fmt.Errorf("scan run started_at: %w", err)
	}
	if run.FinishedAt, err = parseNullableTime(finishedAt); err != nil {
		return protocol.AgentRun{}, fmt.Errorf("scan run finished_at: %w", err)
	}
	if exitCode.Valid {
		value := int(exitCode.Int64)
		run.ExitCode = &value
	}
	if autoRetryOfRunID.Valid {
		run.AutoRetryOfRunID = &autoRetryOfRunID.String
	}
	if run.UsageLimitRetryPendingAt, err = parseNullableTime(usageLimitRetryPendingAt); err != nil {
		return protocol.AgentRun{}, fmt.Errorf("scan run usage_limit_retry_pending_at: %w", err)
	}
	return run, nil
}

func updateResult(operation string, result sql.Result, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", operation, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: rows affected: %w", operation, err)
	}
	if affected == 0 {
		return storage.ErrNotFound
	}
	return nil
}

func formatTime(value time.Time) string {
	return value.UTC().Format(time.RFC3339Nano)
}

func parseTime(value string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, value)
}

func parseNullableTime(value sql.NullString) (*time.Time, error) {
	if !value.Valid {
		return nil, nil
	}
	parsed, err := parseTime(value.String)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func nullableString(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullableTime(value *time.Time) any {
	if value == nil {
		return nil
	}
	return formatTime(*value)
}

func nullableInt(value *int) any {
	if value == nil {
		return nil
	}
	return *value
}
