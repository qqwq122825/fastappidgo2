package server

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

const verificationQueueDatabaseName = "verification_tasks.sqlite3"

type verificationQueue struct {
	db      *sql.DB
	path    string
	writeMu sync.Mutex
}

type queuedVerificationAccount struct {
	Seq      int
	Email    string
	Password string
}

type queuedVerificationResult struct {
	Seq int
	Row verifierRow
}

type verificationQueueSummary struct {
	Total, Completed, Succeeded, Failed, Canceled, Active int
	VerificationStatus                                    map[string]int
	VerificationDiagnostics                               map[string]int
}

type verificationQueueJob struct {
	ID         string
	Status     string
	Request    Request
	Total      int
	CreatedAt  time.Time
	StartedAt  time.Time
	FinishedAt *time.Time
}

func openVerificationQueue(root string) (*verificationQueue, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	_ = os.Chmod(root, 0700)
	path := filepath.Join(root, verificationQueueDatabaseName)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(8)
	q := &verificationQueue{db: db, path: path}
	if err := q.initialize(); err != nil {
		db.Close()
		return nil, err
	}
	_ = os.Chmod(path, 0600)
	return q, nil
}

func (q *verificationQueue) initialize() error {
	statements := []string{
		`PRAGMA foreign_keys=ON`,
		`PRAGMA journal_mode=WAL`,
		`PRAGMA synchronous=NORMAL`,
		`PRAGMA busy_timeout=15000`,
		`PRAGMA temp_store=MEMORY`,
		`CREATE TABLE IF NOT EXISTS verification_jobs (
			id TEXT PRIMARY KEY,
			status TEXT NOT NULL CHECK(status IN ('importing','queued','running','completed','canceled','failed')),
			request_json BLOB NOT NULL,
			total INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			started_at INTEGER NOT NULL DEFAULT 0,
			finished_at INTEGER NOT NULL DEFAULT 0,
			error TEXT NOT NULL DEFAULT ''
		) WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS verification_tasks (
			job_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			email TEXT NOT NULL,
			password TEXT NOT NULL,
			status TEXT NOT NULL CHECK(status IN ('queued','running','succeeded','failed','canceled')),
			attempts INTEGER NOT NULL DEFAULT 0,
			proxy TEXT NOT NULL DEFAULT '',
			http_status INTEGER NOT NULL DEFAULT 0,
			latency_ms INTEGER NOT NULL DEFAULT 0,
			total_elapsed_ms INTEGER NOT NULL DEFAULT 0,
			error TEXT NOT NULL DEFAULT '',
			error_code TEXT NOT NULL DEFAULT '',
			verification_status TEXT NOT NULL DEFAULT '',
			verification_kind TEXT NOT NULL DEFAULT '',
			verification_stage TEXT NOT NULL DEFAULT '',
			device_id TEXT NOT NULL DEFAULT '',
			device_uses INTEGER NOT NULL DEFAULT 0,
			device_limit INTEGER NOT NULL DEFAULT 0,
			apple_ec INTEGER,
			detail TEXT NOT NULL DEFAULT '',
			attempt_history BLOB,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY(job_id, seq),
			FOREIGN KEY(job_id) REFERENCES verification_jobs(id) ON DELETE CASCADE
		) WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS verification_job_counts (
			job_id TEXT PRIMARY KEY,
			completed INTEGER NOT NULL DEFAULT 0,
			succeeded INTEGER NOT NULL DEFAULT 0,
			failed INTEGER NOT NULL DEFAULT 0,
			canceled INTEGER NOT NULL DEFAULT 0,
			active INTEGER NOT NULL DEFAULT 0,
			FOREIGN KEY(job_id) REFERENCES verification_jobs(id) ON DELETE CASCADE
		) WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS verification_job_verdicts (
			job_id TEXT NOT NULL,
			verdict TEXT NOT NULL,
			count INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY(job_id,verdict),
			FOREIGN KEY(job_id) REFERENCES verification_jobs(id) ON DELETE CASCADE
		) WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS verification_job_diagnostics (
			job_id TEXT NOT NULL,
			code TEXT NOT NULL,
			count INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY(job_id,code),
			FOREIGN KEY(job_id) REFERENCES verification_jobs(id) ON DELETE CASCADE
		) WITHOUT ROWID`,
		`CREATE INDEX IF NOT EXISTS verification_tasks_pick ON verification_tasks(job_id,status,seq)`,
		`CREATE INDEX IF NOT EXISTS verification_tasks_verdict ON verification_tasks(job_id,verification_status,seq)`,
	}
	for _, statement := range statements {
		if _, err := q.db.Exec(statement); err != nil {
			return err
		}
	}
	return nil
}

