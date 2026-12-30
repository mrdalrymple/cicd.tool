package localdata

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"app/internal/build"
)

type BuildJob struct {
	ID         int64
	Request    build.TriggerRequest
	Attempts   int
	WorkerID   string
	LeaseToken string
}

func (s *Store) EnqueueBuild(ctx context.Context, request build.TriggerRequest, maxQueued int) (bool, error) {
	if maxQueued < 1 {
		return false, fmt.Errorf("maximum queued build count must be positive")
	}
	if request.EventID == "" {
		id, err := queueID()
		if err != nil {
			return false, fmt.Errorf("generate build queue event ID: %w", err)
		}
		request.EventID = id
	}
	// An inline build whose command died still holds its slot until its lease
	// is recovered; do it here too, so no worker needs to be running.
	if err := s.recoverExpiredLeases(ctx, time.Now().UTC()); err != nil {
		return false, err
	}
	retry := 0
	if request.Retry {
		retry = 1
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO build_queue
		(event_id,repository_url,repository_key,ref,commit_sha,event_type,trigger_source,retry,rebuild_reason,promotion,promoted_run,status,created_at)
		SELECT ?,?,?,?,?,?,?,?,?,?,?,'queued',?
		WHERE (SELECT COUNT(*) FROM build_queue WHERE status IN ('queued','blocked')) < ?
		AND NOT EXISTS (SELECT 1 FROM build_queue
			WHERE repository_key=? AND commit_sha=? AND status IN ('queued','running','blocked'))
		ON CONFLICT(event_id) DO NOTHING`,
		request.EventID, request.RepositoryURL, repositoryKey(request.RepositoryURL), request.Ref, request.Commit, request.EventType,
		request.Trigger, retry, request.RebuildReason, request.Promotion, request.PromotedRun, time.Now().UTC().Format(time.RFC3339Nano), maxQueued,
		repositoryKey(request.RepositoryURL), request.Commit)
	if err != nil {
		return false, fmt.Errorf("enqueue build: %w", err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("check build queue insertion: %w", err)
	}
	if inserted == 1 {
		return true, nil
	}
	active, err := s.HasActiveBuild(ctx, request.RepositoryURL, request.Commit)
	if err != nil {
		return false, err
	}
	if active {
		return false, nil
	}
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM build_queue WHERE event_id=?`, request.EventID).Scan(&exists); err == nil {
		return false, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("check duplicate build event %q: %w", request.EventID, err)
	}
	return false, build.ErrQueueFull
}

// repositoryKey is the form of a repository URL that queue jobs are compared by.
func repositoryKey(repositoryURL string) string {
	return build.NormalizeRepositoryURL(repositoryURL)
}

func (s *Store) HasActiveBuild(ctx context.Context, repositoryURL, commit string) (bool, error) {
	var active bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM build_queue
		WHERE repository_key=? AND commit_sha=? AND status IN ('queued','running','blocked')
	)`, repositoryKey(repositoryURL), commit).Scan(&active); err != nil {
		return false, fmt.Errorf("check active build for repository %q commit %q: %w", repositoryURL, commit, err)
	}
	return active, nil
}

// BuildJobStates returns the state of each commit of a repository that has a
// queued, running, or blocked job.
func (s *Store) BuildJobStates(ctx context.Context, repositoryURL string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT commit_sha,status FROM build_queue
		WHERE status IN ('queued','running','blocked') AND repository_key=?`, repositoryKey(repositoryURL))
	if err != nil {
		return nil, fmt.Errorf("list build jobs of %q: %w", repositoryURL, err)
	}
	defer rows.Close()
	states := map[string]string{}
	for rows.Next() {
		var commit, state string
		if err := rows.Scan(&commit, &state); err != nil {
			return nil, fmt.Errorf("read build job of %q: %w", repositoryURL, err)
		}
		states[commit] = state
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate build jobs of %q: %w", repositoryURL, err)
	}
	return states, nil
}

