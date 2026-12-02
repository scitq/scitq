package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	_ "github.com/lib/pq" // PostgreSQL driver
	pb "github.com/scitq/scitq/gen/taskqueuepb"
	"github.com/scitq/scitq/server/providers"
	ws "github.com/scitq/scitq/server/websocket"
	"google.golang.org/protobuf/proto"
)

// Job represents a task to be executed.
type Job struct {
	JobID         int32
	WorkerID      int32
	WorkerName    string
	ProviderID    int32
	ProviderName  string
	Region        string
	Flavor        string
	// HasGPU is the recruited flavor's has_gpu signal (looked up from
	// the flavor catalog at job-creation time). The provider's Create
	// uses it to swap to the operator's `gpu_image` config when set.
	// false for CPU-only flavors and when the catalog row is missing.
	HasGPU        bool
	// Per-recruiter cloud image overrides (NULL when the deploy came
	// from CreateWorker without a recruiter hint, or when the
	// recruiter row left both columns NULL). Format is
	// provider-specific. Precedence at provider Create:
	// gpu_image (if HasGPU) > image > scitq.yaml default.
	Image         *string
	GPUImage      *string
	// Per-recruiter swapfile sizing override (see Recruiter.swap_proportion).
	// NULL = provider.Create falls back to cfg.Scitq.SwapProportion.
	// Carried through so the provider's cloud-init can bake the right
	// `-swap` value into the worker's install command.
	SwapProportion *float32
	// Per-recruiter extra block storage (see Recruiter.extra_storage_gb /
	// extra_storage_type). NULL / 0 = no extra volume. OVH only for now;
	// the Azure provider returns an error when ExtraStorageGB > 0.
	ExtraStorageGB   *int32
	ExtraStorageType *string
	Action        rune // "C", "D", "R"
	Retry         int
	Timeout       time.Duration
	FromRecruiter bool
}

// Start initializes the job queue.
func (s *taskQueueServer) startJobQueue() {
	s.semaphore = make(chan struct{}, defaultJobConcurrency)
	s.activeJobs = sync.Map{}
}

// AddJob adds a new job and processes it immediately.
func (s *taskQueueServer) addJob(job Job) {
	ctx, cancel := context.WithCancel(context.Background())
	s.activeJobs.Store(job.JobID, cancel)
	go func() {
		defer s.activeJobs.Delete(job.JobID)
		s.processJobWithTimeout(ctx, job)
	}()
}

