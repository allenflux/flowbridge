package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var ErrBatchResultTooLarge = errors.New("batch result payload is too large")

const maxBatchResultPayloadBytes = 32 << 20

const storeMaxOpenConnections = 4

type Store struct {
	db           *sql.DB
	callbackWake chan struct{}
}

func OpenStore(path string) (*Store, error) {
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	store := &Store{db: db, callbackWake: make(chan struct{}, 1)}
	if err := store.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	if !isInMemorySQLite(path) {
		db.SetMaxOpenConns(storeMaxOpenConnections)
		db.SetMaxIdleConns(storeMaxOpenConnections)
	}
	return store, nil
}

func isInMemorySQLite(path string) bool {
	trimmed := strings.TrimSpace(path)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, ":memory:") || strings.HasPrefix(lower, "file::memory:") {
		return true
	}
	queryIndex := strings.IndexByte(trimmed, '?')
	if queryIndex < 0 {
		return false
	}
	values, err := url.ParseQuery(trimmed[queryIndex+1:])
	return err == nil && strings.EqualFold(values.Get("mode"), "memory")
}

func sqliteDSN(path string) string {
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	return path + separator + "_pragma=busy_timeout%285000%29&_pragma=foreign_keys%281%29"
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

func (s *Store) migrate(ctx context.Context) error {
	statements := []string{
		`PRAGMA journal_mode = WAL`,
		`PRAGMA busy_timeout = 5000`,
		`CREATE TABLE IF NOT EXISTS workflow_tasks (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			task_id TEXT NOT NULL UNIQUE,
			workflow_type TEXT NOT NULL,
			status INTEGER NOT NULL,
			current_step TEXT NOT NULL DEFAULT '',
			request_payload TEXT NOT NULL DEFAULT '{}',
			final_result TEXT,
			error_message TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL,
			finished_at DATETIME,
			deadline_anchor DATETIME
		)`,
		`CREATE INDEX IF NOT EXISTS idx_workflow_tasks_status_updated ON workflow_tasks(status, updated_at)`,
		`CREATE INDEX IF NOT EXISTS idx_workflow_tasks_runnable_id ON workflow_tasks(id) WHERE status IN (0, 1)`,
		`CREATE TABLE IF NOT EXISTS workflow_steps (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			workflow_task_id INTEGER NOT NULL,
			step_index INTEGER NOT NULL,
			step_name TEXT NOT NULL,
			status INTEGER NOT NULL,
			backend_task_id TEXT NOT NULL DEFAULT '',
			request_payload TEXT,
			response_payload TEXT,
			response_headers TEXT,
			result_payload TEXT,
			error_message TEXT NOT NULL DEFAULT '',
			started_at DATETIME,
			finished_at DATETIME,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL,
			UNIQUE(workflow_task_id, step_index),
			FOREIGN KEY(workflow_task_id) REFERENCES workflow_tasks(id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_workflow_steps_backend_task ON workflow_steps(backend_task_id)`,
		`CREATE TABLE IF NOT EXISTS workflow_callbacks (
			workflow_task_id INTEGER PRIMARY KEY REFERENCES workflow_tasks(id) ON DELETE CASCADE,
			notify_url TEXT NOT NULL,
			next_attempt_at INTEGER,
			attempts INTEGER NOT NULL DEFAULT 0,
			delivered_at INTEGER,
			last_error TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_workflow_callbacks_due ON workflow_callbacks(next_attempt_at, workflow_task_id)
			WHERE next_attempt_at IS NOT NULL`,
		`CREATE TRIGGER IF NOT EXISTS enqueue_workflow_callback
		AFTER UPDATE OF status ON workflow_tasks
		WHEN OLD.status IN (0, 1) AND NEW.status IN (-1, 2)
		BEGIN
			INSERT INTO workflow_callbacks (workflow_task_id, notify_url, next_attempt_at)
			SELECT NEW.id, notify_url, CAST(unixepoch('subsec') * 1000 AS INTEGER)
			FROM (SELECT CASE WHEN json_valid(NEW.request_payload)
				THEN NEW.request_payload ->> '$.notify_url' END AS notify_url)
			WHERE typeof(notify_url) = 'text' AND trim(notify_url, char(9, 10, 11, 12, 13, 32)) <> '';
		END`,
	}
	for _, statement := range statements {
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	for _, column := range []struct{ table, name, migration string }{
		{"workflow_tasks", "deadline_anchor", `ALTER TABLE workflow_tasks ADD COLUMN deadline_anchor DATETIME`},
		{"workflow_steps", "response_headers", `ALTER TABLE workflow_steps ADD COLUMN response_headers TEXT`},
	} {
		var exists bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name = ?)`,
			column.table, column.name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := s.db.ExecContext(ctx, column.migration); err != nil {
				return err
			}
		}
	}
	// Existing runnable tasks receive a fresh, persisted timeout window on the
	// first upgraded start instead of being failed retroactively by their age.
	if _, err := s.db.ExecContext(ctx, `UPDATE workflow_tasks SET deadline_anchor = ?
		WHERE deadline_anchor IS NULL AND status IN (?, ?)`,
		time.Now().UTC(), StatusPending, StatusRunning); err != nil {
		return err
	}
	return nil
}

func (s *Store) CreateAnimeVideoTask(ctx context.Context, taskID string, req AnimeVideoRequest, raw json.RawMessage) (*WorkflowTask, error) {
	return s.CreateAnimeVideoTaskForWorkflow(ctx, taskID, workflowTypeForScene(req.SceneName), req, raw)
}

func (s *Store) CreateAnimeVideoTaskForWorkflow(ctx context.Context, taskID string, workflowType string, req AnimeVideoRequest, raw json.RawMessage) (*WorkflowTask, error) {
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `INSERT INTO workflow_tasks
		(task_id, workflow_type, status, current_step, request_payload, created_at, updated_at, deadline_anchor)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		taskID, workflowType, StatusPending, StepAnimeImage, string(raw), now, now, now)
	if err != nil {
		return nil, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return nil, err
	}
	steps := []struct {
		index int
		name  string
	}{
		{1, StepAnimeImage},
		{2, StepAnimeVideo},
	}
	for _, step := range steps {
		if _, err := tx.ExecContext(ctx, `INSERT INTO workflow_steps
			(workflow_task_id, step_index, step_name, status, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)`,
			id, step.index, step.name, StatusPending, now, now); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &WorkflowTask{
		ID: id, TaskID: taskID, WorkflowType: workflowType, Status: StatusPending,
		CurrentStep: StepAnimeImage, RequestPayload: raw, CreatedAt: now, UpdatedAt: now, DeadlineAnchor: now,
	}, nil
}

func (s *Store) GetTaskDetail(ctx context.Context, taskID string) (*TaskDetail, error) {
	task, err := s.getTaskByQuery(ctx, `SELECT id, task_id, workflow_type, status, current_step, request_payload,
		COALESCE(final_result, ''), error_message, created_at, updated_at, finished_at, deadline_anchor
		FROM workflow_tasks WHERE task_id = ?`, taskID)
	if err != nil {
		return nil, err
	}
	steps, err := s.ListSteps(ctx, task.ID)
	if err != nil {
		return nil, err
	}
	return &TaskDetail{WorkflowTask: *task, Steps: steps}, nil
}

func (s *Store) GetTaskByID(ctx context.Context, id int64) (*WorkflowTask, error) {
	return s.getTaskByQuery(ctx, `SELECT id, task_id, workflow_type, status, current_step, request_payload,
		COALESCE(final_result, ''), error_message, created_at, updated_at, finished_at, deadline_anchor
		FROM workflow_tasks WHERE id = ?`, id)
}

func (s *Store) GetPublicTask(ctx context.Context, taskID string) (*WorkflowTask, error) {
	return s.getPublicTaskByQuery(ctx, `SELECT id, task_id, workflow_type, status, current_step,
		COALESCE(final_result, ''), error_message, created_at, updated_at, finished_at
		FROM workflow_tasks WHERE task_id = ?`, taskID)
}

func (s *Store) GetTaskBackendIDs(ctx context.Context, taskID string) (*TaskBackendIDs, error) {
	rows, err := s.db.QueryContext(ctx, `WITH responses AS (
		SELECT task.task_id, task.workflow_type, step.step_index, step.step_name,
			CASE WHEN step.backend_task_id <> '' AND json_valid(step.response_payload)
				THEN step.response_payload END AS accepted,
			CASE WHEN step.backend_task_id <> '' AND step.status IN (?, ?) AND json_valid(step.result_payload)
				THEN step.result_payload END AS result
		FROM workflow_tasks AS task
		LEFT JOIN workflow_steps AS step ON step.workflow_task_id = task.id
		WHERE task.task_id = ?
	)
	SELECT task_id, workflow_type, step_name, accepted -> '$.task_id', accepted -> '$.uuid',
		result -> '$.task_id', result -> '$.uuid'
	FROM responses ORDER BY step_index`, StatusSuccess, StatusFailed, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	response := TaskBackendIDs{Steps: []StepBackendIDs{}}
	for rows.Next() {
		var stepName sql.NullString
		var acceptedTaskID, acceptedUUID, resultTaskID, resultUUID []byte
		if err := rows.Scan(&response.TaskID, &response.WorkflowType, &stepName, &acceptedTaskID, &acceptedUUID, &resultTaskID, &resultUUID); err != nil {
			return nil, err
		}
		if stepName.Valid {
			response.Steps = append(response.Steps, StepBackendIDs{
				StepName: stepName.String,
				TaskID:   firstBackendIdentifier(acceptedTaskID, resultTaskID),
				UUID:     firstBackendIdentifier(acceptedUUID, resultUUID),
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if response.TaskID == "" {
		return nil, sql.ErrNoRows
	}
	return &response, nil
}

func firstBackendIdentifier(values ...[]byte) *string {
	for _, value := range values {
		var id string
		if len(value) > 0 && json.Unmarshal(value, &id) == nil && strings.TrimSpace(id) != "" {
			return &id
		}
	}
	return nil
}

func (s *Store) GetTasksByTaskIDs(ctx context.Context, taskIDs []string) ([]WorkflowTask, error) {
	return s.getTasksByTaskIDs(ctx, taskIDs, maxBatchResultPayloadBytes)
}

func (s *Store) getTasksByTaskIDs(ctx context.Context, taskIDs []string, maxResultBytes int) ([]WorkflowTask, error) {
	if len(taskIDs) == 0 {
		return []WorkflowTask{}, nil
	}

	const queryChunkSize = 500
	found := make(map[string]WorkflowTask, len(taskIDs))
	totalResultBytes := 0
	for start := 0; start < len(taskIDs); start += queryChunkSize {
		end := start + queryChunkSize
		if end > len(taskIDs) {
			end = len(taskIDs)
		}
		chunk := taskIDs[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for index, taskID := range chunk {
			placeholders[index] = "?"
			args[index] = taskID
		}
		query := `SELECT id, task_id, workflow_type, status, current_step,
				COALESCE(final_result, ''), error_message, created_at, updated_at, finished_at
				FROM workflow_tasks WHERE task_id IN (` + strings.Join(placeholders, ",") + `)`
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var task WorkflowTask
			var finalResult string
			var finishedAt sql.NullTime
			if err := rows.Scan(
				&task.ID, &task.TaskID, &task.WorkflowType, &task.Status, &task.CurrentStep,
				&finalResult, &task.ErrorMessage, &task.CreatedAt, &task.UpdatedAt, &finishedAt,
			); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if finalResult != "" {
				if _, exists := found[task.TaskID]; !exists {
					totalResultBytes += len(finalResult)
					if totalResultBytes > maxResultBytes {
						_ = rows.Close()
						return nil, fmt.Errorf("%w: maximum is %d bytes", ErrBatchResultTooLarge, maxResultBytes)
					}
				}
				task.FinalResult = json.RawMessage(finalResult)
			}
			if finishedAt.Valid {
				task.FinishedAt = &finishedAt.Time
			}
			found[task.TaskID] = task
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}

	tasks := make([]WorkflowTask, 0, len(found))
	for _, taskID := range taskIDs {
		if task, exists := found[taskID]; exists {
			tasks = append(tasks, task)
		}
	}
	return tasks, nil
}

func (s *Store) getPublicTaskByQuery(ctx context.Context, query string, arg any) (*WorkflowTask, error) {
	var task WorkflowTask
	var finalResult string
	var finishedAt sql.NullTime
	err := s.db.QueryRowContext(ctx, query, arg).Scan(
		&task.ID, &task.TaskID, &task.WorkflowType, &task.Status, &task.CurrentStep,
		&finalResult, &task.ErrorMessage, &task.CreatedAt, &task.UpdatedAt, &finishedAt,
	)
	if err != nil {
		return nil, err
	}
	if finalResult != "" {
		task.FinalResult = json.RawMessage(finalResult)
	}
	if finishedAt.Valid {
		task.FinishedAt = &finishedAt.Time
	}
	return &task, nil
}

func (s *Store) getTaskByQuery(ctx context.Context, query string, arg any) (*WorkflowTask, error) {
	var task WorkflowTask
	var requestPayload string
	var finalResult string
	var finishedAt, deadlineAnchor sql.NullTime
	err := s.db.QueryRowContext(ctx, query, arg).Scan(
		&task.ID, &task.TaskID, &task.WorkflowType, &task.Status, &task.CurrentStep,
		&requestPayload, &finalResult, &task.ErrorMessage, &task.CreatedAt, &task.UpdatedAt, &finishedAt, &deadlineAnchor,
	)
	if err != nil {
		return nil, err
	}
	task.RequestPayload = json.RawMessage(requestPayload)
	if finalResult != "" {
		task.FinalResult = json.RawMessage(finalResult)
	}
	if finishedAt.Valid {
		task.FinishedAt = &finishedAt.Time
	}
	if deadlineAnchor.Valid {
		task.DeadlineAnchor = deadlineAnchor.Time
	}
	return &task, nil
}

func (s *Store) ListSteps(ctx context.Context, taskID int64) ([]WorkflowStepRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, workflow_task_id, step_index, step_name, status,
		backend_task_id, COALESCE(request_payload, ''), COALESCE(response_payload, ''), COALESCE(result_payload, ''),
		error_message, started_at, finished_at, created_at, updated_at
		FROM workflow_steps WHERE workflow_task_id = ? ORDER BY step_index`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var steps []WorkflowStepRecord
	for rows.Next() {
		var step WorkflowStepRecord
		var requestPayload, responsePayload, resultPayload string
		var startedAt, finishedAt sql.NullTime
		if err := rows.Scan(&step.ID, &step.WorkflowTaskID, &step.StepIndex, &step.StepName, &step.Status,
			&step.BackendTaskID, &requestPayload, &responsePayload, &resultPayload, &step.ErrorMessage,
			&startedAt, &finishedAt, &step.CreatedAt, &step.UpdatedAt); err != nil {
			return nil, err
		}
		if requestPayload != "" {
			step.RequestPayload = json.RawMessage(requestPayload)
		}
		if responsePayload != "" {
			step.ResponsePayload = json.RawMessage(responsePayload)
		}
		if resultPayload != "" {
			step.ResultPayload = json.RawMessage(resultPayload)
		}
		if startedAt.Valid {
			step.StartedAt = &startedAt.Time
		}
		if finishedAt.Valid {
			step.FinishedAt = &finishedAt.Time
		}
		steps = append(steps, step)
	}
	return steps, rows.Err()
}

func (s *Store) CountTasks(ctx context.Context) (int, error) {
	var total int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workflow_tasks`).Scan(&total)
	return total, err
}

func (s *Store) CountTasksMatching(ctx context.Context, search string) (int, error) {
	search = strings.TrimSpace(search)
	if search == "" {
		return s.CountTasks(ctx)
	}
	var total int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*)
		FROM workflow_tasks AS task
		WHERE instr(task.task_id, ?) > 0
			OR EXISTS (
				SELECT 1 FROM workflow_steps AS step
				WHERE step.workflow_task_id = task.id
					AND (
						instr(step.backend_task_id, ?) > 0
						OR (
							json_valid(step.response_payload)
							AND instr(COALESCE(CAST(json_extract(step.response_payload, '$.uuid') AS TEXT), ''), ?) > 0
						)
					)
			)`, search, search, search).Scan(&total)
	return total, err
}

func (s *Store) FindWorkflowTaskIDByBackendReference(ctx context.Context, reference string) (string, error) {
	reference = strings.TrimSpace(reference)
	var taskID string
	err := s.db.QueryRowContext(ctx, `SELECT task.task_id
		FROM workflow_steps AS step
		JOIN workflow_tasks AS task ON task.id = step.workflow_task_id
		WHERE step.backend_task_id = ?
		ORDER BY task.id DESC
		LIMIT 1`, reference).Scan(&taskID)
	if err == nil || !errors.Is(err, sql.ErrNoRows) {
		return taskID, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT task.task_id
		FROM workflow_steps AS step
		JOIN workflow_tasks AS task ON task.id = step.workflow_task_id
		WHERE json_valid(step.response_payload)
			AND COALESCE(CAST(json_extract(step.response_payload, '$.uuid') AS TEXT), '') = ?
		ORDER BY task.id DESC
		LIMIT 1`, reference).Scan(&taskID)
	return taskID, err
}

func (s *Store) CountRunnableTasks(ctx context.Context) (int, error) {
	var total int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workflow_tasks WHERE status IN (0, 1)`).Scan(&total)
	return total, err
}

func (s *Store) ListTasks(ctx context.Context, limit int, offset int) ([]WorkflowTask, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	return s.listTasksByQuery(ctx, `SELECT id, task_id, workflow_type, status, current_step,
		error_message, created_at, updated_at, finished_at
		FROM workflow_tasks ORDER BY id DESC LIMIT ? OFFSET ?`, limit, offset)
}

func (s *Store) ListTasksMatching(ctx context.Context, search string, limit int, offset int) ([]WorkflowTask, error) {
	search = strings.TrimSpace(search)
	if search == "" {
		return s.ListTasks(ctx, limit, offset)
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	return s.listTasksByQuery(ctx, `SELECT task.id, task.task_id, task.workflow_type, task.status, task.current_step,
		task.error_message, task.created_at, task.updated_at, task.finished_at
		FROM workflow_tasks AS task
		WHERE instr(task.task_id, ?) > 0
			OR EXISTS (
				SELECT 1 FROM workflow_steps AS step
				WHERE step.workflow_task_id = task.id
					AND (
						instr(step.backend_task_id, ?) > 0
						OR (
							json_valid(step.response_payload)
							AND instr(COALESCE(CAST(json_extract(step.response_payload, '$.uuid') AS TEXT), ''), ?) > 0
						)
					)
			)
		ORDER BY task.id DESC LIMIT ? OFFSET ?`, search, search, search, limit, offset)
}

func (s *Store) listTasksByQuery(ctx context.Context, query string, args ...any) ([]WorkflowTask, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tasks []WorkflowTask
	for rows.Next() {
		var task WorkflowTask
		var finishedAt sql.NullTime
		if err := rows.Scan(&task.ID, &task.TaskID, &task.WorkflowType, &task.Status, &task.CurrentStep,
			&task.ErrorMessage, &task.CreatedAt, &task.UpdatedAt, &finishedAt); err != nil {
			return nil, err
		}
		if finishedAt.Valid {
			task.FinishedAt = &finishedAt.Time
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

func (s *Store) ListRunnableTaskIDs(ctx context.Context, limit int) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM workflow_tasks INDEXED BY idx_workflow_tasks_runnable_id
		WHERE status IN (0, 1) ORDER BY id ASC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) MarkTaskRunning(ctx context.Context, taskID int64, currentStep string) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `UPDATE workflow_tasks SET status = ?, current_step = ?, updated_at = ?
		WHERE id = ? AND status IN (?, ?)`,
		StatusRunning, currentStep, now, taskID, StatusPending, StatusRunning)
	return err
}

func (s *Store) MarkTaskSuccess(ctx context.Context, taskID int64, result json.RawMessage) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `UPDATE workflow_tasks
		SET status = ?, final_result = ?, error_message = '', updated_at = ?, finished_at = ?
		WHERE id = ? AND status IN (?, ?)`,
		StatusSuccess, string(result), now, now, taskID, StatusPending, StatusRunning)
	if err == nil {
		s.wakeCallbacks()
	}
	return err
}

func (s *Store) MarkTaskFailed(ctx context.Context, taskID int64, message string) error {
	return s.markTaskFailed(ctx, taskID, 0, message, nil)
}

func (s *Store) MarkTaskAndStepFailed(ctx context.Context, taskID int64, stepIndex int, message string, result json.RawMessage) error {
	return s.markTaskFailed(ctx, taskID, stepIndex, message, result)
}

func (s *Store) markTaskFailed(ctx context.Context, taskID int64, stepIndex int, message string, result json.RawMessage) error {
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	message = truncateMessage(message, 4000)
	if stepIndex > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE workflow_steps
			SET status = ?, result_payload = ?, error_message = ?, updated_at = ?, finished_at = ?
			WHERE workflow_task_id = ? AND step_index = ? AND status = ?
			AND EXISTS (SELECT 1 FROM workflow_tasks WHERE id = ? AND status IN (?, ?))`,
			StatusFailed, string(result), message, now, now, taskID, stepIndex, StatusRunning,
			taskID, StatusPending, StatusRunning); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE workflow_steps
		SET status = ?, error_message = ?, updated_at = ?, finished_at = ?
		WHERE workflow_task_id = ? AND status = ?
		AND EXISTS (SELECT 1 FROM workflow_tasks WHERE id = ? AND status IN (?, ?))`,
		StatusFailed, message, now, now, taskID, StatusRunning,
		taskID, StatusPending, StatusRunning); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE workflow_tasks
		SET status = ?, error_message = ?, updated_at = ?, finished_at = ?
		WHERE id = ? AND status IN (?, ?)`,
		StatusFailed, message, now, now, taskID, StatusPending, StatusRunning); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.wakeCallbacks()
	return nil
}

func (s *Store) UpdateStepStart(ctx context.Context, taskID int64, index int, request json.RawMessage) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `UPDATE workflow_steps
		SET status = ?, request_payload = ?, error_message = '', started_at = COALESCE(started_at, ?), updated_at = ?
		WHERE workflow_task_id = ? AND step_index = ?`,
		StatusRunning, string(request), now, now, taskID, index)
	return err
}

// Only the first step has a downstream consumer. Keep these headers private
// and commit them atomically with the corresponding workflow checkpoint.
func stepResponseHeaders(index int, headers http.Header) any {
	if index != 1 || len(headers) == 0 {
		return nil
	}
	raw, _ := json.Marshal(headers)
	return string(raw)
}

func (s *Store) UpdateStepAccepted(ctx context.Context, taskID int64, index int, backendTaskID string, response json.RawMessage, headers http.Header) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `UPDATE workflow_steps
		SET status = ?, backend_task_id = ?, response_payload = ?, response_headers = ?, updated_at = ?
		WHERE workflow_task_id = ? AND step_index = ?`,
		StatusRunning, backendTaskID, string(response), stepResponseHeaders(index, headers), now, taskID, index)
	return err
}