func (q *verificationQueue) createJob(id string, req Request, status string) error {
	req.Accounts = nil
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	q.writeMu.Lock()
	defer q.writeMu.Unlock()
	tx, err := q.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO verification_jobs(id,status,request_json,total,created_at,started_at) VALUES(?,?,?,?,?,?)`, id, status, data, 0, now, 0); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO verification_job_counts(job_id) VALUES(?)`, id); err != nil {
		return err
	}
	return tx.Commit()
}

func parseVerificationAccount(raw string, index int) (queuedVerificationAccount, error) {
	value := strings.TrimSpace(raw)
	if !utf8.ValidString(value) || len(value) > 4096 || strings.ContainsAny(value, "\r\n\x00") {
		return queuedVerificationAccount{}, fmt.Errorf("第 %d 条账号格式无效", index)
	}
	email, password, ok := strings.Cut(value, "----")
	email, password = strings.TrimSpace(email), strings.TrimSpace(password)
	if !ok || email == "" || password == "" {
		return queuedVerificationAccount{}, fmt.Errorf("第 %d 条账号必须使用 账号----密码 格式", index)
	}
	return queuedVerificationAccount{Seq: index, Email: email, Password: password}, nil
}

func (q *verificationQueue) insertBatch(ctx context.Context, jobID string, batch []queuedVerificationAccount) error {
	if len(batch) == 0 {
		return nil
	}
	q.writeMu.Lock()
	defer q.writeMu.Unlock()
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO verification_tasks(job_id,seq,email,password,status,updated_at) VALUES(?,?,?,?,'queued',?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	now := time.Now().Unix()
	for _, account := range batch {
		if _, err := stmt.ExecContext(ctx, jobID, account.Seq, account.Email, account.Password, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (q *verificationQueue) importAccounts(ctx context.Context, jobID string, values []string) (int, error) {
	batch := make([]queuedVerificationAccount, 0, 2000)
	for i, raw := range values {
		account, err := parseVerificationAccount(raw, i+1)
		if err != nil {
			q.clearTasks(jobID)
			return 0, err
		}
		batch = append(batch, account)
		if len(batch) == cap(batch) {
			if err := q.insertBatch(ctx, jobID, batch); err != nil {
				q.clearTasks(jobID)
				return 0, err
			}
			batch = batch[:0]
		}
	}
	if err := q.insertBatch(ctx, jobID, batch); err != nil {
		q.clearTasks(jobID)
		return 0, err
	}
	return len(values), nil
}

func (q *verificationQueue) importReader(ctx context.Context, jobID string, r io.Reader) (int, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	batch := make([]queuedVerificationAccount, 0, 2000)
	count := 0
	for scanner.Scan() {
		select {
		case <-ctx.Done():
			q.clearTasks(jobID)
			return 0, ctx.Err()
		default:
		}
		if strings.TrimSpace(scanner.Text()) == "" {
			continue
		}
		count++
		account, err := parseVerificationAccount(scanner.Text(), count)
		if err != nil {
			q.clearTasks(jobID)
			return 0, err
		}
		batch = append(batch, account)
		if len(batch) == cap(batch) {
			if err := q.insertBatch(ctx, jobID, batch); err != nil {
				q.clearTasks(jobID)
				return 0, err
			}
			batch = batch[:0]
		}
	}
	if err := scanner.Err(); err != nil {
		q.clearTasks(jobID)
		return 0, err
	}
	if count == 0 {
		return 0, errors.New("账号至少需要 1 条")
	}
	if err := q.insertBatch(ctx, jobID, batch); err != nil {
		q.clearTasks(jobID)
		return 0, err
	}
	return count, nil
}

func (q *verificationQueue) clearTasks(jobID string) {
	q.writeMu.Lock()
	defer q.writeMu.Unlock()
	_, _ = q.db.Exec(`DELETE FROM verification_tasks WHERE job_id=?`, jobID)
	_, _ = q.db.Exec(`UPDATE verification_job_counts SET completed=0,succeeded=0,failed=0,canceled=0,active=0 WHERE job_id=?`, jobID)
	_, _ = q.db.Exec(`DELETE FROM verification_job_verdicts WHERE job_id=?`, jobID)
}

func (q *verificationQueue) deleteJob(jobID string) {
	q.writeMu.Lock()
	defer q.writeMu.Unlock()
	_, _ = q.db.Exec(`DELETE FROM verification_tasks WHERE job_id=?`, jobID)
	_, _ = q.db.Exec(`DELETE FROM verification_job_verdicts WHERE job_id=?`, jobID)
	_, _ = q.db.Exec(`DELETE FROM verification_job_counts WHERE job_id=?`, jobID)
	_, _ = q.db.Exec(`DELETE FROM verification_jobs WHERE id=?`, jobID)
}

func (q *verificationQueue) activateJob(id string, req Request, total int) error {
	req.Accounts = nil
	req.Total = total
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	result, err := q.db.Exec(`UPDATE verification_jobs SET status='running',request_json=?,total=?,started_at=? WHERE id=? AND status IN ('importing','queued')`, data, total, now, id)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return fmt.Errorf("verification job is no longer activatable")
	}
	return nil
}

func (q *verificationQueue) claimBatch(ctx context.Context, jobID string, limit int) ([]queuedVerificationAccount, error) {
	if limit < 1 {
		limit = 1
	}
	q.writeMu.Lock()
	defer q.writeMu.Unlock()
	rows, err := q.db.QueryContext(ctx, `UPDATE verification_tasks SET status='running',updated_at=? WHERE job_id=? AND seq IN (SELECT seq FROM verification_tasks WHERE job_id=? AND status='queued' ORDER BY seq LIMIT ?) RETURNING seq,email,password`, time.Now().Unix(), jobID, jobID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]queuedVerificationAccount, 0, limit)
	for rows.Next() {
		var item queuedVerificationAccount
		if err := rows.Scan(&item.Seq, &item.Email, &item.Password); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(items) > 0 {
		if _, err := q.db.ExecContext(ctx, `UPDATE verification_job_counts SET active=active+? WHERE job_id=?`, len(items), jobID); err != nil {
			return nil, err
		}
	}
	return items, nil
}

func queueTaskStatus(row verifierRow) (status, errorCode, message string) {
	verificationStatus := strings.TrimSpace(row.Status)
	if row.Kind == "canceled" || verificationStatus == "canceled" {
		return "canceled", "canceled", "请求已取消"
	}
	if conclusiveVerification(verificationStatus) {
		return "succeeded", "", ""
	}
	return "failed", "verification_" + safeStatusCode(verificationStatus), "验证未得到明确结论"
}

func (q *verificationQueue) completeBatch(ctx context.Context, jobID string, values []queuedVerificationResult) error {
	if len(values) == 0 {
		return nil
	}
	q.writeMu.Lock()
	defer q.writeMu.Unlock()
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `UPDATE verification_tasks SET password='',status=?,attempts=?,proxy=?,http_status=?,latency_ms=?,total_elapsed_ms=?,error=?,error_code=?,verification_status=?,verification_kind=?,verification_stage=?,device_id=?,device_uses=?,device_limit=?,apple_ec=?,detail=?,attempt_history=?,updated_at=? WHERE job_id=? AND seq=? AND status='running'`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	now := time.Now().Unix()
	completed, succeeded, failed, canceled := 0, 0, 0, 0
	verdicts := make(map[string]int)
	diagnostics := make(map[string]int)
	for _, value := range values {
		status, code, message := queueTaskStatus(value.Row)
		history, err := json.Marshal(value.Row.AttemptHistory)
		if err != nil {
			return err
		}
		var apple any
		if value.Row.EC != nil {
			apple = *value.Row.EC
		}
		verdict := strings.TrimSpace(value.Row.Status)
		result, err := stmt.ExecContext(ctx, status, max(1, value.Row.Attempts), value.Row.Proxy, value.Row.HTTP, int64(value.Row.MS+.5), value.Row.TotalMS, message, code, verdict, value.Row.Kind, value.Row.Stage, value.Row.DeviceID, value.Row.DeviceUses, value.Row.DeviceLimit, apple, value.Row.Detail, history, now, jobID, value.Seq)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 0 {
			continue
		}
		completed++
		switch status {
		case "succeeded":
			succeeded++
		case "failed":
			failed++
		case "canceled":
			canceled++
		}
		if verdict != "" {
			verdicts[verdict]++
		}
		for _, attempt := range value.Row.AttemptHistory {
			if attempt.DiagnosticCode != "" {
				diagnostics[attempt.DiagnosticCode]++
			}
		}
	}
	if completed > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE verification_job_counts SET completed=completed+?,succeeded=succeeded+?,failed=failed+?,canceled=canceled+?,active=MAX(0,active-?) WHERE job_id=?`, completed, succeeded, failed, canceled, completed, jobID); err != nil {
			return err
		}
		for verdict, count := range verdicts {
			if _, err := tx.ExecContext(ctx, `INSERT INTO verification_job_verdicts(job_id,verdict,count) VALUES(?,?,?) ON CONFLICT(job_id,verdict) DO UPDATE SET count=count+excluded.count`, jobID, verdict, count); err != nil {
				return err
			}
		}
		for code, count := range diagnostics {
			if _, err := tx.ExecContext(ctx, `INSERT INTO verification_job_diagnostics(job_id,code,count) VALUES(?,?,?) ON CONFLICT(job_id,code) DO UPDATE SET count=count+excluded.count`, jobID, code, count); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (q *verificationQueue) finalizePending(jobID, terminal string, runErr error) error {
	status, code, message := "failed", "verification_incomplete", "验证未返回最终结果"
	if terminal == "canceled" {
		status, code, message = "canceled", "canceled", "请求已取消"
	} else if runErr != nil {
		message = "纯 Go 验证运行失败"
	}
	now := time.Now().Unix()
	q.writeMu.Lock()
	defer q.writeMu.Unlock()
	tx, err := q.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`UPDATE verification_tasks SET password='',status=?,error_code=?,error=?,updated_at=? WHERE job_id=? AND status IN ('queued','running')`, status, code, message, now, jobID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	failedInc, canceledInc := int64(0), int64(0)
	if status == "canceled" {
		canceledInc = changed
	} else {
		failedInc = changed
	}
	if _, err := tx.Exec(`UPDATE verification_job_counts SET completed=completed+?,failed=failed+?,canceled=canceled+?,active=0 WHERE job_id=?`, changed, failedInc, canceledInc, jobID); err != nil {
		return err
	}
	return tx.Commit()
}

func (q *verificationQueue) finishJob(id, status string, runErr error) error {
	message := ""
	if runErr != nil {
		message = runErr.Error()
	}
	_, err := q.db.Exec(`UPDATE verification_jobs SET status=?,request_json='{}',finished_at=?,error=? WHERE id=?`, status, time.Now().Unix(), message, id)
	return err
}

func (q *verificationQueue) summary(jobID string) (verificationQueueSummary, error) {
	result := verificationQueueSummary{VerificationStatus: make(map[string]int), VerificationDiagnostics: make(map[string]int)}
	if err := q.db.QueryRow(`SELECT j.total,c.completed,c.succeeded,c.failed,c.canceled,c.active FROM verification_jobs j JOIN verification_job_counts c ON c.job_id=j.id WHERE j.id=?`, jobID).Scan(&result.Total, &result.Completed, &result.Succeeded, &result.Failed, &result.Canceled, &result.Active); err != nil {
		return result, err
	}
	rows, err := q.db.Query(`SELECT verdict,count FROM verification_job_verdicts WHERE job_id=?`, jobID)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var verdict string
		var count int
		if err := rows.Scan(&verdict, &count); err != nil {
			return result, err
		}
		result.VerificationStatus[verdict] = count
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	if err := rows.Close(); err != nil {
		return result, err
	}
	diagnosticRows, err := q.db.Query(`SELECT code,count FROM verification_job_diagnostics WHERE job_id=?`, jobID)
	if err != nil {
		return result, err
	}
	defer diagnosticRows.Close()
	for diagnosticRows.Next() {
		var code string
		var count int
		if err := diagnosticRows.Scan(&code, &count); err != nil {
			return result, err
		}
		result.VerificationDiagnostics[code] = count
	}
	return result, diagnosticRows.Err()
}

func queueFilterClause(filter, verdict string) (string, []any) {
	switch filter {
	case "active":
		return ` AND status='running'`, nil
	case "queued", "succeeded", "failed", "canceled":
		return ` AND status=?`, []any{filter}
	case "verdict:other":
		if verdict != "" && verdict != "all" {
			return ` AND verification_status=?`, []any{verdict}
		}
		return ` AND verification_status<>'' AND verification_status NOT IN ('locked','security_lock','need_2fa','verification_code','not_found','timeout','valid','wrong_password')`, nil
	default:
		return "", nil
	}
}

func (q *verificationQueue) filteredTaskCount(jobID, filter, verdict string) (int, error) {
	var total, completed, succeeded, failed, canceled, active int
	if err := q.db.QueryRow(`SELECT j.total,c.completed,c.succeeded,c.failed,c.canceled,c.active FROM verification_jobs j JOIN verification_job_counts c ON c.job_id=j.id WHERE j.id=?`, jobID).Scan(&total, &completed, &succeeded, &failed, &canceled, &active); err != nil {
		return 0, err
	}
	switch filter {
	case "active":
		return active, nil
	case "queued":
		return max(0, total-completed-active), nil
	case "succeeded":
		return succeeded, nil
	case "failed":
		return failed, nil
	case "canceled":
		return canceled, nil
	case "verdict:other":
		if verdict != "" && verdict != "all" {
			var count int
			err := q.db.QueryRow(`SELECT COALESCE((SELECT count FROM verification_job_verdicts WHERE job_id=? AND verdict=?),0)`, jobID, verdict).Scan(&count)
			return count, err
		}
		var count int
		err := q.db.QueryRow(`SELECT COALESCE(SUM(count),0) FROM verification_job_verdicts WHERE job_id=? AND verdict NOT IN ('locked','security_lock','need_2fa','verification_code','not_found','timeout','valid','wrong_password')`, jobID).Scan(&count)
		return count, err
	default:
		return total, nil
	}
}

func (q *verificationQueue) listTasks(jobID string, offset, limit int, filter, verdict string) ([]Task, int, error) {
	if offset < 0 {
		offset = 0
	}
	if limit < 1 || limit > 200 {
		limit = 50
	}
	clause, extra := queueFilterClause(filter, verdict)
	total, err := q.filteredTaskCount(jobID, filter, verdict)
	if err != nil {
		return nil, 0, err
	}
	args := append([]any{jobID}, extra...)
	args = append(args, limit, offset)
	rows, err := q.db.Query(`SELECT seq,email,status,attempts,proxy,http_status,latency_ms,total_elapsed_ms,error,error_code,verification_status,verification_kind,verification_stage,device_id,device_uses,device_limit,apple_ec,detail,attempt_history,updated_at FROM verification_tasks WHERE job_id=?`+clause+` ORDER BY seq LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	tasks := make([]Task, 0, min(limit, total))
	for rows.Next() {
		var task Task
		var history []byte
		var apple sql.NullInt64
		var updated int64
		if err := rows.Scan(&task.ID, &task.Account, &task.Status, &task.Attempt, &task.Proxy, &task.HTTPStatus, &task.LatencyMS, &task.TotalElapsedMS, &task.Error, &task.ErrorCode, &task.VerificationStatus, &task.VerificationKind, &task.VerificationStage, &task.DeviceID, &task.DeviceUses, &task.DeviceLimit, &apple, &task.Detail, &history, &updated); err != nil {
			return nil, 0, err
		}
		if apple.Valid {
			value := int(apple.Int64)
			task.AppleEC = &value
		}
		if len(history) > 0 {
			_ = json.Unmarshal(history, &task.VerificationAttempts)
		}
		task.UpdatedAt = time.Unix(updated, 0)
		tasks = append(tasks, task)
	}
	return tasks, total, rows.Err()
}

func (q *verificationQueue) recentJobs(limit int) ([]verificationQueueJob, error) {
	if limit < 1 {
		limit = 3
	}
	rows, err := q.db.Query(`SELECT id,status,request_json,total,created_at,started_at,finished_at FROM verification_jobs ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []verificationQueueJob
	for rows.Next() {
		var job verificationQueueJob
		var data []byte
		var created, started, finished int64
		if err := rows.Scan(&job.ID, &job.Status, &data, &job.Total, &created, &started, &finished); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(data, &job.Request)
		job.CreatedAt = time.Unix(created, 0)
		job.StartedAt = time.Unix(started, 0)
		if finished > 0 {
			value := time.Unix(finished, 0)
			job.FinishedAt = &value
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func (q *verificationQueue) recoverJob(id string) error {
	q.writeMu.Lock()
	defer q.writeMu.Unlock()
	tx, err := q.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE verification_tasks SET status='queued',updated_at=? WHERE job_id=? AND status='running'`, time.Now().Unix(), id); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE verification_jobs SET status='running',finished_at=0,error='' WHERE id=? AND status IN ('queued','running')`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE verification_job_counts SET active=0 WHERE job_id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

type verificationQueueWriter struct {
	queue *verificationQueue
	jobID string
	ch    chan queuedVerificationResult
	done  chan struct{}
	mu    sync.Mutex
	err   error
}

func newVerificationQueueWriter(queue *verificationQueue, jobID string, capacity int) *verificationQueueWriter {
	if capacity < 1 {
		capacity = 1
	}
	w := &verificationQueueWriter{queue: queue, jobID: jobID, ch: make(chan queuedVerificationResult, capacity), done: make(chan struct{})}
	go func() {
		defer close(w.done)
		batch := make([]queuedVerificationResult, 0, 500)
		flush := func() bool {
			if len(batch) == 0 {
				return true
			}
			if err := queue.completeBatch(context.Background(), jobID, batch); err != nil {
				w.mu.Lock()
				w.err = err
				w.mu.Unlock()
				return false
			}
			batch = batch[:0]
			return true
		}
		timer := time.NewTimer(250 * time.Millisecond)
		defer timer.Stop()
		for {
			select {
			case value, ok := <-w.ch:
				if !ok {
					flush()
					return
				}
				batch = append(batch, value)
				if len(batch) == cap(batch) && !flush() {
					return
				}
			case <-timer.C:
				if !flush() {
					return
				}
				timer.Reset(250 * time.Millisecond)
			}
		}
	}()
	return w
}

func (w *verificationQueueWriter) Write(value queuedVerificationResult) bool {
	select {
	case w.ch <- value:
		return true
	case <-w.done:
		return false
	}
}

func (w *verificationQueueWriter) Close() error {
	close(w.ch)
	<-w.done
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}