// processJobWithTimeout processes the job with a timeout.
func (s *taskQueueServer) processJobWithTimeout(ctx context.Context, job Job) {
	// Acquire a slot in the semaphore
	s.semaphore <- struct{}{}
	defer func() { <-s.semaphore }()

	// Update job status to running
	if err := s.updateJobStatus(job.JobID, "R"); err != nil {
		log.Printf("⚠️ Failed to update job status to running: %v", err)
	}
	s.appendJobLog(job.JobID, "attempt started: %s %s on %s/%s (%d retries left)",
		jobActionName(job.Action), job.WorkerName, job.ProviderName, job.Region, job.Retry)

	// Create a context with a timeout
	ctx, cancel := context.WithTimeout(ctx, job.Timeout)
	defer cancel()

	// Channel to receive the result or timeout
	done := make(chan error, 1)

	// Goroutine to execute the job
	go func() {
		done <- s.processJob(job)
	}()

	select {
	case <-ctx.Done():
		if ctx.Err() == context.Canceled {
			log.Printf("🛑 Job %d cancelled", job.JobID)
			if err := s.updateJobStatus(job.JobID, "X"); err != nil {
				log.Printf("⚠️ Failed to update job status to cancelled: %v", err)
			}
		} else {
			log.Printf("⚠️ Job %d timed out", job.JobID)
			s.appendJobLog(job.JobID, "attempt timed out after %s", job.Timeout)
			s.failJob(job.JobID, ctx.Err())
			if job.Retry > 0 {
				job.Retry--
				s.addJob(job) // Retry job
			}
		}
	case err := <-done:
		if err != nil {
			log.Printf("⚠️ Failed to process job %d: %v", job.JobID, err)
			class := classifyProviderError(err)
			s.appendJobLog(job.JobID, "attempt failed [%s]: %v", class, err)

			// Sentinel errors with side-effects (quota / blacklist
			// learning) are handled first; they're always non-retryable.
			switch {
			case errors.Is(err, providers.ErrInstanceLimitReached):
				log.Printf("🚫 Job %d: instance limit reached for %s/%s — not retrying", job.JobID, job.Region, job.ProviderName)
				s.qm.RegisterInstanceLimit(s.db, job.Region, job.ProviderName)
				s.failJobWithClass(job.JobID, class, err)
			case errors.Is(err, providers.ErrUnsupportedFlavor):
				log.Printf("🚫 Job %d: flavor %s unsupported in %s/%s — blacklisting, not retrying", job.JobID, job.Flavor, job.Region, job.ProviderName)
				// In-memory blacklist (covers the rest of this server's
				// lifetime).
				s.qm.BlacklistFlavor(job.Region, job.ProviderName, job.Flavor)
				// Persist so the decision survives a restart. Provider
				// returning ErrUnsupportedFlavor is the one signal we
				// can confidently auto-disable on — Azure won't change
				// its mind on a "VM size unavailable in this region"
				// answer. Operator can re-enable via
				// `scitq flavor enable` if they want to retry.
				s.persistFlavorBlacklist(job.WorkerID, job.ProviderName, job.Region, job.Flavor)
				s.failJobWithClass(job.JobID, class, err)
			case isNonRetryable(class):
				// 2026-05-05 incident: auth errors persist until the
				// operator rotates credentials. Retrying just floods
				// the log and the job table with identical failures
				// for hours. Mark F immediately so the UI banner +
				// `scitq job list` light up within seconds.
				log.Printf("🚫 Job %d: %s error is non-retryable (%s) — marking F immediately", job.JobID, class, err.Error())
				s.failJobWithClass(job.JobID, class, err)
			case job.Retry > 0:
				// Persist the attempt's error on the job row so the UI
				// / CLI can show *why* it's retrying, without waiting
				// for the full retry budget to burn. Same columns as
				// the final-failure path — status stays R.
				s.recordJobAttemptError(job.JobID, class, err)
				job.Retry--
				s.addJob(job) // Retry job
			default:
				s.failJobWithClass(job.JobID, class, err)
			}
		} else {
			s.appendJobLog(job.JobID, "succeeded")
			if err := s.updateJobStatus(job.JobID, "S"); err != nil {
				log.Printf("⚠️ Failed to update job status to success: %v", err)
			} else {
				log.Printf("✅ Job %d completed successfully", job.JobID)
			}
		}
	}
}

func jobActionName(action rune) string {
	switch action {
	case 'C':
		return "create"
	case 'D':
		return "delete"
	case 'R':
		return "restart"
	}
	return string(action)
}

// failJob is the convenience form for cases where we don't yet know
// the class; it classifies the error and delegates.
func (s *taskQueueServer) failJob(jobID int32, err error) {
	s.failJobWithClass(jobID, classifyProviderError(err), err)
}

// failJobWithClass marks a job F and persists the provider error class
// + raw message so the UI / CLI / banner can surface them. errMsg is
// truncated to 4 KiB to keep the column from growing unbounded on
// very chatty providers.
func (s *taskQueueServer) failJobWithClass(jobID int32, class string, err error) {
	const maxLen = 4096
	msg := ""
	if err != nil {
		msg = err.Error()
		if len(msg) > maxLen {
			msg = msg[:maxLen] + "...[truncated]"
		}
	}
	if _, dbErr := s.db.Exec(`
		UPDATE job
		   SET status        = 'F',
		       modified_at   = NOW(),
		       error_class   = NULLIF($2, ''),
		       error_message = NULLIF($3, '')
		 WHERE job_id = $1
	`, jobID, class, msg); dbErr != nil {
		log.Printf("⚠️ Failed to update job %d to F (class=%q): %v", jobID, class, dbErr)
		return
	}
	// Mirror the WS notification updateJobStatus emits — same field
	// names and types so the UI's existing job.updated handler can pick
	// up errorClass / errorMessage as optional extras without needing
	// to know about a second message shape.
	failed := "F"
	ws.EmitWS("job", jobID, "updated", struct {
		JobId        int32     `json:"jobId"`
		Status       *string   `json:"status,omitempty"`
		ErrorClass   *string   `json:"errorClass,omitempty"`
		ErrorMessage *string   `json:"errorMessage,omitempty"`
		ModifiedAt   time.Time `json:"modifiedAt"`
	}{
		JobId:        jobID,
		Status:       &failed,
		ErrorClass:   nullIfEmpty(class),
		ErrorMessage: nullIfEmpty(msg),
		ModifiedAt:   time.Now(),
	})
}