func (s *Store) ClaimBuildJob(ctx context.Context, workerID string, lease time.Duration) (BuildJob, bool, error) {
	if workerID == "" || lease <= 0 {
		return BuildJob{}, false, fmt.Errorf("worker ID and positive lease duration are required")
	}
	now := time.Now().UTC()
	nowText := now.Format(time.RFC3339Nano)
	if err := s.recoverExpiredLeases(ctx, now); err != nil {
		return BuildJob{}, false, err
	}
	token, err := queueID()
	if err != nil {
		return BuildJob{}, false, fmt.Errorf("generate build queue lease token: %w", err)
	}
	leaseUntil := now.Add(lease)
	row := s.db.QueryRowContext(ctx, `UPDATE build_queue SET status='running',worker_id=?,lease_token=?,
		lease_until=?,lease_until_ms=?,started_at=CASE WHEN started_at='' THEN ? ELSE started_at END,
		finished_at='',attempts=attempts+1
		WHERE id=(SELECT id FROM build_queue WHERE status='queued' ORDER BY id LIMIT 1)
		AND status='queued'
		RETURNING id,event_id,repository_url,ref,commit_sha,event_type,trigger_source,retry,attempts,rebuild_reason,
			promotion,promoted_run`,
		workerID, token, leaseUntil.Format(time.RFC3339Nano), leaseUntil.UnixMilli(), nowText)
	var job BuildJob
	var retry int
	err = row.Scan(&job.ID, &job.Request.EventID, &job.Request.RepositoryURL, &job.Request.Ref,
		&job.Request.Commit, &job.Request.EventType, &job.Request.Trigger, &retry, &job.Attempts,
		&job.Request.RebuildReason, &job.Request.Promotion, &job.Request.PromotedRun)
	if errors.Is(err, sql.ErrNoRows) {
		return BuildJob{}, false, nil
	}
	if err != nil {
		return BuildJob{}, false, fmt.Errorf("claim queued build: %w", err)
	}
	job.Request.Retry = retry != 0
	job.WorkerID = workerID
	job.LeaseToken = token
	return job, true, nil
}

// BuildWaiting reports whether a worker could claim a build now. That includes
// one whose worker is gone, which only a claim puts back in the queue.
func (s *Store) BuildWaiting(ctx context.Context) (bool, error) {
	var waiting bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM build_queue WHERE status='queued'
		OR (status='running' AND inline=0 AND cancel_requested=0 AND lease_until_ms <= ?))`,
		time.Now().UnixMilli()).Scan(&waiting); err != nil {
		return false, fmt.Errorf("check for waiting builds: %w", err)
	}
	return waiting, nil
}

// recoverExpiredLeases returns running jobs whose lease expired to the queue,
// so another worker builds them. An inline job fails instead: the command that
// was building it is gone, and no worker may take it over.
func (s *Store) recoverExpiredLeases(ctx context.Context, now time.Time) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE build_queue SET
		status=CASE WHEN inline=1 THEN 'failed' WHEN cancel_requested=1 THEN 'cancelled' ELSE 'queued' END,
		finished_at=CASE WHEN inline=1 OR cancel_requested=1 THEN ? ELSE '' END,
		last_error=CASE WHEN inline=1 THEN 'the command building it stopped without finishing'
			WHEN cancel_requested=1 THEN 'cancelled after worker lease expired' ELSE 'worker lease expired' END,
		worker_id='',lease_token='',lease_until='',lease_until_ms=0,cancel_requested=0
		WHERE status='running' AND lease_until_ms <= ?`, now.Format(time.RFC3339Nano), now.UnixMilli()); err != nil {
		return fmt.Errorf("recover expired build queue leases: %w", err)
	}
	return nil
}

// ActiveBuild describes the job holding a commit's slot.
type ActiveBuild struct {
	ID      int64
	Status  string
	Trigger string
	// Inline is true for a build a run command is performing itself.
	Inline bool
}

// ErrBuildActive is returned when a commit already has a queued, running or
// blocked build.
var ErrBuildActive = errors.New("a build of this commit is already queued, running or blocked")

