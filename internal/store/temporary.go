package store

import (
	"database/sql"
	"errors"
	"time"
)

var ErrAlreadyScheduled = errors.New("job already has a temporary schedule")
var ErrJobExists = errors.New("job already exists")

const TemporaryJobGrace = 24 * time.Hour
const OneTimeJobGrace = 7 * 24 * time.Hour

// TemporaryJob is a complete private definition, independent of temporary schedules.
type TemporaryJob struct {
	ProjectID     int64
	Name          string
	Definition    []byte
	Digest        string
	Until         time.Time
	CreatedAt     time.Time
	RequestedBy   string
	Key           string
	EndedAt       *time.Time
	ConfigFile    *string
	OnceRunID     *int64
	OnceAt        time.Time
	OnceExpiresAt *time.Time
	OnceRunStatus string
}

func (value TemporaryJob) IsOnce() bool { return value.OnceRunID != nil }

func (value TemporaryJob) Grace() time.Duration {
	if value.OnceRunID != nil {
		return OneTimeJobGrace
	}
	return TemporaryJobGrace
}

func (value TemporaryJob) IsEnded(now time.Time) bool {
	if value.OnceRunID != nil {
		return value.EndedAt != nil
	}
	return value.EndedAt != nil || !now.Before(value.Until)
}

func (value TemporaryJob) End() time.Time {
	if value.EndedAt != nil {
		return *value.EndedAt
	}
	if value.OnceRunID != nil {
		return time.Time{}
	}
	return value.Until
}

const temporaryJobColumns = "project_id, name, definition, digest, until_at, created_at, requested_by, request_key, ended_at"
const temporaryJobOnceColumns = "tj.project_id, tj.name, tj.definition, tj.digest, tj.until_at, tj.created_at, tj.requested_by, tj.request_key, tj.ended_at, tj.once_run_id, r.due_at, r.expires_at, r.status, r.finished_at"
const temporaryJobOnceFrom = "temporary_jobs tj LEFT JOIN runs r ON r.id = tj.once_run_id"

func scanTemporaryJob(row interface{ Scan(...any) error }) (TemporaryJob, error) {
	var value TemporaryJob
	var until, created string
	var ended sql.NullString
	if err := row.Scan(&value.ProjectID, &value.Name, &value.Definition, &value.Digest, &until, &created, &value.RequestedBy, &value.Key, &ended); err != nil {
		return value, err
	}
	var err error
	if value.Until, err = time.Parse(TimestampLayout, until); err != nil {
		return value, err
	}
	if value.CreatedAt, err = time.Parse(TimestampLayout, created); err != nil {
		return value, err
	}
	if ended.Valid {
		at, err := time.Parse(TimestampLayout, ended.String)
		if err != nil {
			return value, err
		}
		value.EndedAt = &at
	}
	return value, nil
}

func scanTemporaryJobOnce(row interface{ Scan(...any) error }) (TemporaryJob, error) {
	var value TemporaryJob
	var until, created string
	var ended, runDue, runExpires, runStatus, runFinished sql.NullString
	var onceRunID sql.NullInt64
	if err := row.Scan(&value.ProjectID, &value.Name, &value.Definition, &value.Digest, &until, &created, &value.RequestedBy, &value.Key, &ended, &onceRunID, &runDue, &runExpires, &runStatus, &runFinished); err != nil {
		return value, err
	}
	var err error
	if value.CreatedAt, err = time.Parse(TimestampLayout, created); err != nil {
		return value, err
	}
	if onceRunID.Valid {
		id := onceRunID.Int64
		value.OnceRunID = &id
		if runDue.Valid {
			if value.OnceAt, err = time.Parse(TimestampLayout, runDue.String); err != nil {
				return value, err
			}
		}
		if runExpires.Valid && runExpires.String != RunExpiresNever {
			exp, err := time.Parse(TimestampLayout, runExpires.String)
			if err != nil {
				return value, err
			}
			value.OnceExpiresAt = &exp
		}
		if runStatus.Valid {
			value.OnceRunStatus = runStatus.String
			if runStatus.String != "queued" && runStatus.String != "running" {
				switch {
				case runFinished.Valid:
					at, err := time.Parse(TimestampLayout, runFinished.String)
					if err != nil {
						return value, err
					}
					value.EndedAt = &at
				case ended.Valid:
					at, err := time.Parse(TimestampLayout, ended.String)
					if err != nil {
						return value, err
					}
					value.EndedAt = &at
				default:
					at := value.CreatedAt
					value.EndedAt = &at
				}
			}
		} else {
			if ended.Valid {
				at, err := time.Parse(TimestampLayout, ended.String)
				if err != nil {
					return value, err
				}
				value.EndedAt = &at
			} else {
				at := value.CreatedAt
				value.EndedAt = &at
			}
		}
		return value, nil
	}
	if value.Until, err = time.Parse(TimestampLayout, until); err != nil {
		return value, err
	}
	if ended.Valid {
		at, err := time.Parse(TimestampLayout, ended.String)
		if err != nil {
			return value, err
		}
		value.EndedAt = &at
	}
	return value, nil
}