func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// recordJobAttemptError persists the last-attempt error on the job row
// while retries are still in flight (status stays R). Same columns
// failJobWithClass writes on final F — reused so the UI/CLI display
// path is identical: whatever's shown after a full failure is what
// gets shown mid-retry, with the difference being the status letter.
// Best-effort: any DB error is logged and swallowed — we'd rather the
// retry loop keep spinning than have the whole worker deployment die
// because we couldn't stamp an error message.
func (s *taskQueueServer) recordJobAttemptError(jobID int32, class string, err error) {
	const maxLen = 4096
	msg := ""
	if err != nil {
		msg = err.Error()
		if len(msg) > maxLen {
			msg = msg[:maxLen] + "...[truncated]"
		}
	}
	if _, dbErr := s.db.Exec(`
		UPDATE job
		   SET error_class   = NULLIF($2, ''),
		       error_message = NULLIF($3, ''),
		       modified_at   = NOW()
		 WHERE job_id = $1
	`, jobID, class, msg); dbErr != nil {
		log.Printf("⚠️ Failed to record attempt error on job %d (class=%q): %v", jobID, class, dbErr)
		return
	}
	// Mirror the same WS shape failJobWithClass uses so the UI's
	// job.updated handler picks these up without needing a new event
	// type. Status is omitted (it stays R); the operator sees the
	// last-attempt error appear on a row that's still spinning.
	ws.EmitWS("job", jobID, "updated", struct {
		JobId        int32     `json:"jobId"`
		ErrorClass   *string   `json:"errorClass,omitempty"`
		ErrorMessage *string   `json:"errorMessage,omitempty"`
		ModifiedAt   time.Time `json:"modifiedAt"`
	}{
		JobId:        jobID,
		ErrorClass:   nullIfEmpty(class),
		ErrorMessage: nullIfEmpty(msg),
		ModifiedAt:   time.Now(),
	})
}