// StartInlineBuild takes a commit's build slot for a build the caller performs
// itself, as the run command does, and returns the job to renew with
// RenewBuildLease and finish with CompleteBuildJob. The slot is the same one
// queued builds take, so only one build of a commit is active at a time
// however it was started. When another build holds it, the error wraps
// ErrBuildActive and describes that build.
func (s *Store) StartInlineBuild(ctx context.Context, request build.TriggerRequest, holder string, lease time.Duration) (BuildJob, error) {
	if holder == "" || lease <= 0 {
		return BuildJob{}, fmt.Errorf("holder and positive lease duration are required")
	}
	now := time.Now().UTC()
	if err := s.recoverExpiredLeases(ctx, now); err != nil {
		return BuildJob{}, err
	}
	eventID, err := queueID()
	if err != nil {
		return BuildJob{}, fmt.Errorf("generate build queue event ID: %w", err)
	}
	token, err := queueID()
	if err != nil {
		return BuildJob{}, fmt.Errorf("generate build queue lease token: %w", err)
	}
	nowText := now.Format(time.RFC3339Nano)
	leaseUntil := now.Add(lease)
	row := s.db.QueryRowContext(ctx, `INSERT INTO build_queue
		(event_id,repository_url,repository_key,ref,commit_sha,event_type,trigger_source,retry,rebuild_reason,promotion,promoted_run,status,
		 created_at,started_at,attempts,worker_id,lease_token,lease_until,lease_until_ms,inline)
		SELECT ?,?,?,?,?,?,?,0,?,?,?,'running',?,?,1,?,?,?,?,1
		WHERE NOT EXISTS (SELECT 1 FROM build_queue
			WHERE repository_key=? AND commit_sha=? AND status IN ('queued','running','blocked'))
		RETURNING id`,
		eventID, request.RepositoryURL, repositoryKey(request.RepositoryURL), request.Ref, request.Commit,
		request.EventType, request.Trigger, request.RebuildReason, request.Promotion, request.PromotedRun, nowText, nowText, holder, token,
		leaseUntil.Format(time.RFC3339Nano), leaseUntil.UnixMilli(), repositoryKey(request.RepositoryURL), request.Commit)
	job := BuildJob{Request: request, Attempts: 1, WorkerID: holder, LeaseToken: token}
	job.Request.EventID = eventID
	err = row.Scan(&job.ID)
	if err == nil {
		return job, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return BuildJob{}, fmt.Errorf("start build: %w", err)
	}
	active, found, err := s.ActiveBuild(ctx, request.RepositoryURL, request.Commit)
	if err != nil {
		return BuildJob{}, err
	}
	if !found {
		// It finished between the two statements; the caller may try again.
		return BuildJob{}, fmt.Errorf("%w; it has just finished, so try again", ErrBuildActive)
	}
	who := "started by " + active.Trigger
	if active.Inline {
		who = "started by another run command"
	} else if active.Status == "running" {
		who += ", building on a worker"
	}
	return BuildJob{}, fmt.Errorf("%w: it is %s (%s)", ErrBuildActive, active.Status, who)
}

// ActiveBuild returns the job holding a commit's build slot, if any.
func (s *Store) ActiveBuild(ctx context.Context, repositoryURL, commit string) (ActiveBuild, bool, error) {
	var active ActiveBuild
	var inline int
	err := s.db.QueryRowContext(ctx, `SELECT id,status,trigger_source,inline FROM build_queue
		WHERE repository_key=? AND commit_sha=? AND status IN ('queued','running','blocked')
		ORDER BY id LIMIT 1`, repositoryKey(repositoryURL), commit).Scan(&active.ID, &active.Status, &active.Trigger, &inline)
	if errors.Is(err, sql.ErrNoRows) {
		return ActiveBuild{}, false, nil
	}
	if err != nil {
		return ActiveBuild{}, false, fmt.Errorf("find the active build of %q commit %q: %w", repositoryURL, commit, err)
	}
	active.Inline = inline != 0
	return active, true, nil
}

func (s *Store) RenewBuildLease(ctx context.Context, job BuildJob, lease time.Duration) (bool, bool, error) {
	if lease <= 0 {
		return false, false, fmt.Errorf("lease duration must be positive")
	}
	leaseUntil := time.Now().UTC().Add(lease)
	row := s.db.QueryRowContext(ctx, `UPDATE build_queue SET
		lease_until=CASE WHEN cancel_requested=1 THEN lease_until ELSE ? END,
		lease_until_ms=CASE WHEN cancel_requested=1 THEN lease_until_ms ELSE ? END
		WHERE id=? AND status='running' AND worker_id=? AND lease_token=?
		RETURNING cancel_requested`,
		leaseUntil.Format(time.RFC3339Nano), leaseUntil.UnixMilli(), job.ID, job.WorkerID, job.LeaseToken)
	var cancelRequested int
	if err := row.Scan(&cancelRequested); errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	} else if err != nil {
		return false, false, fmt.Errorf("renew build queue lease for job %d: %w", job.ID, err)
	}
	return true, cancelRequested != 0, nil
}