func (s *Store) UpdateStepPollError(ctx context.Context, taskID int64, index int, message string, result json.RawMessage) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `UPDATE workflow_steps
		SET error_message = ?, result_payload = ?, updated_at = ?
		WHERE workflow_task_id = ? AND step_index = ? AND status = ?`,
		truncateMessage(message, 4000), string(result), now, taskID, index, StatusRunning)
	return err
}

func (s *Store) MarkStepSuccess(ctx context.Context, taskID int64, index int, result json.RawMessage, headers http.Header) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `UPDATE workflow_steps
		SET status = ?, result_payload = ?, response_headers = ?, error_message = '', updated_at = ?, finished_at = ?
		WHERE workflow_task_id = ? AND step_index = ?`,
		StatusSuccess, string(result), stepResponseHeaders(index, headers), now, now, taskID, index)
	return err
}

func (s *Store) MarkStepFailed(ctx context.Context, taskID int64, index int, message string, result json.RawMessage) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `UPDATE workflow_steps
		SET status = ?, result_payload = ?, error_message = ?, updated_at = ?, finished_at = ?
		WHERE workflow_task_id = ? AND step_index = ?`,
		StatusFailed, string(result), truncateMessage(message, 4000), now, now, taskID, index)
	return err
}

func (s *Store) GetStep(ctx context.Context, taskID int64, index int) (*WorkflowStepRecord, error) {
	var step WorkflowStepRecord
	var requestPayload, responsePayload, resultPayload, responseHeaders string
	var startedAt, finishedAt sql.NullTime
	err := s.db.QueryRowContext(ctx, `SELECT id, workflow_task_id, step_index, step_name, status,
		backend_task_id, COALESCE(request_payload, ''), COALESCE(response_payload, ''), COALESCE(result_payload, ''),
		error_message, started_at, finished_at, created_at, updated_at, COALESCE(response_headers, '')
		FROM workflow_steps WHERE workflow_task_id = ? AND step_index = ?`, taskID, index).Scan(
		&step.ID, &step.WorkflowTaskID, &step.StepIndex, &step.StepName, &step.Status,
		&step.BackendTaskID, &requestPayload, &responsePayload, &resultPayload, &step.ErrorMessage,
		&startedAt, &finishedAt, &step.CreatedAt, &step.UpdatedAt, &responseHeaders,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("step %d not found: %w", index, err)
		}
		return nil, err
	}
	if requestPayload != "" {
		step.RequestPayload = json.RawMessage(requestPayload)
	}
	if responsePayload != "" {
		step.ResponsePayload = json.RawMessage(responsePayload)
	}
	if responseHeaders != "" {
		if err := json.Unmarshal([]byte(responseHeaders), &step.responseHeaders); err != nil {
			return nil, fmt.Errorf("decode step %d response headers: %w", index, err)
		}
	}
	if resultPayload != "" {
		step.ResultPayload = json.RawMessage(resultPayload)
	}
	if startedAt.Valid {
		step.StartedAt = &startedAt.Time
	}
	if finishedAt.Valid {
		step.FinishedAt = &finishedAt.Time
	}
	return &step, nil
}

func isNotFound(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}