// persistFlavorBlacklist sets flavor_region.available=false for a
// (provider, region, flavor) that the cloud provider has hard-rejected
// (ErrUnsupportedFlavor). Reuses the same column the operator's
// `scitq flavor disable` flips, so re-enabling is the same one-line
// CLI. Best-effort: any DB error is logged but doesn't block the job
// failure path. See specs/recruitment-followups for the rationale —
// this is the *only* error class we auto-blacklist on, by design.
//
// providerName is the canonical "providerName.configName" form (e.g.
// "azure.primary") that's stored on the Job struct.
func (s *taskQueueServer) persistFlavorBlacklist(workerID int32, providerName, region, flavorName string) {
	parts := strings.SplitN(providerName, ".", 2)
	if len(parts) != 2 {
		log.Printf("⚠️ persistFlavorBlacklist: unexpected provider name %q (want providerName.configName)", providerName)
		return
	}
	pName, cName := parts[0], parts[1]

	res, err := s.db.Exec(`
		UPDATE flavor_region
		   SET available = false
		 WHERE flavor_id IN (
		       SELECT f.flavor_id FROM flavor f
		       JOIN provider p ON f.provider_id = p.provider_id
		        WHERE f.flavor_name = $1
		          AND p.provider_name = $2
		          AND p.config_name   = $3
		 )
		   AND region_id IN (
		       SELECT r.region_id FROM region r
		       JOIN provider p ON r.provider_id = p.provider_id
		        WHERE r.region_name = $4
		          AND p.provider_name = $2
		          AND p.config_name   = $3
		 )
		   AND available = true
	`, flavorName, pName, cName, region)
	if err != nil {
		log.Printf("⚠️ persistFlavorBlacklist: %s in %s/%s: %v", flavorName, providerName, region, err)
		return
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		// Already disabled (or row absent). Nothing to do.
		return
	}
	log.Printf("🚫 Auto-disabled flavor %s in %s/%s (%d row(s) — provider rejected as unsupported)",
		flavorName, providerName, region, n)
	// Audit-trail event tied to the worker that surfaced the rejection.
	// 'I' level: the recruiter / operator can re-enable the flavor any
	// time, so this isn't an error — it's a *decision* the system made.
	if workerID > 0 {
		if _, evErr := s.db.Exec(`
			INSERT INTO worker_event (worker_id, event_class, level, message, details_json)
			VALUES ($1, 'lifecycle', 'I', $2, $3::jsonb)
		`, workerID,
			fmt.Sprintf("auto-disabled flavor %s in %s/%s (provider rejected as unsupported)", flavorName, providerName, region),
			fmt.Sprintf(`{"flavor":"%s","provider":"%s","region":"%s","reason":"unsupported_flavor","action":"set flavor_region.available=false"}`,
				flavorName, providerName, region)); evErr != nil {
			log.Printf("⚠️ persistFlavorBlacklist: failed to record audit event for worker %d: %v", workerID, evErr)
		}
	}
}

// processJob executes the job and updates the database.
func (s *taskQueueServer) processJob(job Job) error {

	// Implement job processing logic here (create, delete, restart)
	switch job.Action {
	case 'C': // Create
		// Create the worker
		var image, gpuImage string
		if job.Image != nil {
			image = *job.Image
		}
		if job.GPUImage != nil {
			gpuImage = *job.GPUImage
		}
		res, err := s.providers[job.ProviderID].Create(providers.CreateParams{
			WorkerName:       job.WorkerName,
			Flavor:           job.Flavor,
			Location:         job.Region,
			HasGPU:           job.HasGPU,
			Image:            image,
			GPUImage:         gpuImage,
			JobID:            job.JobID,
			SwapProportion:   job.SwapProportion,
			ExtraStorageGB:   job.ExtraStorageGB,
			ExtraStorageType: job.ExtraStorageType,
			Log: func(format string, args ...any) {
				s.appendJobLog(job.JobID, format, args...)
			},
		})
		if err != nil {
			return fmt.Errorf("failed to create worker %s: %w", job.WorkerName, err)
		}
		// Stash both IP and the extra volume handle on the worker row.
		// The volume_id is what the delete path and the orphan-volume
		// janitor use to detach/destroy, so we must persist it even if
		// the IP update fails (missing it is a cost leak).
		if res.ExtraVolumeID != "" {
			if _, err := s.db.Exec(
				"UPDATE worker SET extra_storage_volume_id=$1 WHERE worker_id=$2",
				res.ExtraVolumeID, job.WorkerID); err != nil {
				log.Printf("⚠️ failed to persist extra_storage_volume_id for worker %s: %v", job.WorkerName, err)
			}
		}
		_, err = s.db.Exec("UPDATE worker SET ipv4=$1, status='I' WHERE worker_id=$2 AND deleted_at IS NULL", res.IP, job.WorkerID)
		if err != nil {
			return fmt.Errorf("worker created but db update failed %s: %v", job.WorkerName, err)
		}
	case 'D': // Delete
		// Cancel any pending 'C' jobs for the same worker
		s.activeJobs.Range(func(key, value interface{}) bool {
			cancelFunc, ok := value.(context.CancelFunc)
			if !ok {
				return true
			}
			jobID, ok := key.(int32)
			if !ok {
				return true
			}
			// We need to find the job details for this jobID to check WorkerID and Action
			// Since we don't have direct access here, let's assume we have a method to get job details by jobID:
			// For this example, assume s.getJobByID(jobID) returns (Job, bool)
			if pendingJob, found := s.getJobByID(jobID); found {
				if pendingJob.WorkerID == job.WorkerID && pendingJob.Action == 'C' {
					log.Printf("🛑 Cancelling creation job %d for worker %d", jobID, job.WorkerID)
					cancelFunc()
					// Mark the job as cancelled in DB
					if err := s.updateJobStatus(jobID, "X"); err != nil {
						log.Printf("⚠️ Failed to mark job %d as cancelled: %v", jobID, err)
					}
				}
			}
			return true
		})

		// Delete the worker
		log.Printf("🗑️ Deleting worker %s : %s", job.WorkerName, job.Region)

		provider := s.providers[job.ProviderID]
		if provider == nil {
			return fmt.Errorf("provider %d not found for worker %s", job.ProviderID, job.WorkerName)
		}

		err := provider.Delete(job.WorkerName, job.Region)
		if err != nil {
			// Delete failed — check if the instance is actually gone at provider level
			instances, listErr := provider.List(job.Region)
			if listErr == nil {
				if _, stillExists := instances[job.WorkerName]; !stillExists {
					log.Printf("♻️ worker %s delete returned error but instance is gone at provider level, proceeding", job.WorkerName)
					err = nil // instance is gone, proceed with DB cleanup
				}
			}
			if err != nil {
				return fmt.Errorf("failed to delete worker %s: %v", job.WorkerName, err)
			}
		}
		// Provider undeploy succeeded, now finalize deletion in DB via server.DeleteWorker with undeployed=true
		if _, derr := s.DeleteWorker(context.Background(), &pb.WorkerDeletion{WorkerId: job.WorkerID, Undeployed: proto.Bool(true)}); derr != nil {
			return fmt.Errorf("provider undeployed worker %d but DB deletion failed: %v", job.WorkerID, derr)
		}
	case 'R': // Restart
		return s.providers[job.ProviderID].Restart(job.WorkerName, job.Region)
	default:
		return fmt.Errorf("unknown action: %c", job.Action)
	}
	return nil
}