func (s *Store) CompleteBuildJob(ctx context.Context, job BuildJob, runErr error) error {
	status := "succeeded"
	message := ""
	if runErr != nil {
		status = "failed"
		message = runErr.Error()
	}
	result, err := s.db.ExecContext(ctx, `UPDATE build_queue SET
		status=CASE WHEN cancel_requested=1 THEN 'cancelled' ELSE ? END,
		finished_at=?,last_error=CASE WHEN cancel_requested=1 THEN 'cancelled by request' ELSE ? END,
		worker_id='',lease_token='',lease_until='',lease_until_ms=0,cancel_requested=0
		WHERE id=? AND status='running' AND worker_id=? AND lease_token=?`,
		status, time.Now().UTC().Format(time.RFC3339Nano), message, job.ID, job.WorkerID, job.LeaseToken)
	if err != nil {
		return fmt.Errorf("complete build queue job %d: %w", job.ID, err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check completion of build queue job %d: %w", job.ID, err)
	}
	if updated != 1 {
		return fmt.Errorf("build queue lease for job %d is no longer owned by worker %q", job.ID, job.WorkerID)
	}
	return nil
}

// BlockBuildJob holds a claimed job that could not start. Blocked jobs are never
// claimed until RetryBlockedBuilds queues them again, and the claim does not
// count as an attempt.
func (s *Store) BlockBuildJob(ctx context.Context, job BuildJob, reason error) error {
	kind, subject := build.ClassifyBlocked(reason)
	result, err := s.db.ExecContext(ctx, `UPDATE build_queue SET
		status=CASE WHEN cancel_requested=1 THEN 'cancelled' ELSE 'blocked' END,
		last_error=CASE WHEN cancel_requested=1 THEN 'cancelled by request' ELSE ? END,
		blocked_kind=?,blocked_subject=?,
		finished_at=?,started_at='',attempts=attempts-1,
		worker_id='',lease_token='',lease_until='',lease_until_ms=0,cancel_requested=0
		WHERE id=? AND status='running' AND worker_id=? AND lease_token=?`,
		reason.Error(), kind, subject, time.Now().UTC().Format(time.RFC3339Nano), job.ID, job.WorkerID, job.LeaseToken)
	if err != nil {
		return fmt.Errorf("block build queue job %d: %w", job.ID, err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check blocking of build queue job %d: %w", job.ID, err)
	}
	if updated != 1 {
		return fmt.Errorf("build queue lease for job %d is no longer owned by worker %q", job.ID, job.WorkerID)
	}
	return nil
}

func (s *Store) BlockedBuilds(ctx context.Context) ([]build.BlockedBuild, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT repository_url,commit_sha,blocked_kind,blocked_subject,last_error,finished_at
		FROM build_queue WHERE status='blocked' ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list blocked builds: %w", err)
	}
	defer rows.Close()
	blocked := make([]build.BlockedBuild, 0)
	for rows.Next() {
		var item build.BlockedBuild
		var blockedAt string
		if err := rows.Scan(&item.RepositoryURL, &item.Commit, &item.Kind, &item.Subject, &item.Reason, &blockedAt); err != nil {
			return nil, fmt.Errorf("read blocked build: %w", err)
		}
		if item.BlockedAt, err = time.Parse(time.RFC3339Nano, blockedAt); err != nil {
			return nil, fmt.Errorf("parse blocked build time %q: %w", blockedAt, err)
		}
		item.Explain()
		blocked = append(blocked, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate blocked builds: %w", err)
	}
	return blocked, nil
}

// RetryBlockedBuild queues one blocked build again and reports whether it was
// still blocked.
func (s *Store) RetryBlockedBuild(ctx context.Context, repositoryURL, commit string) (bool, error) {
	// created_at restarts so time spent blocked is not reported as queue wait.
	result, err := s.db.ExecContext(ctx, `UPDATE build_queue SET status='queued',
		created_at=?,finished_at='',last_error=''
		WHERE status='blocked' AND repository_key=? AND commit_sha=?`,
		time.Now().UTC().Format(time.RFC3339Nano), repositoryKey(repositoryURL), commit)
	if err != nil {
		return false, fmt.Errorf("retry blocked build: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("check retry of blocked build: %w", err)
	}
	return updated > 0, nil
}

// DismissBlockedBuild cancels one blocked build and reports whether it was
// still blocked.
func (s *Store) DismissBlockedBuild(ctx context.Context, repositoryURL, commit string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE build_queue SET status='cancelled',
		finished_at=?,last_error='dismissed while blocked'
		WHERE status='blocked' AND repository_key=? AND commit_sha=?`,
		time.Now().UTC().Format(time.RFC3339Nano), repositoryKey(repositoryURL), commit)
	if err != nil {
		return false, fmt.Errorf("dismiss blocked build: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("check dismissal of blocked build: %w", err)
	}
	return updated > 0, nil
}

func (s *Store) ReleaseBuildJob(ctx context.Context, job BuildJob) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	result, err := s.db.ExecContext(ctx, `UPDATE build_queue SET
		status=CASE WHEN cancel_requested=1 THEN 'cancelled' ELSE 'queued' END,
		finished_at=CASE WHEN cancel_requested=1 THEN ? ELSE '' END,
		last_error=CASE WHEN cancel_requested=1 THEN 'cancelled by request' ELSE last_error END,
		worker_id='',lease_token='',lease_until='',lease_until_ms=0,cancel_requested=0
		WHERE id=? AND status='running' AND worker_id=? AND lease_token=?`,
		now, job.ID, job.WorkerID, job.LeaseToken)
	if err != nil {
		return fmt.Errorf("release build queue job %d: %w", job.ID, err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check release of build queue job %d: %w", job.ID, err)
	}
	if updated != 1 {
		return fmt.Errorf("build queue lease for job %d is no longer owned by worker %q", job.ID, job.WorkerID)
	}
	return nil
}

func (s *Store) BuildQueueStats(ctx context.Context) (build.QueueStats, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT status,COUNT(*) FROM build_queue GROUP BY status`)
	if err != nil {
		return build.QueueStats{}, fmt.Errorf("read build queue statistics: %w", err)
	}
	defer rows.Close()
	var stats build.QueueStats
	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err != nil {
			return build.QueueStats{}, fmt.Errorf("read build queue statistic: %w", err)
		}
		switch status {
		case "queued":
			stats.Queued = count
		case "running":
			stats.Running = count
		case "blocked":
			stats.Blocked = count
		case "succeeded":
			stats.Succeeded = count
		case "failed":
			stats.Failed = count
		case "cancelled":
			stats.Cancelled = count
		}
	}
	if err := rows.Err(); err != nil {
		return build.QueueStats{}, fmt.Errorf("iterate build queue statistics: %w", err)
	}
	return stats, nil
}

func (s *Store) UpdateWorkerHealth(ctx context.Context, workerID, status, detail string) error {
	if workerID == "" {
		return fmt.Errorf("worker ID is required")
	}
	switch status {
	case build.WorkerStateStarting, build.WorkerStateReady,
		build.WorkerStateUnavailable, build.WorkerStateStopped:
	default:
		return fmt.Errorf("invalid worker health status %q", status)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO worker_health (worker_id,status,detail,last_seen_at)
		VALUES (?,?,?,?)
		ON CONFLICT(worker_id) DO UPDATE SET status=excluded.status,
		detail=excluded.detail,last_seen_at=excluded.last_seen_at`,
		workerID, status, detail, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("update health for build worker %q: %w", workerID, err)
	}
	return nil
}

func (s *Store) WorkerStatuses(ctx context.Context, since time.Time) ([]build.WorkerHealth, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT worker_id,status,detail,last_seen_at FROM worker_health
		WHERE julianday(last_seen_at) >= julianday(?) ORDER BY worker_id`,
		since.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, fmt.Errorf("read build worker health: %w", err)
	}
	defer rows.Close()
	workers := make([]build.WorkerHealth, 0)
	now := time.Now().UTC()
	for rows.Next() {
		var worker build.WorkerHealth
		var lastSeen string
		if err := rows.Scan(&worker.WorkerID, &worker.Status, &worker.Detail, &lastSeen); err != nil {
			return nil, fmt.Errorf("read build worker health: %w", err)
		}
		worker.LastSeenAt, err = time.Parse(time.RFC3339Nano, lastSeen)
		if err != nil {
			return nil, fmt.Errorf("parse worker %q health timestamp %q: %w", worker.WorkerID, lastSeen, err)
		}
		worker.LastSeenAt = worker.LastSeenAt.UTC()
		worker.Reporting = worker.Status != build.WorkerStateStopped &&
			now.Sub(worker.LastSeenAt) <= build.WorkerHealthStaleAfter
		workers = append(workers, worker)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate build worker health: %w", err)
	}
	return workers, nil
}

func (s *Store) BuildOperationalStats(ctx context.Context, since time.Time) (build.OperationalStats, error) {
	stats, err := s.BuildQueueStats(ctx)
	if err != nil {
		return build.OperationalStats{}, err
	}
	result := build.OperationalStats{
		WindowStart:       since.UTC(),
		Queue:             stats,
		BuildStartsByHour: []build.BuildStartBucket{},
	}
	result.Workers, err = s.WorkerStatuses(ctx, time.Now().UTC().Add(-build.WorkerHealthHistory))
	if err != nil {
		return build.OperationalStats{}, err
	}
	result.Components, err = s.componentOverview(ctx, result.Workers)
	if err != nil {
		return build.OperationalStats{}, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT started_at FROM runs
		WHERE julianday(started_at) >= julianday(?)`,
		since.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return build.OperationalStats{}, fmt.Errorf("read build start trends: %w", err)
	}
	defer rows.Close()
	buckets := make(map[[2]int]int)
	for rows.Next() {
		var startedText string
		if err := rows.Scan(&startedText); err != nil {
			return build.OperationalStats{}, fmt.Errorf("read build start trend: %w", err)
		}
		started, err := time.Parse(time.RFC3339Nano, startedText)
		if err != nil {
			return build.OperationalStats{}, fmt.Errorf("parse build start time %q: %w", startedText, err)
		}
		started = started.UTC()
		key := [2]int{int(started.Weekday()), started.Hour()}
		buckets[key]++
	}
	if err := rows.Err(); err != nil {
		return build.OperationalStats{}, fmt.Errorf("iterate build start trends: %w", err)
	}
	if err := rows.Close(); err != nil {
		return build.OperationalStats{}, fmt.Errorf("close build start trend rows: %w", err)
	}

	rows, err = s.db.QueryContext(ctx, `SELECT started_at,created_at FROM build_queue
		WHERE started_at != '' AND julianday(started_at) >= julianday(?)`,
		since.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return build.OperationalStats{}, fmt.Errorf("read build queue wait samples: %w", err)
	}
	defer rows.Close()
	var totalQueueTime time.Duration
	for rows.Next() {
		var startedText, createdText string
		if err := rows.Scan(&startedText, &createdText); err != nil {
			return build.OperationalStats{}, fmt.Errorf("read build queue wait sample: %w", err)
		}
		started, err := time.Parse(time.RFC3339Nano, startedText)
		if err != nil {
			return build.OperationalStats{}, fmt.Errorf("parse build start time %q: %w", startedText, err)
		}
		created, err := time.Parse(time.RFC3339Nano, createdText)
		if err != nil {
			return build.OperationalStats{}, fmt.Errorf("parse build queue time %q: %w", createdText, err)
		}
		wait := started.Sub(created)
		if wait >= 0 {
			totalQueueTime += wait
			result.QueueWaitSamples++
		}
	}
	if err := rows.Err(); err != nil {
		return build.OperationalStats{}, fmt.Errorf("iterate build queue wait samples: %w", err)
	}
	for weekday := 0; weekday < 7; weekday++ {
		for hour := 0; hour < 24; hour++ {
			if count := buckets[[2]int{weekday, hour}]; count > 0 {
				result.BuildStartsByHour = append(result.BuildStartsByHour, build.BuildStartBucket{
					Weekday: time.Weekday(weekday).String(),
					Hour:    hour,
					Count:   count,
				})
			}
		}
	}
	if result.QueueWaitSamples > 0 {
		result.AverageQueueTimeSeconds = totalQueueTime.Seconds() / float64(result.QueueWaitSamples)
	}
	if err := rows.Close(); err != nil {
		return build.OperationalStats{}, fmt.Errorf("close build queue wait sample rows: %w", err)
	}
	result.Events, err = s.RecentEvents(ctx, 10)
	if err != nil {
		return build.OperationalStats{}, err
	}
	return result, nil
}

func (s *Store) CancelBuilds(ctx context.Context) (int, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	queued, err := s.db.ExecContext(ctx, `UPDATE build_queue SET status='cancelled',
		finished_at=?,last_error='cancelled by request' WHERE status IN ('queued','blocked')`, now)
	if err != nil {
		return 0, fmt.Errorf("cancel queued builds: %w", err)
	}
	queuedCount, err := queued.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count cancelled queued builds: %w", err)
	}
	running, err := s.db.ExecContext(ctx, `UPDATE build_queue SET cancel_requested=1,
		last_error='cancellation requested' WHERE status='running' AND cancel_requested=0`)
	if err != nil {
		return int(queuedCount), fmt.Errorf("request cancellation for running builds: %w", err)
	}
	runningCount, err := running.RowsAffected()
	if err != nil {
		return int(queuedCount), fmt.Errorf("count running build cancellations: %w", err)
	}
	return int(queuedCount + runningCount), nil
}

func queueID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}