// TemporaryJobs excludes elapsed grace periods even without a running scheduler.
func (s *Store) TemporaryJobs(project string, now time.Time) ([]TemporaryJob, error) {
	if !s.hasTemporaryJobs {
		return nil, nil
	}
	if !s.hasOneTimeJobs {
		values, err := readTemporaryJobs(s.db, "WHERE project_id IN (SELECT id FROM projects WHERE path=?) AND COALESCE(ended_at, until_at)>? ORDER BY name", project, FormatTime(now.Add(-TemporaryJobGrace)))
		if err != nil {
			return nil, err
		}
		for i := range values {
			value := &values[i]
			if value.EndedAt == nil && !now.Before(value.Until) {
				at := value.Until
				value.EndedAt = &at
			}
		}
		return values, nil
	}
	all, err := readTemporaryJobsOnce(s.db, "WHERE tj.project_id IN (SELECT id FROM projects WHERE path=?) ORDER BY tj.name", project)
	if err != nil {
		return nil, err
	}
	values := make([]TemporaryJob, 0, len(all))
	for _, value := range all {
		if value.OnceRunID != nil {
			if value.EndedAt != nil && !value.EndedAt.After(now.Add(-OneTimeJobGrace)) {
				continue
			}
			values = append(values, value)
			continue
		}
		if value.EndedAt == nil && !now.Before(value.Until) {
			at := value.Until
			value.EndedAt = &at
		}
		if !value.End().After(now.Add(-TemporaryJobGrace)) {
			continue
		}
		values = append(values, value)
	}
	return values, nil
}

func (s *Store) readAllTemporaryJobs(db interface {
	Query(string, ...any) (*sql.Rows, error)
}) ([]TemporaryJob, error) {
	if s.hasOneTimeJobs {
		return readTemporaryJobsOnce(db, "")
	}
	return readTemporaryJobs(db, "")
}