// jobLogAppend is the SQL expression that appends the text parameter $n to
// job.log as a new timestamped line.
func jobLogAppend(n int) string {
	return `COALESCE(log, '') || CASE WHEN COALESCE(log, '') = '' THEN '' ELSE E'\n' END ||
	        TO_CHAR(NOW() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') || ' ' || $` + itoa(n)
}

// appendJobLog adds a timestamped line to the job's log and sends the log
// to the UI.
func (s *taskQueueServer) appendJobLog(jobID int32, format string, args ...any) {
	var full string
	if err := s.db.QueryRow(`UPDATE job SET log = `+jobLogAppend(2)+`, modified_at = NOW() WHERE job_id = $1 RETURNING log`,
		jobID, fmt.Sprintf(format, args...)).Scan(&full); err != nil {
		log.Printf("⚠️ Failed to append to the log of job %d: %v", jobID, err)
		return
	}
	ws.EmitWS("job", jobID, "updated", struct {
		JobId      int32     `json:"jobId"`
		Log        string    `json:"log"`
		ModifiedAt time.Time `json:"modifiedAt"`
	}{JobId: jobID, Log: full, ModifiedAt: time.Now()})
}

// updateJobStatus updates the job status in the database.
func (s *taskQueueServer) updateJobStatus(jobID int32, status string) error {
	_, err := s.db.Exec("UPDATE job SET status=$1,modified_at=NOW() WHERE job_id=$2", status, jobID)

	// Emit a normalized job.updated event, now including modifiedAt
	ws.EmitWS("job", jobID, "updated", struct {
		JobId      int32     `json:"jobId"`
		Status     *string   `json:"status,omitempty"`
		ModifiedAt time.Time `json:"modifiedAt"`
	}{
		JobId:      jobID,
		Status:     &status,
		ModifiedAt: time.Now(),
	})

	return err
}