func readTemporaryJobsOnce(db interface {
	Query(string, ...any) (*sql.Rows, error)
}, where string, args ...any) ([]TemporaryJob, error) {
	rows, err := db.Query("SELECT "+temporaryJobOnceColumns+" FROM "+temporaryJobOnceFrom+" "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []TemporaryJob
	for rows.Next() {
		value, err := scanTemporaryJobOnce(rows)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

func readTemporaryJobs(db interface {
	Query(string, ...any) (*sql.Rows, error)
}, where string, args ...any) ([]TemporaryJob, error) {
	rows, err := db.Query("SELECT "+temporaryJobColumns+" FROM temporary_jobs "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []TemporaryJob
	for rows.Next() {
		value, err := scanTemporaryJob(rows)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// CreateTemporaryJob serializes name ownership and keyed idempotency. Replacing
// an ended definition resets its phase, never its retained run history.
func (s *Store) CreateTemporaryJob(value TemporaryJob, now time.Time) (TemporaryJob, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return value, false, err
	}
	defer tx.Rollback()
	existing, err := scanTemporaryJobOnce(tx.QueryRow("SELECT "+temporaryJobOnceColumns+" FROM "+temporaryJobOnceFrom+" WHERE tj.project_id=? AND tj.name=?", value.ProjectID, value.Name))
	if err == nil && !existing.IsEnded(now) {
		if value.Key == "" || value.Key != existing.Key {
			return value, false, ErrJobExists
		}
		return existing, false, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return value, false, err
	}
	if _, err := tx.Exec("UPDATE runs SET status='cancelled', finished_at=?, error='temporary job replaced before start' WHERE project_id=? AND job=? AND status='queued'", FormatTime(now), value.ProjectID, value.Name); err != nil {
		return value, false, err
	}
	if _, err := tx.Exec("DELETE FROM temporary_jobs WHERE project_id=? AND name=?", value.ProjectID, value.Name); err != nil {
		return value, false, err
	}
	// As with scheduled config add, newly enabling a disabled project must not
	// catch up any occurrences from its disabled interval.
	if _, err := tx.Exec("DELETE FROM job_state WHERE project_id=? AND (job=? OR EXISTS(SELECT 1 FROM projects WHERE id=? AND enabled=0))", value.ProjectID, value.Name, value.ProjectID); err != nil {
		return value, false, err
	}
	if _, err := tx.Exec("DELETE FROM pauses WHERE project_id=? AND job=?", value.ProjectID, value.Name); err != nil {
		return value, false, err
	}
	if _, err := tx.Exec("INSERT INTO temporary_jobs("+temporaryJobColumns+") VALUES(?,?,?,?,?,?,?,?,NULL)", value.ProjectID, value.Name, value.Definition, value.Digest, FormatTime(value.Until), FormatTime(value.CreatedAt), value.RequestedBy, value.Key); err != nil {
		return value, false, err
	}
	if _, err := tx.Exec("INSERT OR IGNORE INTO temporary_job_names(project_id, name) VALUES(?,?)", value.ProjectID, value.Name); err != nil {
		return value, false, err
	}
	if _, err := tx.Exec("UPDATE projects SET enabled=1, enabled_at=CASE WHEN enabled=0 THEN ? ELSE enabled_at END, config_file=CASE WHEN enabled=0 THEN ? ELSE config_file END WHERE id=?", FormatTime(now), value.ConfigFile, value.ProjectID); err != nil {
		return value, false, err
	}
	if err := tx.Commit(); err != nil {
		return value, false, err
	}
	return value, true, s.pruneJobRuns(value.ProjectID, value.Name)
}

// CreateOneTimeJob atomically creates a one-time state-backed definition and
// its single queued run in one SQLite immediate transaction.
func (s *Store) CreateOneTimeJob(value TemporaryJob, runInput QueueRunInput, now time.Time) (TemporaryJob, bool, string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return value, false, "", err
	}
	defer tx.Rollback()
	existing, err := scanTemporaryJobOnce(tx.QueryRow("SELECT "+temporaryJobOnceColumns+" FROM "+temporaryJobOnceFrom+" WHERE tj.project_id=? AND tj.name=?", value.ProjectID, value.Name))
	if err == nil && !existing.IsEnded(now) {
		if value.Key == "" || value.Key != existing.Key {
			return value, false, "", ErrJobExists
		}
		status, statusErr := schedulerStatus(tx, now)
		if statusErr != nil {
			return value, false, "", statusErr
		}
		return existing, false, status, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return value, false, "", err
	}
	stamp := FormatTime(now)
	if _, err := tx.Exec("UPDATE runs SET status='cancelled', finished_at=?, error='temporary job replaced before start' WHERE project_id=? AND job=? AND status='queued'", stamp, value.ProjectID, value.Name); err != nil {
		return value, false, "", err
	}
	if _, err := tx.Exec("DELETE FROM temporary_jobs WHERE project_id=? AND name=?", value.ProjectID, value.Name); err != nil {
		return value, false, "", err
	}
	if _, err := tx.Exec("DELETE FROM job_state WHERE project_id=? AND (job=? OR EXISTS(SELECT 1 FROM projects WHERE id=? AND enabled=0))", value.ProjectID, value.Name, value.ProjectID); err != nil {
		return value, false, "", err
	}
	if _, err := tx.Exec("DELETE FROM pauses WHERE project_id=? AND job=?", value.ProjectID, value.Name); err != nil {
		return value, false, "", err
	}
	if _, err := tx.Exec("UPDATE projects SET enabled=1, enabled_at=CASE WHEN enabled=0 THEN ? ELSE enabled_at END, config_file=CASE WHEN enabled=0 THEN ? ELSE config_file END WHERE id=?", stamp, value.ConfigFile, value.ProjectID); err != nil {
		return value, false, "", err
	}
	due := FormatTime(runInput.DueAt)
	var expiresAt any
	var onceExpires *time.Time
	if runInput.NeverExpires {
		expiresAt = RunExpiresNever
	} else {
		after := runInput.ExpireAfter
		if after <= 0 {
			after = DefaultQueueExpiry
		}
		exp := runInput.DueAt.Add(after)
		onceExpires = &exp
		expiresAt = FormatTime(exp)
	}
	res, err := tx.Exec(`INSERT INTO runs(project_id, job, status, trigger, digest, scheduled_at, due_at, expires_at, created_at, requested_by, idempotency_key, depth, inputs_json)
VALUES(?, ?, 'queued', 'queued', ?, ?, ?, ?, ?, ?, NULL, 0, NULL)`, value.ProjectID, value.Name, value.Digest, due, due, expiresAt, stamp, value.RequestedBy)
	if err != nil {
		return value, false, "", err
	}
	runID, err := res.LastInsertId()
	if err != nil {
		return value, false, "", err
	}
	if _, err := tx.Exec("INSERT INTO temporary_jobs("+temporaryJobColumns+", once_run_id) VALUES(?,?,?,?,'',?,?,?,NULL,?)", value.ProjectID, value.Name, value.Definition, value.Digest, FormatTime(value.CreatedAt), value.RequestedBy, value.Key, runID); err != nil {
		return value, false, "", err
	}
	if _, err := tx.Exec("INSERT OR IGNORE INTO temporary_job_names(project_id, name) VALUES(?,?)", value.ProjectID, value.Name); err != nil {
		return value, false, "", err
	}
	status, err := schedulerStatus(tx, now)
	if err != nil {
		return value, false, "", err
	}
	if err := tx.Commit(); err != nil {
		return value, false, "", err
	}
	value.OnceRunID = &runID
	value.OnceAt = runInput.DueAt
	value.OnceExpiresAt = onceExpires
	value.OnceRunStatus = "queued"
	return value, true, status, s.pruneJobRuns(value.ProjectID, value.Name)
}

func (s *Store) DeleteTemporaryJob(project, name string, now time.Time) error {
	if !s.hasTemporaryJobs {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var projectID int64
	if err := tx.QueryRow("SELECT project_id FROM temporary_jobs WHERE project_id IN (SELECT id FROM projects WHERE path=?) AND name=?", project, name).Scan(&projectID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	// Effective digests may change with inherited defaults; name ownership,
	// not the creation digest, identifies this definition's queued work.
	if _, err := tx.Exec("UPDATE runs SET status='cancelled', finished_at=?, error='temporary job removed before start' WHERE project_id=? AND job=? AND status='queued'", FormatTime(now), projectID, name); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM temporary_jobs WHERE project_id=? AND name=?", projectID, name); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.pruneJobRuns(projectID, name)
}

// WasTemporaryJob resolves an empty history after its definition has gone.
func (s *Store) WasTemporaryJob(project, name string) (bool, error) {
	if !s.hasTemporaryJobs {
		return false, nil
	}
	var found bool
	err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM temporary_job_names WHERE project_id IN (SELECT id FROM projects WHERE path=?) AND name=?)", project, name).Scan(&found)
	return found, err
}

// PurgeTemporaryJobs records natural endings and drops only expired definitions.
func (s *Store) PurgeTemporaryJobs(now time.Time) error {
	if !s.hasTemporaryJobs {
		return nil
	}
	nowText := FormatTime(now)
	graceText := FormatTime(now.Add(-TemporaryJobGrace))
	onceGraceText := FormatTime(now.Add(-OneTimeJobGrace))
	var needed bool
	var err error
	if s.hasOneTimeJobs {
		err = s.db.QueryRow(`SELECT EXISTS(
			SELECT 1 FROM temporary_jobs
			WHERE (once_run_id IS NULL AND (
				(ended_at IS NULL AND until_at<=?)
				OR ended_at<=?
				OR (COALESCE(ended_at, until_at)<=? AND EXISTS(
					SELECT 1 FROM runs
					WHERE runs.project_id=temporary_jobs.project_id
					  AND runs.job=temporary_jobs.name
					  AND runs.status='queued'
				))
			))
			OR (once_run_id IS NOT NULL AND (
				(ended_at IS NULL AND NOT EXISTS(
					SELECT 1 FROM runs WHERE runs.id=temporary_jobs.once_run_id AND runs.status IN ('queued','running')
				))
				OR (ended_at IS NOT NULL AND ended_at<=?)
			))
		)`, nowText, graceText, nowText, onceGraceText).Scan(&needed)
	} else {
		err = s.db.QueryRow(`SELECT EXISTS(
			SELECT 1 FROM temporary_jobs
			WHERE (ended_at IS NULL AND until_at<=?)
			   OR ended_at<=?
			   OR (COALESCE(ended_at, until_at)<=? AND EXISTS(
			       SELECT 1 FROM runs
			       WHERE runs.project_id=temporary_jobs.project_id
			         AND runs.job=temporary_jobs.name
			         AND runs.status='queued'
			   ))
		)`, nowText, graceText, nowText).Scan(&needed)
	}
	if err != nil {
		return err
	}
	if !needed {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	recurringFilter := ""
	if s.hasOneTimeJobs {
		recurringFilter = "temporary_jobs.once_run_id IS NULL AND "
	}
	rows, err := tx.Query("SELECT DISTINCT runs.project_id, runs.job FROM runs JOIN temporary_jobs ON temporary_jobs.project_id=runs.project_id AND temporary_jobs.name=runs.job WHERE runs.status='queued' AND "+recurringFilter+"COALESCE(temporary_jobs.ended_at, temporary_jobs.until_at)<=?", nowText)
	if err != nil {
		return err
	}
	var cancelled []JobStateKey
	for rows.Next() {
		var key JobStateKey
		if err := rows.Scan(&key.ProjectID, &key.Job); err != nil {
			rows.Close()
			return err
		}
		cancelled = append(cancelled, key)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE runs SET status='cancelled', finished_at=?, error='temporary job ended before start' WHERE status='queued' AND EXISTS (SELECT 1 FROM temporary_jobs WHERE "+recurringFilter+"project_id=runs.project_id AND name=runs.job AND COALESCE(ended_at, until_at)<=?)", nowText, nowText); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE temporary_jobs SET ended_at=until_at WHERE "+recurringFilter+"ended_at IS NULL AND until_at<=?", nowText); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM temporary_jobs WHERE "+recurringFilter+"ended_at<=?", graceText); err != nil {
		return err
	}
	if s.hasOneTimeJobs {
		if _, err := tx.Exec(`UPDATE temporary_jobs
			SET ended_at = COALESCE(
				(SELECT finished_at FROM runs WHERE runs.id = temporary_jobs.once_run_id AND runs.status NOT IN ('queued','running')),
				?
			)
			WHERE once_run_id IS NOT NULL
			  AND ended_at IS NULL
			  AND NOT EXISTS (SELECT 1 FROM runs WHERE runs.id = temporary_jobs.once_run_id AND runs.status IN ('queued','running'))`, nowText); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM temporary_jobs WHERE once_run_id IS NOT NULL AND ended_at IS NOT NULL AND ended_at<=?", onceGraceText); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, key := range cancelled {
		if err := s.pruneJobRuns(key.ProjectID, key.Job); err != nil {
			return err
		}
	}
	return nil
}

// TemporarySchedule stores the independent occurrence watermark and request metadata.
type TemporarySchedule struct {
	ProjectID   int64     `json:"-"`
	Job         string    `json:"-"`
	Schedule    string    `json:"schedule"`
	Until       time.Time `json:"until"`
	NextAt      time.Time `json:"next_at"`
	RequestedBy string    `json:"requested_by"`
	CreatedAt   time.Time `json:"created_at"`
	Key         string    `json:"key,omitempty"`
	Digest      string    `json:"-"`
	Data        []byte    `json:"-"`
	EventSource string    `json:"-"`
}

// In returns the schedule with its times shown in loc.
func (value TemporarySchedule) In(loc *time.Location) TemporarySchedule {
	value.Until, value.NextAt, value.CreatedAt = value.Until.In(loc), value.NextAt.In(loc), value.CreatedAt.In(loc)
	return value
}

const temporaryColumns = "project_id, job, schedule, until_at, next_at, requested_by, created_at, request_key, digest, data, event_source"

func scanTemporary(row interface{ Scan(...any) error }) (TemporarySchedule, error) {
	var value TemporarySchedule
	var until, next, created string
	err := row.Scan(&value.ProjectID, &value.Job, &value.Schedule, &until, &next, &value.RequestedBy, &created, &value.Key, &value.Digest, &value.Data, &value.EventSource)
	if err != nil {
		return value, err
	}
	for _, item := range []struct {
		text string
		dest *time.Time
	}{{until, &value.Until}, {next, &value.NextAt}, {created, &value.CreatedAt}} {
		*item.dest, err = time.Parse(TimestampLayout, item.text)
		if err != nil {
			return value, err
		}
	}
	return value, nil
}

func readTemporary(tx interface {
	Query(string, ...any) (*sql.Rows, error)
}, where string, args ...any) ([]TemporarySchedule, error) {
	rows, err := tx.Query("SELECT "+temporaryColumns+" FROM temporary_schedules "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []TemporarySchedule
	for rows.Next() {
		value, err := scanTemporary(rows)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

func (s *Store) TemporarySchedules(path string) ([]TemporarySchedule, error) {
	if !s.hasTemporary {
		return nil, nil
	}
	return readTemporary(s.db, "WHERE project_id IN (SELECT id FROM projects WHERE path=?)", path)
}

// DeleteTemporarySchedules ends requests without cancelling already-created runs.
func (s *Store) DeleteTemporarySchedules(project string, jobs []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, job := range jobs {
		if _, err := tx.Exec("DELETE FROM temporary_schedules WHERE project_id IN (SELECT id FROM projects WHERE path=?) AND job=?", project, job); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// CreateTemporarySchedule serializes eligibility, keyed deduplication and creation.
func (s *Store) CreateTemporarySchedule(value TemporarySchedule, input QueueRunInput) (TemporarySchedule, bool, string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return value, false, "", err
	}
	defer tx.Rollback()
	// A pending pause would delete the schedule when it starts, so refuse it now.
	input.RequireUnpaused, input.RefusePendingPause = true, true
	if err := s.checkQueueEligibility(tx, input); err != nil {
		return value, false, "", err
	}
	// Like a queued request due at or after the job end, a first occurrence there is refused.
	if input.JobUntil != nil && (!input.Now.Before(*input.JobUntil) || !value.NextAt.Before(*input.JobUntil)) {
		return value, false, "", ErrJobEnded
	}
	// Expired or changed definitions must never be revived by a duplicate request.
	if _, err := tx.Exec("DELETE FROM temporary_schedules WHERE project_id=? AND job=? AND (until_at<=? OR digest<>?)", value.ProjectID, value.Job, FormatTime(input.Now), value.Digest); err != nil {
		return value, false, "", err
	}
	existing, err := scanTemporary(tx.QueryRow("SELECT "+temporaryColumns+" FROM temporary_schedules WHERE project_id=? AND job=?", value.ProjectID, value.Job))
	if err == nil {
		if value.Key == "" || value.Key != existing.Key {
			return value, false, "", ErrAlreadyScheduled
		}
		status, err := schedulerStatus(tx, input.Now)
		return existing, false, status, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return value, false, "", err
	}
	_, err = tx.Exec("INSERT INTO temporary_schedules("+temporaryColumns+") VALUES(?,?,?,?,?,?,?,?,?,?,?)", value.ProjectID, value.Job, value.Schedule, FormatTime(value.Until), FormatTime(value.NextAt), value.RequestedBy, FormatTime(value.CreatedAt), value.Key, value.Digest, value.Data, value.EventSource)
	if err != nil {
		return value, false, "", err
	}
	status, err := schedulerStatus(tx, input.Now)
	if err != nil {
		return value, false, "", err
	}
	value, err = scanTemporary(tx.QueryRow("SELECT "+temporaryColumns+" FROM temporary_schedules WHERE project_id=? AND job=?", value.ProjectID, value.Job))
	if err != nil {
		return value, false, "", err
	}
	err = tx.Commit()
	return value, true, status, err
}
