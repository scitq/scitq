package server

import (
	"bufio"
	"errors"

	// "container/list"
	"context"
	"crypto/tls"
	"database/sql"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/scitq/scitq/internal/version"
	"github.com/scitq/scitq/server/config"
	"github.com/scitq/scitq/server/metrics"
	"github.com/scitq/scitq/server/notifications"
	"github.com/scitq/scitq/server/protofilter"
	"github.com/scitq/scitq/server/providers"
	"github.com/scitq/scitq/server/watchdog"
	ws "github.com/scitq/scitq/server/websocket"
	"github.com/scitq/scitq/utils"

	"github.com/scitq/scitq/fetch"

	"github.com/golang-jwt/jwt"
	"github.com/hpcloud/tail"
	"github.com/improbable-eng/grpc-web/go/grpcweb"
	"github.com/lib/pq"
	"github.com/scitq/scitq/server/recruitment"
	"golang.org/x/crypto/bcrypt"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/scitq/scitq/gen/taskqueuepb"
	pb "github.com/scitq/scitq/gen/taskqueuepb"
	"github.com/scitq/scitq/python"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

const defaultJobRetry = 3
const defaultJobTimeout = 10 * time.Minute
const defaultJobConcurrency = 10
const defaultJobQueueSize = 100

//go:embed migrations/*
var embeddedMigrations embed.FS

//go:embed certificates/*
var embeddedCertificates embed.FS

type taskQueueServer struct {
	pb.UnimplementedTaskQueueServer
	logRoot  string
	db       *sql.DB
	cfg      config.Config
	jobQueue chan Job
	//jobWG     sync.WaitGroup
	providers      map[int32]providers.Provider
	providerConfig map[string]config.ProviderConfig
	semaphore      chan struct{} // Semaphore to limit concurrency
	assignTrigger  int32
	qm             recruitment.QuotaManager
	watchdog       *watchdog.Watchdog
	// notifier dispatches user-facing convenience notifications
	// (workflow completion). Nil-safe: dispatcher.Emit no-ops when the
	// pointer is nil, so a config without a notifications block just
	// stays silent.
	notifier       *notifications.Dispatcher

	stopWatchdog      chan struct{}
	done              chan struct{}
	ctx               context.Context
	cancel            context.CancelFunc
	workerStats       *sync.Map
	sslCertificatePEM string
	stats             *StepStatsAgg // In-memory step/workflow stats aggregator
	activeJobs        sync.Map      // jobID -> context.CancelFunc
	rcloneRemotes     *pb.RcloneRemotes
	pythonReady       chan struct{} // closed when Python DSL venv is bootstrapped
	activeLogStreams   sync.Map     // taskID -> chan struct{} (closed when log stream ends)
	lostTaskSeen       sync.Map     // taskID -> time.Time first observed as server-active but absent from the worker's reported known_task_ids (reconciliation debounce)

	// noFitMemos throttles the "worker is attached to a step but no
	// pending task fits its flavor caps" diagnostic in
	// assigntask.go. Key int32 = workerID; value *noFitMemo. Without
	// this the worker_event table would fill up at the assignment
	// loop's tick rate (~2/s) for every misaligned permanent worker.
	// Cleared when the worker successfully picks up a task — see
	// clearNoFitMemo. See maybeWarnNoFit for the throttle policy.
	noFitMemos sync.Map

	// Phase III: server received SIGUSR1 and is draining active admin
	// jobs in preparation for a clean exit. Workers see this on ping
	// (server_upgrade_in_progress) and stop requesting new task slots
	// while the gate is open. New admin operations are refused with
	// FailedPrecondition. See specs/worker_autoupgrade.md.
	gating atomic.Bool
}

type TaskUpdateBroadcast struct {
	TaskId   int32
	Status   string
	WorkerId int32
}

// normalizeURI collapses consecutive `/` runs in a URI's path portion
// while preserving the `://` scheme separator and an empty authority
// (e.g. `file:///path` is left alone). Idempotent. Catches the common
// failure where concatenating `<base>/` with `/<sub>` produces `//`,
// which rclone then treats as a literal key segment.
func normalizeURI(uri string) string {
	idx := strings.Index(uri, "://")
	if idx < 0 {
		return uri
	}
	schemeEnd := idx + 3
	rest := uri[schemeEnd:]
	slash := strings.Index(rest, "/")
	if slash < 0 {
		return uri
	}
	host := rest[:slash]
	path := rest[slash:]
	for strings.Contains(path, "//") {
		path = strings.ReplaceAll(path, "//", "/")
	}
	return uri[:schemeEnd] + host + path
}

func newTaskQueueServer(cfg config.Config, db *sql.DB, logRoot string, ctx context.Context, cancel context.CancelFunc) *taskQueueServer {
	s := &taskQueueServer{
		db:             db,
		cfg:            cfg,
		logRoot:        logRoot,
		jobQueue:       make(chan Job, defaultJobQueueSize),
		semaphore:      make(chan struct{}, defaultJobConcurrency),
		providers:      make(map[int32]providers.Provider),
		providerConfig: make(map[string]config.ProviderConfig),
		assignTrigger:  DefaultAssignTrigger, // buffered, avoids blocking
		stopWatchdog:   make(chan struct{}),
		done:           make(chan struct{}),
		ctx:            ctx,
		cancel:         cancel,
		workerStats:    &sync.Map{},
	}
	var err error
	s.stats, err = NewStepStatsAgg(db)
	if err != nil {
		log.Fatalf("⚠️ Failed to initialize step stats aggregator: %v", err)
	}
	// Notifications dispatcher. Config-driven; an empty config yields
	// a dispatcher with no channels — Emit becomes a no-op. Bad
	// channel entries are logged and skipped rather than blocking
	// startup (see notifications.New).
	s.notifier = notifications.New(cfg.Notifications)
	// Wire the test seam so integration tests can read this server's
	// aggregator + DB handle for the property-parity check. Idempotent
	// overwrite — the last server started this process wins, matching
	// how the other seams behave. See specs/task_transitions.md.
	registerTestStats(s.stats, db)

	// Clear any stale `auth`-class error records on job restart. The
	// Dashboard's "Provider authentication failed" banner triggers off
	// jobs with error_class='auth' modified in the last hour; without
	// this cleanup, that banner sticks around for up to 60 minutes after
	// the operator rotates credentials + restarts scitq — precisely the
	// mitigation flow the banner instructs them to follow. Restart is an
	// implicit "I've fixed the credentials" signal: if creds are still
	// bad, the next attempt re-classifies immediately and the banner
	// reappears with a fresh timestamp. Non-auth error classes (quota,
	// capacity, unsupported_flavor, transient, unknown) are diagnostic
	// history and left untouched.
	if res, err := db.ExecContext(ctx, `
		UPDATE job
		   SET error_class = NULL, error_message = NULL
		 WHERE status = 'F' AND error_class = 'auth'
	`); err != nil {
		log.Printf("⚠️ startup auth-alert clear failed: %v", err)
	} else if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("🔓 Cleared auth-class error on %d stale F job(s) at startup (banner reset)", n)
	}

	// Build rcloneRemotes proto struct once here (cfg.Rclone is now a flat map[name]options)
	remotes := make(map[string]*pb.RcloneRemote)
	for name, opts := range cfg.Rclone {
		remotes[name] = &pb.RcloneRemote{Options: opts}
	}
	s.rcloneRemotes = &pb.RcloneRemotes{Remotes: remotes}

	//go s.assignTasksLoop()
	go s.waitForAssignEvents(s.ctx)

	s.watchdog = watchdog.NewWatchdog(
		time.Duration(cfg.Scitq.IdleTimeout)*time.Second,
		time.Duration(cfg.Scitq.NewWorkerIdleTimeout)*time.Second,
		time.Duration(cfg.Scitq.OfflineTimeout)*time.Second,
		time.Duration(cfg.Scitq.ConsideredLostTimeout)*time.Second,
		10*time.Second, // ticker interval
		func(workerID int32, newStatus string) error {
			_, err := s.UpdateWorkerStatus(context.Background(), &pb.WorkerStatus{WorkerId: workerID, Status: newStatus})
			return err
		},
		func(workerID int32) error {
			_, err := s.DeleteWorker(withSchedulerActor(context.Background(), "idle watchdog"), &pb.WorkerDeletion{WorkerId: workerID})
			return err
		},
		func(workerID int32) (bool, time.Duration) {
			var count int
			var maxDL sql.NullInt32
			err := s.db.QueryRowContext(context.Background(),
				`SELECT COUNT(*), COALESCE(MAX(download_timeout), 0)
					FROM task
					WHERE worker_id=$1 AND status IN ('A','C','D','O')`, workerID).Scan(&count, &maxDL)
			if err != nil {
				log.Printf("⚠️ [watchdog] warmCheck query failed for worker %d: %v", workerID, err)
				return false, 0
			}
			// extra delay = max(config TaskDownloadTimeout, max(download_timeout) among warm tasks)
			extraSec := int32(s.cfg.Scitq.TaskDownloadTimeout)
			if maxDL.Valid && maxDL.Int32 > extraSec {
				extraSec = maxDL.Int32
			}
			if extraSec < 0 {
				extraSec = 0
			}
			return count > 0, time.Duration(extraSec) * time.Second
		},
		func(workerID int32) error {
			return s.reclaimOfflineWorkerTasks(context.Background(), workerID)
		},
		db,
	)

	workers, err := FetchWorkersForWatchdog(context.Background(), s.db)
	if err != nil {
		log.Printf("⚠️ Failed to rebuild watchdog memory: %v", err)
	}
	s.watchdog.RebuildFromWorkers(workers)
	// Re-sync active task counts to close the race window between the initial
	// DB query and RebuildFromWorkers. Any TaskFinished calls that arrived
	// during that gap would have been lost; re-querying the DB now picks up
	// the current state.
	s.watchdog.ResyncActiveTasks(context.Background(), s.db)

	go s.watchdog.Run(s.stopWatchdog)

	// Periodic stats reconciliation (fixes counter drift)
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				s.stats.Reconcile(s.db)
			case <-s.stopWatchdog:
				return
			}
		}
	}()

	// Snapshot dispatch: every 100 ms, if any step's counters have
	// changed, emit a `step-stats` snapshot for each affected workflow.
	// Zero traffic when idle. See specs/task_transitions.md.
	go s.stats.FlushLoop(100*time.Millisecond, s.stopWatchdog)

	// Prometheus /metrics refresh loop. Owned by the server (not the
	// watchdog) because it needs both the DB handle and watchdog memory.
	// See server/metrics/metrics.go for the metric catalog and
	// metrics_refresh.go for the sampling logic.
	go s.runMetricsRefresh(s.stopWatchdog)

	// Rolling retention of worker_stats_history. Skipped entirely when
	// worker_stats_retention_hours is 0 (feature disabled) — the ping
	// handler also checks that knob before writing, so no rows ever
	// accumulate. See lifetime_sweep.go for the sibling workflow-output
	// sweeper.
	if s.cfg.Scitq.WorkerStatsRetentionHours > 0 {
		go s.runWorkerStatsHistorySweep(s.stopWatchdog)
	}

	// Periodic live quality extraction for running tasks
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				s.extractLiveQuality()
			case <-s.stopWatchdog:
				return
			}
		}
	}()

	return s
}

// Shutdown cleanly stops background goroutines launched by taskQueueServer.
// It is safe to call multiple times.
func (s *taskQueueServer) Shutdown() {
	// Wait for async Python bootstrap to finish (prevents temp dir cleanup races)
	if s.pythonReady != nil {
		<-s.pythonReady
	}
	// cancel context-driven loops (recruiter, etc.)
	if s.cancel != nil {
		s.cancel()
	}

	// Stop watchdog loop
	select {
	case <-s.stopWatchdog:
		// already closed
	default:
		close(s.stopWatchdog)
	}
	// Stop other background goroutines (e.g., WS broadcaster, assign events loop when adapted)
	select {
	case <-s.done:
		// already closed
	default:
		close(s.done)
	}
}

// gatingDrainTimeout caps how long the SIGUSR1 gate waits for in-flight
// admin jobs to drain. Past this, lingering jobs are cancelled and the
// server proceeds with the exit. Provider calls (e.g. worker create on
// Azure) that wedge for hours shouldn't block an upgrade indefinitely.
const gatingDrainTimeout = 10 * time.Minute

// gateExit and gateStdout are injectable so tests can verify the
// graceful-drain path without actually terminating the test binary or
// polluting captureOutput-protected stdout. Production sets them to
// os.Exit and os.Stdout in init().
var (
	gateExit   func(int) = os.Exit
	gateStdout io.Writer = os.Stdout
)

// installGracefulGate wires SIGUSR1 to a graceful drain-and-exit. It's
// called once during Serve() startup. The handler is idempotent: a
// second SIGUSR1 while the gate is already open is a no-op (logged).
// See specs/worker_autoupgrade.md (Phase III).
func (s *taskQueueServer) installGracefulGate() {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGUSR1)
	go func() {
		for sig := range sigCh {
			if !s.gating.CompareAndSwap(false, true) {
				log.Printf("ℹ️ Received %s while gate already open; ignoring", sig)
				continue
			}
			log.Printf("🛬 Received %s — entering graceful drain (10 min hard cap)", sig)
			s.runGracefulDrain()
		}
	}()
}

// runGracefulDrain blocks until s.activeJobs is empty or the hard cap
// fires, emits a single JSON status line on stdout, and exits the
// process with code 0. The supervisor (systemd, docker, the launch
// script) is responsible for restarting on the new binary.
func (s *taskQueueServer) runGracefulDrain() {
	started := time.Now()
	deadline := started.Add(gatingDrainTimeout)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		active := s.countActiveJobs()
		if active == 0 {
			break
		}
		now := time.Now()
		if now.After(deadline) {
			log.Printf("⏰ Gate hard timeout (%s) hit with %d in-flight admin jobs; cancelling", gatingDrainTimeout, active)
			s.activeJobs.Range(func(_, value any) bool {
				if cancel, ok := value.(context.CancelFunc); ok {
					cancel()
				}
				return true
			})
			// Brief grace for cancellations to propagate before we
			// exit; the supervisor will pick up the new binary
			// regardless.
			time.Sleep(2 * time.Second)
			break
		}
		<-ticker.C
	}

	drainSeconds := int(time.Since(started).Round(time.Second).Seconds())
	// Single-line JSON on stdout — goes to journald under systemd, to
	// the supervisor's log file otherwise. The shape is intentionally
	// minimal so a downstream parser doesn't need to anticipate
	// optional fields.
	payload, _ := json.Marshal(map[string]any{
		"event":         "server_drained",
		"at":            time.Now().UTC().Format(time.RFC3339),
		"drain_seconds": drainSeconds,
	})
	fmt.Fprintln(gateStdout, string(payload))
	// Exit 75 (EX_TEMPFAIL), not 0 — see the sample server service
	// file (sample_files/scitq.service) which uses `Restart=always`,
	// but operators with `Restart=on-failure` (the convention for
	// many long-running daemons) need a non-zero code to trigger a
	// respawn. Pre-exit JSON line + log line above make the intent
	// unambiguous to journalctl readers.
	log.Printf("🚀 Server drained; exiting with status 75 to trigger supervisor restart.")
	gateExit(75)
}

func (s *taskQueueServer) countActiveJobs() int {
	n := 0
	s.activeJobs.Range(func(_, _ any) bool {
		n++
		return true
	})
	return n
}

// refuseIfGating returns a FailedPrecondition error if the server is
// in the SIGUSR1 drain window, so admin RPCs that would queue a new
// job (worker create/delete, recruiter changes) bail out cleanly.
// Tasks are NOT admin operations and pass through unaffected.
func (s *taskQueueServer) refuseIfGating(operation string) error {
	if s.gating.Load() {
		return status.Errorf(codes.FailedPrecondition, "server is draining for upgrade; %s refused — retry once it has restarted", operation)
	}
	return nil
}

// serverCommit returns the server's full git SHA from the version package.
// Falls back to the short Commit (or empty) when VCS info isn't available
// — happens for `dev` builds without -ldflags. Empty propagates through to
// `unknown` upgrade status, which is the right outcome for an unstamped
// build.
func (s *taskQueueServer) serverCommit() string {
	if vcs, ok := version.ReadVCS(); ok && vcs.Revision != "" {
		return vcs.Revision
	}
	if version.Commit != "" && version.Commit != "none" {
		return version.Commit
	}
	return ""
}

// ServerVersion returns the server's build identity. Cheap unauthenticated
// lookup used by both the worker (in registration) and the CLI (every
// connect) to detect a version mismatch. See specs/worker_autoupgrade.md.
func (s *taskQueueServer) ServerVersion(ctx context.Context, _ *emptypb.Empty) (*pb.ServerVersionResponse, error) {
	resp := &pb.ServerVersionResponse{
		Version:   version.Version,
		Commit:    s.serverCommit(),
		BuildArch: runtime.GOOS + "/" + runtime.GOARCH,
	}
	return resp, nil
}

// RequestWorkerUpgrade flags one or many workers for upgrade. The worker
// reads the resulting column value from its next ping response and acts.
// See specs/worker_autoupgrade.md (Phase II).
//
// Permission model: any authenticated caller. Aligned with `DeleteWorker`
// and `UpdateWorker` (both non-admin-gated). Admin-only would be theater
// here — a non-admin user who wanted to grief could already delete the
// worker, or flip `is_permanent` to bypass any "permanent-only" carve-out.
func (s *taskQueueServer) RequestWorkerUpgrade(ctx context.Context, req *pb.WorkerUpgradeRequest) (*pb.WorkerUpgradeReply, error) {
	var dbValue any
	switch req.Mode {
	case "normal", "emergency":
		dbValue = req.Mode
	case "cancel":
		dbValue = nil
	default:
		return nil, status.Errorf(codes.InvalidArgument, "mode must be one of: normal, emergency, cancel (got %q)", req.Mode)
	}

	if !req.All && len(req.WorkerIds) == 0 {
		return nil, status.Error(codes.InvalidArgument, "either all=true or worker_ids must be set")
	}

	var rows *sql.Rows
	var err error
	if req.All {
		rows, err = s.db.Query(`
			UPDATE worker SET upgrade_requested = $1
			 WHERE deleted_at IS NULL
			   AND (upgrade_requested IS DISTINCT FROM $1)
			RETURNING worker_id
		`, dbValue)
	} else {
		ids := make([]int32, 0, len(req.WorkerIds))
		ids = append(ids, req.WorkerIds...)
		rows, err = s.db.Query(`
			UPDATE worker SET upgrade_requested = $1
			 WHERE deleted_at IS NULL
			   AND worker_id = ANY($2)
			   AND (upgrade_requested IS DISTINCT FROM $1)
			RETURNING worker_id
		`, dbValue, pq.Array(ids))
	}
	if err != nil {
		return nil, fmt.Errorf("failed to update upgrade_requested: %w", err)
	}
	defer rows.Close()

	var affected []int32
	for rows.Next() {
		var id int32
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan affected worker_id: %w", err)
		}
		affected = append(affected, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate affected worker rows: %w", err)
	}

	eventClass := "upgrade_requested"
	if req.Mode == "cancel" {
		eventClass = "upgrade_cancelled"
	}
	for _, id := range affected {
		ws.EmitWS("worker", id, "upgrade_requested", struct {
			WorkerId int32  `json:"workerId"`
			Mode     string `json:"mode"`
		}{WorkerId: id, Mode: req.Mode})
		// Audit-trail event. Best-effort; don't block the RPC on a write failure.
		if _, err := s.db.Exec(`
			INSERT INTO worker_event (worker_id, event_class, level, message)
			VALUES ($1, $2, 'I', $3)
		`, id, eventClass, fmt.Sprintf("operator requested %s upgrade", req.Mode)); err != nil {
			log.Printf("⚠️ Failed to record %s event for worker %d: %v", eventClass, id, err)
		}
	}

	log.Printf("🛠 RequestWorkerUpgrade: mode=%s affected=%d (all=%v ids=%v)", req.Mode, len(affected), req.All, req.WorkerIds)
	return &pb.WorkerUpgradeReply{AffectedWorkerIds: affected}, nil
}

// GetClientUpgradeInfo returns the URLs an authenticated worker should
// curl to fetch a fresh client binary and its checksum. Token is already
// embedded — the worker doesn't need to know it. See
// specs/worker_autoupgrade.md (Phase II).
func (s *taskQueueServer) GetClientUpgradeInfo(ctx context.Context, _ *emptypb.Empty) (*pb.ClientUpgradeInfo, error) {
	host := s.cfg.Scitq.ServerFQDN
	if host == "" {
		return nil, status.Error(codes.FailedPrecondition, "scitq.server_fqdn is not configured")
	}
	var base string
	if s.cfg.Scitq.DisableHTTPS {
		// HTTPS off → plain HTTP. Mirror the listener's fallback in
		// Serve(): honour cfg.Scitq.HTTPPort if set (integration tests
		// reserve two independent free ports), else Port+1 (production).
		httpPort := s.cfg.Scitq.HTTPPort
		if httpPort == 0 {
			httpPort = s.cfg.Scitq.Port + 1
		}
		base = fmt.Sprintf("http://%s:%d", host, httpPort)
	} else {
		port := s.cfg.Scitq.HTTPSPort
		if port == 0 {
			port = 443
		}
		base = fmt.Sprintf("https://%s:%d", host, port)
	}
	tok := s.cfg.Scitq.WorkerToken
	cliBinaryUrl := ""
	cliSha256Url := ""
	cliInstallPath := ""
	if s.cfg.Scitq.CliBinaryPath != "" {
		if _, err := os.Stat(s.cfg.Scitq.CliBinaryPath); err == nil {
			cliBinaryUrl = fmt.Sprintf("%s/scitq-cli?token=%s", base, tok)
			cliSha256Url = fmt.Sprintf("%s/scitq-cli.sha256?token=%s", base, tok)
			cliInstallPath = s.cfg.Scitq.CliBinaryPath
		}
		// If the server's local CLI binary is missing, leave the three CLI
		// fields empty — workers older than this build will ignore them
		// anyway, and the new code path treats empty as "skip CLI refresh".
	}
	return &pb.ClientUpgradeInfo{
		BinaryUrl:          fmt.Sprintf("%s/scitq-client?token=%s", base, tok),
		Sha256Url:          fmt.Sprintf("%s/scitq-client.sha256?token=%s", base, tok),
		InsecureSkipVerify: !s.cfg.Scitq.DisableHTTPS, // matches the cloud-init `curl -k` posture for embedded self-signed certs
		CliBinaryUrl:       cliBinaryUrl,
		CliSha256Url:       cliSha256Url,
		CliInstallPath:     cliInstallPath,
	}, nil
}

func (s *taskQueueServer) SubmitTask(ctx context.Context, req *pb.TaskRequest) (*pb.TaskResponse, error) {
	// Validate command length - long commands require explicit shell definition
	if len(req.Command) > utils.MaxCommandLength && req.Shell == nil {
		return nil, fmt.Errorf("command too long (%d characters) without explicit shell definition. "+
			"Either shorten the command or define an explicit shell using the 'shell' parameter",
			len(req.Command))
	}

	// Normalize URI fields. Concatenating `final_output` (often with a
	// trailing /) with a sub-path (often with a leading /) produces
	// `s3://bucket/path//sub/` — rclone treats the literal `//` as a
	// real key segment, so objects end up at an awkward path that the
	// canonical (single-/) URI doesn't list. Catch it once here so
	// every persistence + listing downstream sees the canonical form.
	// Belt-and-braces with the DSL-side normalization in workflow.py.
	if req.Publish != nil {
		p := normalizeURI(*req.Publish)
		req.Publish = &p
	}
	if req.Output != nil {
		o := normalizeURI(*req.Output)
		req.Output = &o
	}

	var taskID int32
	var workflowID sql.NullInt32
	// Determine initial status: "W" if dependencies, otherwise "P"
	initialStatus := "P"
	if len(req.Dependency) > 0 {
		initialStatus = "W"
	} else if req.Status != "" {
		initialStatus = req.Status
	}

	// Insert the task and its dependencies atomically. Without this tx,
	// there is a window between INSERT INTO task and INSERT INTO
	// task_dependencies where a concurrent assignPendingTasks ->
	// promoteWaitingTasks goroutine sees the task in W with no
	// task_dependencies rows; its `NOT EXISTS (...)` is then vacuously true
	// and the task is promoted W→P even though it has unresolved
	// prerequisites. Symptom in tests: extra recruiter deployments because
	// downstream-step tasks appear as "pending" prematurely.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to begin submit-task tx: %w", err)
	}
	defer tx.Rollback()

	// Resource curves: convert []float32 → driver-friendly form for PG's
	// double precision[] columns. nil when empty so unset curves stay
	// NULL in the DB (the assignment & retry paths use NULL as "no
	// curve, scalar resource only").
	cpuCurveArg := curveToPG(req.CpuCurve)
	memCurveArg := curveToPG(req.MemCurve)
	diskCurveArg := curveToPG(req.DiskCurve)
	memSharedCurveArg := curveToPG(req.MemSharedCurve)
	diskSharedCurveArg := curveToPG(req.DiskSharedCurve)

	err = tx.QueryRowContext(ctx,
		`WITH inserted AS (
           INSERT INTO task (
             command, shell, container, container_options, step_id,
             input, resource, output, retry, is_final, uses_cache,
             download_timeout, running_timeout, upload_timeout,
             status, task_name, skip_if_exists, publish, reuse_key, consume_reuse, scitq_auth, numa,
             min_cpu, min_mem, min_disk, min_gpu, gpu_all,
             cpu_curve, mem_curve, disk_curve, publish_mode,
             min_mem_shared, min_disk_shared, mem_shared_curve, disk_shared_curve,
             created_at
           )
           VALUES (
             $1, $2, $3, $4, $5,
             $6, $7, $8, $9, $10, $11,
             $12, $13, $14,
             $15, $16, $17, $18, $19, $20, $21, $22,
             $23, $24, $25, $26, $27,
             $28, $29, $30, $31,
             $32, $33, $34, $35,
             NOW()
           )
           RETURNING task_id, step_id
         )
         SELECT inserted.task_id, step.workflow_id
         FROM inserted
         LEFT JOIN step ON inserted.step_id = step.step_id`,
		req.Command, req.Shell, req.Container, req.ContainerOptions, req.StepId,
		req.Input, req.Resource, req.Output, req.GetRetry(), req.IsFinal, req.UsesCache,
		req.DownloadTimeout, req.RunningTimeout, req.UploadTimeout,
		initialStatus, req.TaskName, req.SkipIfExists, req.Publish, req.ReuseKey, req.GetConsumeReuse(), req.GetScitqAuth(), req.Numa,
		req.MinCpu, req.MinMem, req.MinDisk, req.MinGpu, req.GetGpuAll(),
		cpuCurveArg, memCurveArg, diskCurveArg, req.PublishMode,
		req.MinMemShared, req.MinDiskShared, memSharedCurveArg, diskSharedCurveArg,
	).Scan(&taskID, &workflowID)
	if err != nil {
		return nil, fmt.Errorf("failed to submit task: %w", err)
	}

	// Insert dependencies if any — same tx so they become visible together
	// with the task row.
	if len(req.Dependency) > 0 {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO task_dependencies (dependent_task_id, prerequisite_task_id, accept_failure)
			VALUES ($1, $2, $3)
		`)
		if err != nil {
			return nil, fmt.Errorf("failed to prepare dependency insert: %w", err)
		}
		defer stmt.Close()

		for _, depID := range req.Dependency {
			if _, err := stmt.ExecContext(ctx, taskID, depID, req.AcceptFailure); err != nil {
				return nil, fmt.Errorf("failed to insert dependency (%d -> %d): %w", depID, taskID, err)
			}
		}
	}

	// If task was submitted as W (has dependencies), check if all prerequisites
	// are already S — promote to P immediately to avoid race with reuse hits.
	// Done in the same tx so the resulting status is consistent with the
	// dependencies that were just inserted.
	if initialStatus == "W" && len(req.Dependency) > 0 {
		var allDone bool
		if err := tx.QueryRowContext(ctx, `
			SELECT NOT EXISTS (
				SELECT 1
				FROM task_dependencies d
				JOIN task t ON d.prerequisite_task_id = t.task_id
				WHERE d.dependent_task_id = $1
				  AND NOT (t.status = 'S' OR (t.status = 'F' AND d.accept_failure AND (t.retry = 0 OR t.failure_class = 'upstream')))
			)
		`, taskID).Scan(&allDone); err != nil {
			return nil, fmt.Errorf("failed to check prerequisites: %w", err)
		}
		if allDone {
			// Fix inputs from reuse-hit prerequisites before promoting
			s.redirectReuseInputs(ctx, tx, taskID)
			// In-tx UPDATE directly rather than via promoteTaskWtoP:
			// promoteTaskWtoP does its own Adjust (Waiting--/Pending++)
			// on the assumption that Waiting was already billed by a
			// prior SubmitTask. That's true for the assign-loop /
			// dep-completion callers, but NOT for a fresh submit where
			// the task's own Adjust runs later, post-commit. Using
			// promoteTaskWtoP here would Pending++ once here AND once
			// again below when the switch hits case "P" — the compile
			// task's Queued=2 / Total=1 drift observed on the 2026-07-08
			// SCAPIS recovery run. Direct SQL keeps the in-tx promotion
			// silent; the post-commit Adjust below is the single source
			// of truth for this task's initial billing.
			if _, err := tx.ExecContext(ctx, `
				UPDATE task SET status = 'P', modified_at = NOW()
				 WHERE task_id = $1 AND status = 'W'
			`, taskID); err != nil {
				return nil, fmt.Errorf("failed to promote task %d W→P at submit: %w", taskID, err)
			}
			initialStatus = "P"
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit submit-task tx: %w", err)
	}

	log.Printf("✅ Task %d submitted (Command: %s, Container: %s)", taskID, req.Command, req.Container)
	if initialStatus == "P" && len(req.Dependency) > 0 {
		log.Printf("✅ task %d promoted W→P at submit (all prerequisites already done)", taskID)
	}

	// Increment pending count in step stats aggregator
	if workflowID.Valid && req.StepId != nil {
		s.stats.Adjust(workflowID.Int32, *req.StepId, func(stepAgg *StepAgg) {
			switch initialStatus {
			case "W":
				stepAgg.Waiting++
			case "P", "I":
				stepAgg.Pending++
			case "C", "D", "O":
				stepAgg.Accepted++
			case "R":
				stepAgg.Running++
			case "U", "V":
				stepAgg.Uploading++
			case "S":
				stepAgg.Succeeded++
			case "F":
				stepAgg.Failed++
			}
			stepAgg.Total++
		})
		// Emit step-stats delta event for new task
		if workflowID.Valid && req.StepId != nil {
			ws.EmitWS("step-stats", workflowID.Int32, "delta", map[string]any{
				"workflowId":     workflowID.Int32,
				"stepId":         *req.StepId,
				"taskId":         taskID,
				"oldStatus":      nil,
				"newStatus":      "P",
				"incrementTotal": 1,
			})
		}
	}

	// Trigger assignment only if task is immediately runnable
	if initialStatus == "P" {
		s.triggerAssign()
	}

	// 🔔 Broadcast WebSocket after task creation
	ws.EmitWS("task", taskID, "created", struct {
		TaskId   int32  `json:"taskId"`
		Command  string `json:"command"`
		StepId   *int32 `json:"stepId,omitempty"`
		Output   string `json:"output,omitempty"`
		Status   string `json:"status"`
		TaskName string `json:"taskName,omitempty"`
	}{
		TaskId:  taskID,
		Command: req.Command,
		StepId:  req.StepId,
		Output: func() string {
			if req.Output != nil {
				return *req.Output
			}
			return ""
		}(),
		Status: initialStatus,
		TaskName: func() string {
			if req.TaskName != nil {
				return *req.TaskName
			}
			return ""
		}(),
	})

	return &pb.TaskResponse{TaskId: taskID}, nil
}

func (s *taskQueueServer) GetRcloneConfig(ctx context.Context, req *emptypb.Empty) (*pb.RcloneRemotes, error) {
	return s.rcloneRemotes, nil
}

func (s *taskQueueServer) GetDockerCredentials(ctx context.Context, _ *emptypb.Empty) (*pb.DockerCredentials, error) {
	credsMap := s.cfg.GetDockerCredentials()
	out := &pb.DockerCredentials{Credentials: make([]*pb.DockerCredential, 0, len(credsMap))}

	for registry, secret := range credsMap {
		out.Credentials = append(out.Credentials, &pb.DockerCredential{
			Registry: registry,
			Auth:     secret,
		})
	}

	return out, nil
}

func shouldTriggerAssignFor(status string) bool {
	switch status {
	case "P", "S", "F", "C", "R", "U", "V", "X":
		return true
	default:
		return false
	}
}

func (s *taskQueueServer) recomputeWorkflowStatus(ctx context.Context, workflowID int32) {
	var newStatus string
	// Workflow success is driven by LEAF steps — those whose tasks have no
	// in-workflow dependents. A fan-in / collection step with
	// accept_failure on its edges is almost always a leaf; when it
	// finishes S, it has already honored the accept_failure contract and
	// the upstream F is considered forgiven. So the workflow is S when
	// every task is S or F and every leaf-step task is S. It is F when
	// every task is S or F, some failed, and leaves did not all succeed.
	// A W task is never final: if a prerequisite fails for good through
	// a dependency that does not accept it, the W task fails too
	// (cascadeUpstream).
	err := s.db.QueryRowContext(ctx, `
		WITH wf_tasks AS (
			SELECT t.task_id, t.status, t.step_id
			FROM task t
			JOIN step s ON s.step_id = t.step_id
			WHERE s.workflow_id = $1
			  AND NOT t.hidden
		),
		non_leaf_step AS (
			SELECT DISTINCT t.step_id
			FROM wf_tasks t
			JOIN task_dependencies d ON d.prerequisite_task_id = t.task_id
			JOIN wf_tasks dt         ON dt.task_id            = d.dependent_task_id
		),
		leaf_tasks AS (
			SELECT * FROM wf_tasks
			WHERE step_id NOT IN (SELECT step_id FROM non_leaf_step)
		),
		stats AS (
			SELECT
				COUNT(*)                                              AS total,
				COUNT(*) FILTER (WHERE status = 'F')                  AS failed,
				COUNT(*) FILTER (WHERE status IN ('S','F'))           AS terminal,
				(SELECT COUNT(*) FROM leaf_tasks)                     AS leaf_total,
				(SELECT COUNT(*) FROM leaf_tasks WHERE status = 'S')  AS leaf_succeeded
			FROM wf_tasks
		),
		desired AS (
			SELECT
				CASE
					WHEN total > 0 AND terminal = total
					              AND leaf_total > 0
					              AND leaf_succeeded = leaf_total THEN 'S'
					WHEN total > 0 AND terminal = total
					              AND failed > 0                  THEN 'F'
					ELSE NULL
				END AS new_status
			FROM stats
		),
		updated AS (
			UPDATE workflow w
			SET status = d.new_status
			FROM desired d
			WHERE w.workflow_id = $1
			  AND d.new_status IS NOT NULL
			  AND w.status <> d.new_status
			  AND NOT w.live
			RETURNING d.new_status
		)
		SELECT new_status FROM updated
	`, workflowID).Scan(&newStatus)
	if err == sql.ErrNoRows {
		return
	}
	if err != nil {
		log.Printf("⚠️ failed to recompute workflow status for %d: %v", workflowID, err)
		return
	}
	// Free workers: promote workflow-scoped workers to global when
	// workflow completes. See DeleteWorkflow for why the predicate
	// covers both step_id-on-workflow AND has-tasks-on-workflow —
	// otherwise a worker that finished its last task and dropped its
	// step_id before the recompute fires never gets promoted.
	s.db.Exec(
		`UPDATE worker SET recyclable_scope='G'
		   WHERE recyclable_scope='W'
		     AND deleted_at IS NULL
		     AND (
		       step_id IN (SELECT step_id FROM step WHERE workflow_id=$1)
		       OR worker_id IN (
		         SELECT DISTINCT t.worker_id FROM task t
		           JOIN step s ON s.step_id = t.step_id
		           WHERE s.workflow_id=$1 AND t.worker_id IS NOT NULL
		       )
		     )`,
		workflowID)
	ws.EmitWS("workflow", workflowID, "status", struct {
		WorkflowId int32  `json:"workflowId"`
		Status     string `json:"status"`
	}{
		WorkflowId: workflowID,
		Status:     newStatus,
	})

	// Workflow chain — if this workflow is the parent of any chain entries,
	// evaluate them against the new terminal status. Async goroutine: the
	// per-entry firing may take a while (param resolution + child template
	// run) and must not block the recompute / EmitWS path. See
	// workflow_chain_fire.go and specs/workflow_chain.md.
	if newStatus == "S" || newStatus == "F" {
		go s.evaluateChainEntriesForWorkflow(workflowID, newStatus)
		s.emitWorkflowTerminalNotification(workflowID, newStatus)
	}
	// Workspace cleanup for lifetime='W' outputs — success only. On F,
	// keep everything for debugging. Fire-and-forget in its own
	// goroutine because rclone Purge can take real time on slow
	// backends and must not block the recompute / EmitWS path.
	if newStatus == "S" {
		go s.sweepWorkflowLifetimeOutputs(workflowID)
	}
}

// emitWorkflowTerminalNotification pulls the human-readable workflow
// identity + terminal task counts and hands them to the notification
// dispatcher. Deliberately best-effort: a DB error or a broken
// channel must never affect the workflow's terminal-state persistence.
// Fire-and-forget: the dispatcher itself is non-blocking, but the DB
// hit here isn't — run it in a goroutine so recomputeWorkflowStatus
// returns promptly.
func (s *taskQueueServer) emitWorkflowTerminalNotification(workflowID int32, newStatus string) {
	if s.notifier == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		var (
			name           string
			totalTasks     int
			succeededTasks int
			failedTasks    int
			runByUsername  sql.NullString
			runByEmail     sql.NullString
		)
		// workflow.created_by is the direct owner link (migration
		// 000036). Earlier revisions of this query went via
		// template_run.run_by, but (a) the FK direction is
		// template_run → workflow (not the other way), and (b)
		// created_by covers workflows submitted outside the template
		// flow (direct DSL, CLI submit, etc.) that have no
		// template_run row at all.
		err := s.db.QueryRowContext(ctx, `
			SELECT
				w.workflow_name,
				COUNT(t.*)                                    AS total,
				COUNT(t.*) FILTER (WHERE t.status = 'S')      AS succeeded,
				COUNT(t.*) FILTER (WHERE t.status = 'F')      AS failed,
				u.username,
				u.email
			FROM workflow w
			LEFT JOIN step s ON s.workflow_id = w.workflow_id
			LEFT JOIN task t ON t.step_id = s.step_id AND NOT t.hidden
			LEFT JOIN scitq_user u ON u.user_id = w.created_by
			WHERE w.workflow_id = $1
			GROUP BY w.workflow_name, u.username, u.email
		`, workflowID).Scan(&name, &totalTasks, &succeededTasks, &failedTasks, &runByUsername, &runByEmail)
		if err != nil {
			log.Printf("⚠️ notifications: failed to fetch workflow %d for terminal event: %v", workflowID, err)
			return
		}

		severity := notifications.SeverityInfo
		verb := "succeeded"
		if newStatus == "F" {
			severity = notifications.SeverityWarn
			verb = "failed"
		}

		title := fmt.Sprintf("Workflow %q %s (#%d)", name, verb, workflowID)
		body := fmt.Sprintf("status=%s tasks=%d succeeded=%d failed=%d", newStatus, totalTasks, succeededTasks, failedTasks)
		meta := map[string]string{
			"workflow_id":     fmt.Sprintf("%d", workflowID),
			"workflow_name":   name,
			"status":          newStatus,
			"total_tasks":     fmt.Sprintf("%d", totalTasks),
			"succeeded_tasks": fmt.Sprintf("%d", succeededTasks),
			"failed_tasks":    fmt.Sprintf("%d", failedTasks),
		}
		if runByUsername.Valid {
			meta["run_by"] = runByUsername.String
		}
		if runByEmail.Valid && runByEmail.String != "" {
			// Consumed by the zulip-dm backend (or any future
			// user-scoped Notifier) to route the message to the
			// workflow's owner. Left absent when the user has no
			// email set on their scitq_user row; the receiving
			// backend logs "no recipient" and drops silently.
			meta["run_by_email"] = runByEmail.String
		}

		s.notifier.Emit(ctx, notifications.Message{
			Event:    notifications.EventWorkflowTerminal,
			Severity: severity,
			Title:    title,
			Body:     body,
			Meta:     meta,
		})
	}()
}

func (s *taskQueueServer) UpdateTaskStatus(ctx context.Context, req *pb.TaskStatusUpdate) (*pb.Ack, error) {
	var workerID sql.NullInt32
	var oldStatus string
	var curRetry sql.NullInt32
	var stepID sql.NullInt32
	var workflowID sql.NullInt32
	var prevRunStartedAt sql.NullTime
	// Fractional epoch seconds (float) so multiple tasks starting within
	// the same wall-clock second still get distinguishable timestamps
	// in stepAgg.RunningTasks. bigint truncation caused the UI to show
	// min=max=avg for whole assignment bursts.
	var runStartedEpoch sql.NullFloat64
	var startEpoch, endEpoch sql.NullInt64
	var wasHidden bool
	var sameStatus bool
	var didUpdate bool
	var shouldRecomputeWorkflow bool
	var promotedWaitingTasks bool
	var doomedDependents []int32

	if req.Duration == nil {
		log.Printf("🔔 Updating task %d status to %s (duration null)", req.TaskId, req.NewStatus)
	} else {
		log.Printf("🔔 Updating task %d status to %s (duration: %d)", req.TaskId, req.NewStatus, *req.Duration)
	}

	// Wait for log stream to finish before committing S/F status.
	// The worker sends logs via streaming RPC, then status via unary RPC —
	// the stream may still be flushing when the status update arrives.
	// This guarantees stdout/stderr are fully on disk before the task is visible as S/F.
	if req.NewStatus == "S" || req.NewStatus == "F" {
		if ch, ok := s.activeLogStreams.Load(req.TaskId); ok {
			select {
			case <-ch.(chan struct{}):
				// log stream finished
			case <-time.After(5 * time.Second):
				log.Printf("⚠️ task %d: timed out waiting for log stream to close", req.TaskId)
			}
		}
	}

	// Use new CTE and scan fields for aggregator
	err := s.db.QueryRowContext(ctx, `
        WITH prior AS (
			-- FOR UPDATE: wait for any concurrent update of this task and
			-- read its committed status. A plain read sees the status from
			-- before that update, so both updates would take the task out
			-- of the same counter bucket.
			SELECT status AS old_status, retry, step_id, run_started_at, hidden
			FROM task
			WHERE task_id = $2
			FOR UPDATE
		),
		upd AS (
			UPDATE task
			SET status = $1,
				modified_at = NOW(),
				run_started_at = CASE WHEN $1 = 'R' THEN NOW() ELSE run_started_at END,
				download_duration = CASE WHEN $3::INT IS NOT NULL AND $1 = 'O' THEN $3::INT ELSE download_duration END,
				run_duration      = CASE WHEN $3::INT IS NOT NULL AND $1 IN ('U','V') THEN $3::INT ELSE run_duration END,
				upload_duration   = CASE WHEN $3::INT IS NOT NULL AND $1 IN ('S','F') THEN $3::INT ELSE upload_duration END,
				retry             = CASE
				                      -- Definitive failures won't be retried (see the
				                      -- gate below that skips the clone); the dependency-
				                      -- release condition reads t.retry = 0 to decide
				                      -- whether a dependent with accept_failure=TRUE can
				                      -- unblock. Zero it on the same UPDATE so the
				                      -- cascade fires without a window.
				                      WHEN $1 = 'F' AND $5::TEXT = 'definitive' THEN 0
				                      WHEN $1 = 'F' AND $4::BOOL IS TRUE          THEN retry + 1
				                      ELSE retry END,
				-- Persist failure classification when transitioning to F so
				-- the retry-decision path can read it on the *next* status
				-- update (the clone-creation path). Non-F transitions clear
				-- any prior class so success / re-run doesn't carry stale
				-- metadata. Spec: addition_from_nextflow.md A.
				failure_class     = CASE WHEN $1 = 'F' THEN $5::TEXT ELSE NULL END,
				-- Peak resident memory the task actually used (MB). The
				-- worker samples it on the terminal transition (uploader
				-- path); non-terminal updates don't carry the field, so
				-- COALESCE keeps whatever we've already recorded. NULL /
				-- 0 in the payload means "not observed" and preserves
				-- the current value too.
				peak_mem_mb       = CASE
					WHEN $6::INT IS NOT NULL AND $6::INT > 0 THEN $6::INT
					ELSE peak_mem_mb
				END,
				-- Output manifest, sent with the terminal status only.
				produced_files    = COALESCE($7::INT, produced_files),
				produced_bytes    = COALESCE($8::BIGINT, produced_bytes),
				uploaded_files    = COALESCE($9::INT, uploaded_files)
			WHERE task_id = $2
			AND status <> $1
			AND NOT hidden
			RETURNING task_id, worker_id, step_id, status,
					run_started_at, download_duration, run_duration, upload_duration
		)
		SELECT 
			u.worker_id,
			p.old_status,
			p.retry,
			u.step_id,
			s.workflow_id,
			p.run_started_at AS prev_run_started_at,
			EXTRACT(EPOCH FROM u.run_started_at)::double precision AS run_started_epoch,
			CASE
			WHEN u.run_started_at IS NOT NULL THEN
				(EXTRACT(EPOCH FROM u.run_started_at)::bigint - COALESCE(u.download_duration,0))
			ELSE NULL
			END AS start_epoch,
			CASE
			WHEN $1 IN ('S','F') AND u.run_started_at IS NOT NULL THEN
				(EXTRACT(EPOCH FROM u.run_started_at)::bigint + COALESCE(u.run_duration,0) + COALESCE(u.upload_duration,0))
			ELSE NULL
			END AS end_epoch,
			p.hidden AS prior_hidden,
			(p.old_status = $1) AS same_status,
			(u.task_id IS NOT NULL) AS did_update
		FROM prior p
		-- LEFT JOIN so a hidden or same-status row (upd returns empty)
		-- still surfaces prior.hidden and same_status back to Go, instead
		-- of collapsing to sql.ErrNoRows. Without the LEFT JOIN the
		-- diagnostic "🛡️ refusing UpdateTaskStatus on hidden task N"
		-- log a few lines below was unreachable, and every hidden-task
		-- update from a client returned NotFound with zero server-side
		-- signal (found while diagnosing worker 6629, 09-09).
		LEFT JOIN upd u   ON TRUE
		LEFT JOIN step s  ON u.step_id = s.step_id
    `,
		req.NewStatus, req.TaskId, req.Duration, (req.FreeRetry != nil && *req.FreeRetry),
		req.FailureClass, req.PeakMemMb,
		req.ProducedFiles, req.ProducedBytes, req.UploadedFiles,
	).Scan(
		&workerID, &oldStatus, &curRetry, &stepID, &workflowID, &prevRunStartedAt,
		&runStartedEpoch, &startEpoch, &endEpoch,
		&wasHidden, &sameStatus, &didUpdate,
	)

	if err == sql.ErrNoRows {
		// codes.NotFound is the terminal "this task does not exist" signal
		// — the worker's retry loop reads the code and stops retrying. A
		// bare Unknown would leak as a transient failure and the worker
		// would keep hammering the server forever (observed Jun 2026:
		// 4000+ retries on a single task that had been replaced).
		return &pb.Ack{Success: false}, status.Errorf(codes.NotFound, "task %d not found", req.TaskId)
	}
	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to update task status: %w", err)
	}
	// If no UPDATE row was produced, decide why
	if !didUpdate {
		if wasHidden {
			log.Printf("🛡️ refusing UpdateTaskStatus on hidden task %d (no-op prevented)", req.TaskId)
			// FailedPrecondition (not NotFound): the row exists, it's
			// just no longer the canonical task — superseded by a
			// retry. Distinct code lets logs differentiate; the worker
			// treats both as terminal.
			return &pb.Ack{Success: false}, status.Errorf(codes.FailedPrecondition, "task %d is hidden and read-only", req.TaskId)
		}
		if sameStatus {
			log.Printf("ℹ️ no-op: task %d already in status %s", req.TaskId, req.NewStatus)
			return &pb.Ack{Success: true}, nil
		}
		// Some other reason prevented the update (e.g., race)
		log.Printf("⚠️ no update applied for task %d (old=%s new=%s)", req.TaskId, oldStatus, req.NewStatus)
		return &pb.Ack{Success: false}, fmt.Errorf("no update applied for task %d", req.TaskId)
	}
	s.audit(ctx, "task.status", "task", req.TaskId, map[string]any{"from": oldStatus, "to": req.NewStatus})

	// --- Step stats aggregator update ---
	var sid, wid int32
	if stepID.Valid {
		sid = stepID.Int32
	}
	if workflowID.Valid {
		wid = workflowID.Int32
	}
	if wid > 0 && sid > 0 && s.stats != nil {
		// Explicit Unlock at the end of this block (not defer) — the
		// rest of UpdateTaskStatus (dep-completion cascade below) calls
		// s.stats.Adjust which acquires the same mutex. With a
		// function-scope defer, the second Lock would deadlock, hanging
		// every subsequent status-update RPC. See 2026-07-04 TestRecruitmentCycle
		// regression for the failure signature.
		s.stats.mu.Lock()
		if s.stats.data == nil {
			s.stats.data = make(map[int32]map[int32]*StepAgg)
		}
		if _, ok := s.stats.data[wid]; !ok {
			s.stats.data[wid] = make(map[int32]*StepAgg)
		}
		if _, ok := s.stats.data[wid][sid]; !ok {
			s.stats.data[wid][sid] = NewStepAgg()
		}
		stepAgg := s.stats.data[wid][sid]

		// Status buckets (typed fields)
		switch oldStatus {
		case "W":
			stepAgg.Waiting--
		case "P", "I":
			stepAgg.Pending--
		case "A", "C", "D", "O":
			stepAgg.Accepted--
		case "R":
			stepAgg.Running--
		case "U", "V":
			stepAgg.Uploading--
		case "S":
			stepAgg.Succeeded--
		case "F":
			stepAgg.ReallyFailed--
		}
		switch req.NewStatus {
		case "W":
			stepAgg.Waiting++
		case "P", "I":
			stepAgg.Pending++
		case "A", "C", "D", "O":
			stepAgg.Accepted++
		case "R":
			stepAgg.Running++
		case "U", "V":
			stepAgg.Uploading++
		case "S":
			stepAgg.Succeeded++
		case "F":
			stepAgg.ReallyFailed++
		}

		// Decrement Retrying when a retry clone reaches a terminal state
		if (req.NewStatus == "S" || req.NewStatus == "F") && stepAgg.RetryingSet[req.TaskId] {
			delete(stepAgg.RetryingSet, req.TaskId)
			stepAgg.Retrying--
		}

		// RunningTasks map using DB runStartedEpoch (fractional seconds
		// so sub-second sibling starts don't collide — see the
		// runStartedEpoch declaration above).
		if req.NewStatus == "R" {
			if stepAgg.RunningTasks == nil {
				stepAgg.RunningTasks = make(map[int32]time.Time)
			}
			if runStartedEpoch.Valid {
				sec := int64(runStartedEpoch.Float64)
				nsec := int64((runStartedEpoch.Float64 - float64(sec)) * 1e9)
				stepAgg.RunningTasks[req.TaskId] = time.Unix(sec, nsec).UTC()
			} else {
				log.Printf("⚠️ warning: task %d entered 'R' state but run_started_at is NULL", req.TaskId)
				stepAgg.RunningTasks[req.TaskId] = time.Now().UTC()
			}
		}
		if oldStatus == "R" && req.NewStatus != "R" {
			if stepAgg.RunningTasks != nil {
				delete(stepAgg.RunningTasks, req.TaskId)
			}
		}

		// Duration accumulators, fed exactly when the UPDATE above stores
		// the duration (req.Duration set): download on O, run on U (success)
		// or V (failure), upload on S/F. The 5-minute Reconcile rebuilds the
		// same accumulators from those columns.
		if req.Duration != nil {
			dur := float64(*req.Duration)
			switch req.NewStatus {
			case "O":
				stepAgg.Download.Add(dur)
			case "U":
				stepAgg.SuccessRun.Add(dur)
			case "V":
				stepAgg.FailRun.Add(dur)
			case "S", "F":
				stepAgg.Upload.Add(dur)
			}
		}
		// StartTime/EndTime from DB-derived epochs
		if startEpoch.Valid {
			start := startEpoch.Int64
			if stepAgg.StartTime == nil || start < *stepAgg.StartTime {
				stepAgg.StartTime = &start
			}
		}
		if endEpoch.Valid {
			end := endEpoch.Int64
			if stepAgg.EndTime == nil || end > *stepAgg.EndTime {
				stepAgg.EndTime = &end
			}
		}
		// Mark the step dirty so the next snapshot flush ships its
		// fresh counters. Replaces the per-transition WS delta emit
		// this function used to do inline — the delta path was the
		// source of the 2026-07-02 counter drift (hardcoded
		// OldStatus:"F" etc.). See specs/task_transitions.md.
		s.stats.MarkDirtyLocked(wid, sid)
		s.stats.mu.Unlock()
	}

	switch req.NewStatus {
	case "C":
		if !workerID.Valid {
			log.Printf("⚠️ warning: task %d accepted but worker_id is NULL", req.TaskId)
		} else {
			s.watchdog.TaskAccepted(workerID.Int32)
		}
	case "S", "F":
		if !workerID.Valid {
			log.Printf("⚠️ warning: task %d ended in %s but worker_id is NULL", req.TaskId, req.NewStatus)
		} else {
			s.watchdog.TaskFinished(workerID.Int32)
		}
	}

	// Push logic: on terminal state, check dependent "W" tasks
	if req.NewStatus == "S" || req.NewStatus == "F" {
		// Find candidate dependent tasks
		rows, err := s.db.QueryContext(ctx, `
            SELECT DISTINCT d.dependent_task_id
            FROM task_dependencies d
            JOIN task t ON d.dependent_task_id = t.task_id
            WHERE d.prerequisite_task_id = $1
              AND t.status = 'W'
        `, req.TaskId)
		if err != nil {
			log.Printf("❌ failed to find dependent tasks: %v", err)
		} else {
			defer rows.Close()
			for rows.Next() {
				var depTaskID int64
				if err := rows.Scan(&depTaskID); err != nil {
					log.Printf("⚠️ failed to scan dependent task: %v", err)
					continue
				}

				// Check if all prerequisites are terminal (S or F)
				var allDone bool
				err = s.db.QueryRowContext(ctx, `
                    SELECT NOT EXISTS (
                        SELECT 1
                        FROM task_dependencies d
                        JOIN task t ON d.prerequisite_task_id = t.task_id
                        WHERE d.dependent_task_id = $1
                          AND NOT (t.status = 'S' OR (t.status = 'F' AND d.accept_failure AND (t.retry = 0 OR t.failure_class = 'upstream')))
                    )
                `, depTaskID).Scan(&allDone)
				if err != nil {
					log.Printf("⚠️ failed to check dependencies for task %d: %v", depTaskID, err)
					continue
				}

				if !allDone && req.NewStatus == "F" {
					// A final failure that this dependent does not accept
					// means it can never run: it fails too (cascadeUpstream).
					if doomed, err := s.cannotRun(ctx, int32(depTaskID)); err != nil {
						log.Printf("⚠️ failed to check failed prerequisites of task %d: %v", depTaskID, err)
					} else if doomed {
						doomedDependents = append(doomedDependents, int32(depTaskID))
					}
					continue
				}

				if allDone {
					// Inputs first: once P, the task may be assigned.
					s.redirectReuseInputs(ctx, s.db, int32(depTaskID))
					// Promote to "P"
					var stepID, workerID sql.NullInt32
					var updated bool
					var oldStatus string = "W"
					var newStatus string = "P"
					err := s.db.QueryRowContext(ctx, `
					    WITH updated AS (
					      UPDATE task
					      SET status = 'P'
					      WHERE task_id = $1 AND status = 'W'
					      RETURNING step_id, worker_id
					    )
					    SELECT updated.step_id, updated.worker_id, true AS updated
					    FROM updated
					    LEFT JOIN step ON updated.step_id = step.step_id
					`, depTaskID).Scan(&stepID, &workerID, &updated)

					if err == sql.ErrNoRows {
						log.Printf("⚠️ no promotion: task %d was not in 'W' state", depTaskID)
						continue
					} else if err != nil {
						log.Printf("⚠️ failed to promote task %d to 'P': %v", depTaskID, err)
						continue
					}

					if updated {
						promotedWaitingTasks = true
						log.Printf("✅ task %d now pending (dependencies resolved)", depTaskID)
						// Route the aggregator adjust through Adjust so
						// the step is marked dirty and the next flush
						// ships a snapshot. Was previously a direct
						// field mutation + inline `step-stats` delta
						// emit — replaced as part of the transitions
						// pilot migration (specs/task_transitions.md).
						if workflowID.Valid && stepID.Valid {
							s.stats.Adjust(workflowID.Int32, stepID.Int32, func(agg *StepAgg) {
								if agg.Waiting > 0 {
									agg.Waiting--
								}
								agg.Pending++
							})
						}
						_ = newStatus // retained for the per-task WS emit below

						// 🔔 WS notify: task status change (now emits old/new status)
						ws.EmitWS("task", int32(depTaskID), "status", struct {
							TaskId    int32  `json:"taskId"`
							WorkerId  int32  `json:"workerId"`
							OldStatus string `json:"oldStatus"`
							Status    string `json:"status"`
						}{
							TaskId: int32(depTaskID),
							WorkerId: func() int32 {
								if workerID.Valid {
									return workerID.Int32
								} else {
									return 0
								}
							}(),
							OldStatus: oldStatus,
							Status:    newStatus,
						})
						s.triggerAssign()
					}
				}
			}
		}
	}

	s.cascadeUpstream(ctx, req.TaskId, doomedDependents)

	if shouldTriggerAssignFor(req.NewStatus) {
		s.triggerAssign()
	}

	// Retry (rare path): clone a fresh task and detach the failed parent in a single tx.
	effectiveRetry := int32(0)
	if curRetry.Valid {
		effectiveRetry = curRetry.Int32
	}
	if req.FreeRetry != nil && *req.FreeRetry {
		effectiveRetry++
	}
	if req.NewStatus == "F" && req.GetFailureClass() == "upstream" {
		// The task never ran: running it again cannot help until its
		// prerequisite is retried, which reopens it (reopenUpstream).
		effectiveRetry = 0
	}
	// Definitive-failure gate: when the worker classified this failure
	// as "definitive" (exit code in step.definitive_exit_codes, or
	// stderr tail matches step.definitive_pattern), the retry clone is
	// a waste of cluster time — the next attempt would hit the same
	// input-level problem. Skip the clone and leave the task at F.
	// failure_class is already persisted on the task row via the SET
	// clause above (CASE WHEN $1 = 'F' THEN $5::TEXT ELSE NULL END),
	// so the UI / `scitq task list` can show *why* retry was skipped.
	if req.NewStatus == "F" && req.FailureClass != nil && *req.FailureClass == "definitive" {
		log.Printf("🚫 task %d failed with definitive classification — skipping retry", req.TaskId)
	} else if req.NewStatus == "F" && effectiveRetry > 0 {
		log.Printf("🔄 retrying task %d (status: %s, retry count: %d)", req.TaskId, req.NewStatus, effectiveRetry)
		tx, txErr := s.db.BeginTx(ctx, nil)
		if txErr == nil {
			var newID int64
			// Retry clone inherits the parent's resources by default, but
			// shifts min_cpu/min_mem/min_disk along the per-attempt curve
			// when one is set on the parent (spec: addition_from_nextflow.md A).
			// The new attempt index is `retry_count + 1`; in PG's 1-based
			// array indexing that's element `retry_count + 2`. LEAST clamps
			// to array_length so attempts past the curve stay at the largest
			// value.
			//
			// Eviction-class failures are NOT real OOM/timeout signals — the
			// task didn't get a fair chance — so they don't advance the curve.
			// failure_class can be set either by the worker (Phase 4) or
			// server-side when reaping orphaned tasks of a deleted worker.
			// Other failure_class values (oom, timeout, network, other,
			// unset) all advance.
			txErr = tx.QueryRowContext(ctx, `
				INSERT INTO task (
					step_id, command, shell, container, container_options,
					status, worker_id, input, resource,
					output, output_files, output_is_compressed,
					retry, is_final, uses_cache,
					download_timeout, running_timeout, upload_timeout,
					input_hash, previous_task_id, retry_count,
					task_name, publish, reuse_key, consume_reuse, scitq_auth,
					min_cpu, min_mem, min_disk, min_gpu, gpu_all,
					cpu_curve, mem_curve, disk_curve, weight, publish_mode,
					min_mem_shared, min_disk_shared, mem_shared_curve, disk_shared_curve
				)
				SELECT
					step_id, command, shell, container, container_options,
					'P', NULL, input, resource,
					output, '{}', FALSE,
					GREATEST(retry - 1, 0), is_final, uses_cache,
					download_timeout, running_timeout, upload_timeout,
					input_hash, task_id, retry_count + 1,
					task_name, publish, reuse_key, consume_reuse, scitq_auth,
					CASE WHEN failure_class = 'eviction' THEN min_cpu
					     ELSE COALESCE(cpu_curve[LEAST(retry_count + 2, array_length(cpu_curve, 1))], min_cpu) END,
					CASE WHEN failure_class = 'eviction' THEN min_mem
					     ELSE COALESCE(mem_curve[LEAST(retry_count + 2, array_length(mem_curve, 1))], min_mem) END,
					CASE WHEN failure_class = 'eviction' THEN min_disk
					     ELSE COALESCE(disk_curve[LEAST(retry_count + 2, array_length(disk_curve, 1))], min_disk) END,
					-- GPU has no per-attempt curve (a workload either needs a
					-- GPU or it doesn't), so the retry inherits min_gpu
					-- verbatim regardless of failure_class. For gpu_all
					-- tasks, min_gpu was materialized at the previous
					-- assignment; the retry clears it back to NULL so
					-- the next assignment re-resolves against whichever
					-- flavor the recruiter picks (a 4-GPU eviction may
					-- retry onto an 8-GPU host).
					CASE WHEN gpu_all THEN NULL ELSE min_gpu END,
					gpu_all,
					cpu_curve, mem_curve, disk_curve,
					-- Capacity bookkeeping: the heavier retry consumes a
					-- proportionally larger fraction of the worker. weight =
					-- max ratio across whichever curves are set; falls back
					-- to the parent's weight when there's no curve (or the
					-- failure was eviction, which doesn't advance).
					CASE WHEN failure_class = 'eviction' THEN weight
					     ELSE GREATEST(
					       CASE WHEN cpu_curve IS NOT NULL AND cpu_curve[1] > 0
					            THEN cpu_curve[LEAST(retry_count + 2, array_length(cpu_curve, 1))] / cpu_curve[1]
					            ELSE 1.0 END,
					       CASE WHEN mem_curve IS NOT NULL AND mem_curve[1] > 0
					            THEN mem_curve[LEAST(retry_count + 2, array_length(mem_curve, 1))] / mem_curve[1]
					            ELSE 1.0 END,
					       CASE WHEN disk_curve IS NOT NULL AND disk_curve[1] > 0
					            THEN disk_curve[LEAST(retry_count + 2, array_length(disk_curve, 1))] / disk_curve[1]
					            ELSE 1.0 END
					     ) END,
					publish_mode,
					-- Shared overhead follows the same shift as min_mem/min_disk:
					-- if the workflow declared mem_shared_curve, the retry moves
					-- to curve[retry_count+2]; otherwise the scalar min_mem_shared
					-- carries over verbatim. Eviction skips the shift for the
					-- same reason as mem/disk (VM died, not OOM).
					CASE WHEN failure_class = 'eviction' THEN min_mem_shared
					     ELSE COALESCE(mem_shared_curve[LEAST(retry_count + 2, array_length(mem_shared_curve, 1))], min_mem_shared) END,
					CASE WHEN failure_class = 'eviction' THEN min_disk_shared
					     ELSE COALESCE(disk_shared_curve[LEAST(retry_count + 2, array_length(disk_shared_curve, 1))], min_disk_shared) END,
					mem_shared_curve, disk_shared_curve
				FROM task
				WHERE task_id = $1
				RETURNING task_id
			`, req.TaskId).Scan(&newID)
			if txErr == nil {
				// Hide the failed parent; keep step_id so lineage is intact and default views can filter it out.
				// Keep worker_id on the hidden parent: it records which worker
				// actually ran (and failed) this attempt — invaluable for
				// diagnosing "which worker is failing tasks?" (see the
				// recent-failure signal in ListWorkers). It is safe to retain
				// because hidden rows are excluded from every scheduling path:
				// the capacity/recruit load joins filter `AND NOT t.hidden`,
				// and PingAndTakeNewTasks fetches `AND NOT hidden`, so a hidden
				// row is never re-served nor counted against capacity. (This is
				// why the older "null worker_id on hide" is no longer needed.)
				_, txErr = tx.ExecContext(ctx, `
					UPDATE task
					   SET hidden = TRUE,
						   modified_at = NOW()
					 WHERE task_id = $1
				`, req.TaskId)
				// Aggregator bookkeeping for the parent-hide moves happens
				// below in a SINGLE Adjust call together with the clone-
				// insert bookkeeping — see the block after tx.Commit. Doing
				// it here (with the tx still open) risked a rollback leaving
				// the aggregator ahead of the DB; doing it via a direct
				// s.stats.data[...] write (as the pre-2026-07-08 code did)
				// was a data race against FlushLoop + every other Adjust
				// caller, since s.stats.mu was released back at line ~1180.
			}

			// 3c) Move dependencies from failed parent to new task
			if txErr == nil {
				// Copy prerequisites: failed (dep=parent) -> new (dep=newID)
				_, txErr = tx.ExecContext(ctx, `
					INSERT INTO task_dependencies (dependent_task_id, prerequisite_task_id, accept_failure)
					SELECT $2, td.prerequisite_task_id, td.accept_failure
					FROM task_dependencies td
					WHERE td.dependent_task_id = $1
					ON CONFLICT (dependent_task_id, prerequisite_task_id) DO NOTHING
				`, req.TaskId, newID)
			}

			if txErr == nil {
				// Remove old prerequisite edges from the failed parent
				_, txErr = tx.ExecContext(ctx, `
					DELETE FROM task_dependencies
					WHERE dependent_task_id = $1
				`, req.TaskId)
			}

			if txErr == nil {
				// Repoint dependents that required the failed parent to now require the new task
				_, txErr = tx.ExecContext(ctx, `
					INSERT INTO task_dependencies (dependent_task_id, prerequisite_task_id, accept_failure)
					SELECT td.dependent_task_id, $2, td.accept_failure
					FROM task_dependencies td
					WHERE td.prerequisite_task_id = $1
					ON CONFLICT (dependent_task_id, prerequisite_task_id) DO NOTHING
				`, req.TaskId, newID)
			}

			if txErr == nil {
				// Remove old prerequisite edges pointing to the failed parent
				_, txErr = tx.ExecContext(ctx, `
					DELETE FROM task_dependencies
					WHERE prerequisite_task_id = $1
				`, req.TaskId)
			}

			if txErr == nil {
				// Inherit-and-fix: the new task's `input` was copied verbatim
				// from the failed parent via the INSERT…SELECT above. If any
				// of its prerequisites are reuse-hits, the parent's input may
				// have pointed at the *original* (non-cached) workspace path
				// — a stale input that the redirect didn't catch on the first
				// attempt because of a submit/reuse-check race window.
				// Re-run the redirect now so retries always start with paths
				// that match what the prerequisites actually published.
				s.redirectReuseInputs(ctx, tx, int32(newID))
			}

			if txErr == nil {
				_ = tx.Commit()
				// Compound aggregator adjust for the auto-retry: parent
				// moves from ReallyFailed → Failed (visible → hidden), the
				// new clone lands in Pending, and Retrying grows by one
				// UNLESS the parent was itself already a retry clone (in
				// which case swap it out of RetryingSet for the new one
				// so Retrying doesn't double-count). All routed through
				// Adjust so s.stats.mu is held for the whole compound
				// change and the step is auto-marked dirty for the next
				// snapshot flush. The prior code did direct field
				// manipulation on s.stats.data[...] with no mutex —
				// racing FlushLoop + every other Adjust caller and
				// producing the "Starting=50 for a 6-slot pool" drift
				// (2026-07-08 hello-smoke observation).
				if workflowID.Valid && stepID.Valid {
					newIDInt32 := int32(newID)
					parentID := req.TaskId
					s.stats.Adjust(workflowID.Int32, stepID.Int32, func(agg *StepAgg) {
						if agg.ReallyFailed > 0 {
							agg.ReallyFailed--
							agg.Failed++
						}
						agg.Pending++
						if agg.RetryingSet == nil {
							agg.RetryingSet = make(map[int32]bool)
						}
						if agg.RetryingSet[parentID] {
							delete(agg.RetryingSet, parentID)
						} else {
							agg.Retrying++
						}
						agg.RetryingSet[newIDInt32] = true
					})
				}
				// Step-stats delta emit removed — snapshot dispatch is the
				// wire path (specs/task_transitions.md). The Adjust above
				// marks the step dirty; the 100 ms FlushLoop tick ships
				// the fresh counters to every subscribed UI.
				// 🔔 WS notify: task status change for retried task (oldStatus="F", newStatus="P")
				ws.EmitWS("task", int32(newID), "status", struct {
					TaskId       int32  `json:"taskId"`
					ParentTaskId int32  `json:"parentTaskId"`
					WorkerId     int32  `json:"workerId"`
					OldStatus    string `json:"oldStatus"`
					Status       string `json:"status"`
				}{
					TaskId:       int32(newID),
					ParentTaskId: req.TaskId,
					WorkerId:     0,
					OldStatus:    "F",
					Status:       "P",
				})
				// Best-effort: trigger assign for the fresh pending task
				s.triggerAssign()
				// (Optional) notify via event/log; we keep it minimal here.
			} else {
				_ = tx.Rollback()
				log.Printf("❌ retry clone failed for parent task %d: %v", req.TaskId, txErr)
			}
		} else {
			log.Printf("❌ failed to begin retry tx for task %d: %v", req.TaskId, txErr)
		}
	}

	// Lazy reuse verification: on task failure, check if any prerequisite was a reuse hit
	// with stale output. If so, invalidate the reuse entry, reset the prerequisite to P,
	// and reset this task to W so it re-runs after the prerequisite completes.
	if req.NewStatus == "F" {
		s.checkStaleReuse(ctx, req.TaskId)
	}

	if workflowID.Valid {
		shouldRecomputeWorkflow = req.NewStatus == "S" || req.NewStatus == "F"
		if shouldRecomputeWorkflow {
			if !(req.NewStatus == "F" && effectiveRetry > 0) && !(req.NewStatus == "S" && promotedWaitingTasks) {
				s.recomputeWorkflowStatus(ctx, workflowID.Int32)
			}
		}
	}

	// Store reuse entry on successful completion (from actual execution, not reuse hit)
	if req.NewStatus == "S" {
		var reuseKey sql.NullString
		var outputPath, publish sql.NullString
		var stepName sql.NullString
		s.db.QueryRowContext(ctx, `
			SELECT t.reuse_key, t.output, t.publish, s.step_name
			FROM task t
			LEFT JOIN step s ON t.step_id = s.step_id
			WHERE t.task_id = $1
		`, req.TaskId).Scan(&reuseKey, &outputPath, &publish, &stepName)
		// Skip the reuse cache for tasks with `publish` set. The cache stores
		// a single path per reuse_key, but published tasks land at a per-task
		// subpath that the WORKER derives at runtime from the working directory
		// structure (e.g. `mkdir /output/{SAMPLE}` → files at
		// `<publish>/{SAMPLE}/…`). The server only sees the publish base
		// string, which is either:
		//   - shared across tasks of the step (hermes-collect's
		//     `s3://rnd/raw/SCAPIS/`) — caching it gives every future task
		//     a useless catch-all redirect to the shared parent;
		//   - per-task (rare; authors who want unique-per-task publish
		//     usually inline the placeholder into the path) — in which case
		//     publish ≈ output and the cache entry is redundant with the
		//     workspace data path.
		// Workspace `output` isn't safe either: it gets evicted after a
		// successful publish, so the cached path becomes invalid silently.
		// If a step author wants opportunistic reuse, they should leave
		// publish unset and let downstream tasks consume the workspace
		// `output` directly. See incident 2026-06-08 (hermes-collect step
		// 73283 instant-succeed loop).
		if reuseKey.Valid && reuseKey.String != "" && !(publish.Valid && publish.String != "") {
			stablePath := outputPath.String
			if stablePath != "" {
				var wfID sql.NullInt32
				if workflowID.Valid {
					wfID = workflowID
				}
				_, err := s.db.ExecContext(ctx, `
					INSERT INTO task_reuse (reuse_key, output_path, task_id, step_name, workflow_id)
					VALUES ($1, $2, $3, $4, $5)
					ON CONFLICT (reuse_key, storage) DO UPDATE SET
						output_path = EXCLUDED.output_path,
						task_id = EXCLUDED.task_id,
						step_name = EXCLUDED.step_name,
						workflow_id = EXCLUDED.workflow_id,
						created_at = now()
				`, reuseKey.String, stablePath, req.TaskId, stepName, wfID)
				if err != nil {
					log.Printf("⚠️ failed to store reuse entry for task %d: %v", req.TaskId, err)
				}
			}
		}
	}

	// Extract quality score on success (logs guaranteed on disk by pre-CTE wait)
	if req.NewStatus == "S" {
		s.extractQualityScore(req.TaskId)
	}

	var workerId int32
	if workerID.Valid {
		workerId = workerID.Int32
	}

	// 🔔 WS notify: task status changed (include oldStatus and newStatus)
	ws.EmitWS("task", req.TaskId, "status", struct {
		TaskId    int32  `json:"taskId"`
		WorkerId  int32  `json:"workerId"`
		OldStatus string `json:"oldStatus"`
		Status    string `json:"status"`
	}{
		TaskId:    req.TaskId,
		WorkerId:  workerId,
		OldStatus: oldStatus,
		Status:    req.NewStatus,
	})
	// (No deferred step-stats event emission: events are now emitted immediately above.)
	return &pb.Ack{Success: true}, nil
}

func logFilePath(taskID int32, logType string, logRoot string) string {
	return filepath.Join(logRoot, fmt.Sprint(taskID/1000), fmt.Sprintf("%d_%s.log", taskID, logType))
}

func getLogPath(taskID int32, logType string, logRoot string) string {
	path := logFilePath(taskID, logType, logRoot)
	_ = os.MkdirAll(filepath.Dir(path), 0755)
	return path
}

// deleteStepTasks deletes the tasks of the steps matching stepWhere (a
// condition on table step, with $1 = arg) and returns their ids. Deleting
// them explicitly, rather than through the step/workflow cascade, is what
// lets the caller remove their log files.
func deleteStepTasks(ctx context.Context, q querier, stepWhere string, arg any) ([]int32, error) {
	rows, err := q.QueryContext(ctx,
		`DELETE FROM task WHERE step_id IN (SELECT step_id FROM step WHERE `+stepWhere+`) RETURNING task_id`, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int32
	for rows.Next() {
		var id int32
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// removeTaskLogs deletes the stdout/stderr files of deleted tasks: once the
// task row is gone nothing can read them.
func (s *taskQueueServer) removeTaskLogs(taskIDs []int32) {
	for _, id := range taskIDs {
		for _, kind := range []string{"stdout", "stderr"} {
			if err := os.Remove(logFilePath(id, kind, s.logRoot)); err != nil && !os.IsNotExist(err) {
				log.Printf("⚠️ could not remove log of deleted task %d: %v", id, err)
			}
		}
	}
}

// checkStaleReuse verifies that reuse-hit prerequisites of a failed task still have
// valid output. If any output is gone (stale), the reuse entry is invalidated, the
// prerequisite is reset to P (so it actually runs), and the failed task is reset to W
// (so it waits for the prerequisite and re-runs automatically).
// extractQualityScore reads the step's quality_definition, runs regexes against
// the task's stored stdout/stderr logs, evaluates the formula, and stores the result.
func (s *taskQueueServer) extractQualityScore(taskID int32) {
	var qualityDefStr sql.NullString
	err := s.db.QueryRow(`
		SELECT s.quality_definition
		FROM task t JOIN step s ON t.step_id = s.step_id
		WHERE t.task_id = $1
	`, taskID).Scan(&qualityDefStr)
	if err != nil || !qualityDefStr.Valid || qualityDefStr.String == "" {
		return
	}

	def, err := ParseQualityDefinition(qualityDefStr.String)
	if err != nil {
		log.Printf("⚠️ task %d: invalid quality definition: %v", taskID, err)
		return
	}

	// Logs should be on disk (activeLogStreams wait ran first), but if the
	// status RPC arrived before the log stream was registered we retry briefly.
	var result *QualityResult
	for attempt := 0; attempt < 3; attempt++ {
		stdout := readLogFile(taskID, "stdout", s.logRoot)
		stderr := readLogFile(taskID, "stderr", s.logRoot)
		result, err = ExtractQuality(def, stdout, stderr)
		if err != nil {
			log.Printf("⚠️ task %d: quality extraction failed: %v", taskID, err)
			return
		}
		if result != nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if result == nil {
		return
	}

	// Store vars + scores (multi-objective) in quality_vars JSON
	varsData := map[string]any{"vars": result.Vars}
	if len(result.Scores) > 0 {
		varsData["scores"] = result.Scores
	}
	varsJSON, _ := json.Marshal(varsData)
	_, err = s.db.Exec(`UPDATE task SET quality_score = $1, quality_vars = $2::jsonb WHERE task_id = $3`,
		result.Score, string(varsJSON), taskID)
	if err != nil {
		log.Printf("⚠️ task %d: failed to store quality score: %v", taskID, err)
		return
	}
	log.Printf("📊 task %d: quality score = %.4f (vars: %s)", taskID, result.Score, string(varsJSON))
}

// extractLiveQuality periodically extracts quality scores for running tasks
// that have a quality definition. This enables live quality monitoring for Optuna pruning.
func (s *taskQueueServer) extractLiveQuality() {
	rows, err := s.db.Query(`
		SELECT t.task_id
		FROM task t
		JOIN step s ON t.step_id = s.step_id
		WHERE t.status = 'R'
		  AND s.quality_definition IS NOT NULL
	`)
	if err != nil {
		return
	}
	defer rows.Close()

	for rows.Next() {
		var taskID int32
		if rows.Scan(&taskID) != nil {
			continue
		}
		s.extractQualityScore(taskID)
	}
}

func readLogFile(taskID int32, logType string, logRoot string) string {
	path := getLogPath(taskID, logType, logRoot)
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}

func (s *taskQueueServer) checkStaleReuse(ctx context.Context, failedTaskID int32) {
	// Find reuse-hit prerequisites of this failed task
	rows, err := s.db.QueryContext(ctx, `
		SELECT t.task_id, t.reuse_key, t.output, t.reuse_original_output
		FROM task_dependencies d
		JOIN task t ON d.prerequisite_task_id = t.task_id
		WHERE d.dependent_task_id = $1
		  AND t.reuse_hit = true
	`, failedTaskID)
	if err != nil {
		return
	}
	defer rows.Close()

	type staleCandidate struct {
		taskID         int32
		reuseKey       string
		output         string
		originalOutput sql.NullString
	}
	var candidates []staleCandidate
	for rows.Next() {
		var c staleCandidate
		if err := rows.Scan(&c.taskID, &c.reuseKey, &c.output, &c.originalOutput); err != nil {
			continue
		}
		candidates = append(candidates, c)
	}

	if len(candidates) == 0 {
		return
	}

	for _, c := range candidates {
		// Verify output still exists
		files, err := fetch.List(s.rcloneRemotes, c.output)
		if err == nil && len(files) > 0 {
			continue // output is still there, not a stale reuse issue
		}

		// Output is gone — invalidate reuse entry
		log.Printf("♻️ stale reuse detected: task %d output missing at %s", c.taskID, c.output)
		s.db.ExecContext(ctx, `DELETE FROM task_reuse WHERE reuse_key = $1 AND output_path = $2`, c.reuseKey, c.output)

		// Reset prerequisite: S → P, restore original output. Aggregator
		// bill: Succeeded-- / Pending++. Scrape step/workflow via
		// RETURNING so the counter update targets the right bucket.
		origOutput := ""
		if c.originalOutput.Valid {
			origOutput = c.originalOutput.String
		}
		var preStepID, preWfID sql.NullInt32
		err = s.db.QueryRowContext(ctx, `
			WITH upd AS (
				UPDATE task SET status = 'P', output = $2, reuse_hit = false, reuse_original_output = NULL
				WHERE task_id = $1 AND reuse_hit = true
				RETURNING step_id
			)
			SELECT u.step_id, st.workflow_id
			FROM upd u LEFT JOIN step st ON st.step_id = u.step_id
		`, c.taskID, origOutput).Scan(&preStepID, &preWfID)
		if err != nil && err != sql.ErrNoRows {
			log.Printf("⚠️ failed to reset stale reuse-hit task %d: %v", c.taskID, err)
			continue
		}
		if err == nil && preWfID.Valid && preStepID.Valid {
			s.stats.Adjust(preWfID.Int32, preStepID.Int32, func(agg *StepAgg) {
				if agg.Succeeded > 0 {
					agg.Succeeded--
				}
				agg.Pending++
			})
		}
		log.Printf("♻️ reset reuse-hit task %d to P (will run for real)", c.taskID)
		// Its dependents were pointed at the stale folder when promoted.
		if origOutput != "" {
			repointDependents(ctx, s.db, c.taskID, c.output, origOutput)
		}

		// Reset the failed downstream task: F → W (wait for prerequisite
		// to complete). Aggregator bill: Failed-- / Waiting++.
		var dsStepID, dsWfID sql.NullInt32
		err = s.db.QueryRowContext(ctx, `
			WITH upd AS (
				UPDATE task SET status = 'W' WHERE task_id = $1 AND status = 'F'
				RETURNING step_id
			)
			SELECT u.step_id, st.workflow_id
			FROM upd u LEFT JOIN step st ON st.step_id = u.step_id
		`, failedTaskID).Scan(&dsStepID, &dsWfID)
		if err != nil && err != sql.ErrNoRows {
			log.Printf("⚠️ failed to reset downstream task %d to W: %v", failedTaskID, err)
		} else {
			if err == nil && dsWfID.Valid && dsStepID.Valid {
				s.stats.Adjust(dsWfID.Int32, dsStepID.Int32, func(agg *StepAgg) {
					if agg.Failed > 0 {
						agg.Failed--
					}
					agg.Waiting++
				})
			}
			log.Printf("♻️ reset downstream task %d to W (waiting for prerequisite %d)", failedTaskID, c.taskID)
		}

		// Trigger assignment so the reset prerequisite gets picked up
		s.triggerAssign()
	}
}

// stringListToPqArray translates a *pb.StringList (proto3 optional
// wrapper around `repeated string`) into something the lib/pq driver
// sends as a Postgres text[]. nil → NULL (so COALESCE in the caller's
// SQL falls through to the parent column); non-nil → an array value
// (empty list is valid Postgres `{}`).
func stringListToPqArray(list *pb.StringList) any {
	if list == nil {
		return nil
	}
	return pq.StringArray(list.Values)
}

// retryOverrides carries the fields that EditAndRetryTask may want to
// REPLACE on the clone, rather than inherit from the parent task. Every
// field is a pointer: nil = "leave the clone's value equal to the
// parent's" (legacy behavior); non-nil = "use this value on the clone".
//
// The motivation is workflow extend's fan-in case (specs/workflow_extend.md):
// when the operator extends a workflow with more samples, the compile /
// grouped step at the bottom of the DAG needs its inputs and dependency
// list re-wired to include the new samples. Without these overrides,
// retry just copies the parent's frozen `input` and `task_dependencies`,
// so the recomputed clone aggregates only the original sample set —
// silently producing a stale output that omits the new samples. The
// silent-omission failure mode is the one we deliberately avoid; see
// the no-silent-filtering principle.
//
// Operator-driven retries (UI/CLI "retry" button, EditAndRetryTask
// called with just task_id+command) pass retryOverrides{} and get the
// previous clone-from-parent behavior, unchanged.
type retryOverrides struct {
	Inputs    *pb.StringList
	Resources *pb.StringList
	Depends   *pb.Int32List
}

func (s *taskQueueServer) retryTaskInternal(ctx context.Context, req *pb.RetryTaskRequest, resumeStatus string, requireDebug bool, ovr retryOverrides) (*pb.TaskResponse, error) {
	var (
		oldID            = req.TaskId
		newID            int32
		wfID             sql.NullInt32
		stepID           sql.NullInt32
		wfStatus         sql.NullString
		oldTaskStatus    sql.NullString
		oldTaskWorkerID  sql.NullInt32
	)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to start transaction: %w", err)
	}
	defer tx.Rollback()

	// Combined query:
	//  - validate failed + retryable
	//  - find the chain root to recover the initial retry budget — explicit
	//    retry is a fresh start, not a continuation, so retry_count resets to
	//    0 and retry is restored to whatever the very first task in the chain
	//    started with (auto-retry-decremented values from the failed clone
	//    would leave the new task with 0 budget left, defeating the point).
	//  - create clone
	//  - hide old task
	err = tx.QueryRowContext(ctx, `
		WITH RECURSIVE chain AS (
			SELECT task_id, previous_task_id, retry FROM task WHERE task_id = $1
			UNION ALL
			SELECT t.task_id, t.previous_task_id, t.retry
			FROM task t JOIN chain c ON c.previous_task_id = t.task_id
		),
		root AS (
			SELECT retry AS initial_retry FROM chain WHERE previous_task_id IS NULL
		),
		validated AS (
			SELECT
				t.task_id, t.retry, t.step_id, s.workflow_id, w.status AS wf_status,
				t.status AS task_status, t.worker_id AS task_worker_id
			FROM task t
			LEFT JOIN step s ON t.step_id = s.step_id
			LEFT JOIN workflow w ON w.workflow_id = s.workflow_id
			WHERE t.task_id = $1
			  AND NOT t.hidden
		),
		cloned AS (
			-- Clone *every* task field that defines what the task does or
			-- where its results go. Missing fields here default to NULL
			-- or zero in the new row, which silently breaks invariants:
			--   - publish: NULL meant the retry produced outputs only to
			--     the workspace, leaving the (likely-bad) files at the
			--     original publish path untouched — exactly what made
			--     "retry" feel broken before.
			--   - skip_if_exists / numa / reuse_key / consume_reuse:
			--     reset-to-default looks innocent until a retry on a
			--     skip-if-exists step silently re-runs the rclone check,
			--     or a NUMA-bound task loses its binding, etc.
			-- Rule: a retry IS the same task, run again. Same publish,
			-- same task_spec-level fields, same reuse policy.
			--
			-- skip_checked: when retrying a successful task that had
			-- skip_if_exists=true, we set skip_checked=TRUE on the clone
			-- so skipExistingTasks doesn't immediately re-promote it to
			-- S via the rclone check (the old outputs are still at the
			-- publish path and would match, defeating the operator's
			-- intent — they explicitly retried the successful task,
			-- they want it to actually run). For retries of failed
			-- tasks, the old outputs typically don't exist anyway, so
			-- skip_checked=FALSE is fine (default).
			INSERT INTO task (
				step_id, command, shell, container, container_options,
				status, worker_id, input, resource,
				output, output_files, output_is_compressed,
				retry, is_final, uses_cache,
				download_timeout, running_timeout, upload_timeout,
				input_hash, previous_task_id, retry_count, task_name, scitq_auth,
				publish, skip_if_exists, skip_checked, reuse_key, consume_reuse, numa,
				min_cpu, min_mem, min_disk, min_gpu, gpu_all,
				cpu_curve, mem_curve, disk_curve, weight, publish_mode,
				min_mem_shared, min_disk_shared, mem_shared_curve, disk_shared_curve
			)
			SELECT
				t.step_id, t.command, t.shell, t.container, t.container_options,
				'P', NULL,
				-- Inputs / resources: caller may override (extend's fan-in
				-- needs to wire newly-submitted samples into a re-run
				-- compile/grouped task). nil → COALESCE picks parent.
				COALESCE($3::text[], t.input) AS input,
				COALESCE($4::text[], t.resource) AS resource,
				-- A reuse hit's output is the earlier run's folder; the
				-- retry writes to this run's own.
				COALESCE(t.reuse_original_output, t.output), '{}', FALSE,
				COALESCE($2, (SELECT initial_retry FROM root)), t.is_final, t.uses_cache,
				t.download_timeout, t.running_timeout, t.upload_timeout,
				t.input_hash, t.task_id, 0, t.task_name, t.scitq_auth,
				t.publish, t.skip_if_exists,
				(t.status = 'S' AND t.skip_if_exists),
				-- Explicit retry must bypass opportunistic reuse. The original
				-- task either failed without output or "succeeded" without
				-- producing the expected files — in either case the user is
				-- explicitly asking for the work to be redone, not for a
				-- cached output from a sibling to be substituted. We keep
				-- reuse_key in place (so this task still contributes to
				-- task_reuse on its own success, preserving the cache for
				-- future fresh submissions) but force consume_reuse=FALSE so
				-- reuseCheckTasks doesn't immediately match this clone to
				-- some prior task and mark it S without running anything.
				t.reuse_key, FALSE, t.numa,
				-- edit_and_retry resets retry_count to 0 — start of a fresh
				-- attempt chain — so the curve indexes from the top again.
				CASE WHEN t.failure_class = 'eviction' THEN t.min_cpu
				     ELSE COALESCE(t.cpu_curve[1], t.min_cpu) END,
				CASE WHEN t.failure_class = 'eviction' THEN t.min_mem
				     ELSE COALESCE(t.mem_curve[1], t.min_mem) END,
				CASE WHEN t.failure_class = 'eviction' THEN t.min_disk
				     ELSE COALESCE(t.disk_curve[1], t.min_disk) END,
				-- GPU has no per-attempt curve; retry inherits min_gpu as-is.
				-- gpu_all tasks re-resolve at next assignment (clear min_gpu
				-- to NULL, keep gpu_all=TRUE) so a retry onto a differently-
				-- sized flavor still grabs all devices on the new host.
				CASE WHEN t.gpu_all THEN NULL ELSE t.min_gpu END,
				t.gpu_all,
				t.cpu_curve, t.mem_curve, t.disk_curve,
				-- Fresh attempt chain → weight resets to 1.0 (= curve[0]/curve[0])
				-- unless the previous failure was eviction (preserve parent weight).
				CASE WHEN t.failure_class = 'eviction' THEN t.weight ELSE 1.0 END,
				t.publish_mode,
				-- Shared overhead resets to curve[0] on edit_and_retry, same
				-- pattern as min_mem/min_disk above.
				CASE WHEN t.failure_class = 'eviction' THEN t.min_mem_shared
				     ELSE COALESCE(t.mem_shared_curve[1], t.min_mem_shared) END,
				CASE WHEN t.failure_class = 'eviction' THEN t.min_disk_shared
				     ELSE COALESCE(t.disk_shared_curve[1], t.min_disk_shared) END,
				t.mem_shared_curve, t.disk_shared_curve
			FROM task t
			WHERE t.task_id = (SELECT task_id FROM validated)
			RETURNING task_id
		),
		hidden AS (
			-- Keep worker_id: it records which worker ran this (now superseded)
			-- attempt, which drives "which worker is failing tasks?" diagnostics.
			-- Safe because hidden rows are excluded from re-serve
			-- (PingAndTakeNewTasks: AND NOT hidden) and from capacity/recruit
			-- load joins (AND NOT t.hidden), so a retained worker_id never
			-- causes a re-hand-out or a phantom capacity charge.
			--
			-- Force a terminal status when hiding: a parent killed mid-run
			-- (A/C/D/O/R/U/V) or aborted while still queued (I/W/P) has no
			-- more code paths to reach S/F on its own — any late worker
			-- report on it hits the AND-NOT-hidden filter in
			-- UpdateTaskStatus and silently drops. Leaving status=R on a
			-- hidden row poisons every active-task query that forgets the
			-- hidden filter (the watchdog ResyncActiveTasks did — see
			-- the 6629 leak, 09-09 19:34). Keep S / F as they already are:
			-- successful re-runs shouldn't lose their green count, and F
			-- is already terminal.
			UPDATE task SET
				hidden = TRUE,
				modified_at = NOW(),
				status = CASE WHEN status IN ('S','F') THEN status ELSE 'F' END
			WHERE task_id = (SELECT task_id FROM validated)
			RETURNING TRUE
		)
		SELECT v.workflow_id, v.step_id, v.wf_status, v.task_status, v.task_worker_id, c.task_id
		FROM validated v, cloned c;
	`,
		oldID,
		req.Retry,
		stringListToPqArray(ovr.Inputs),
		stringListToPqArray(ovr.Resources),
	).Scan(&wfID, &stepID, &wfStatus, &oldTaskStatus, &oldTaskWorkerID, &newID)

	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("task %d not found, not failed, or not retryable", oldID)
	}
	if err != nil {
		return nil, fmt.Errorf("failed during clone/hide transaction: %w", err)
	}

	if requireDebug {
		if !wfStatus.Valid || (wfStatus.String != "D" && wfStatus.String != "F") {
			return nil, status.Error(codes.FailedPrecondition, "workflow must be in Debug mode")
		}
	}

	// Prerequisite list for the clone. Default: copy from the parent —
	// what's been there since v1 for operator-driven retries. Override:
	// the caller (EditAndRetryTask invoked from extend) supplied an
	// explicit Depends list, so use that instead. Without this branch a
	// re-run grouped/compile task can't be wired to newly-submitted
	// samples, breaking extend on fan-in DAGs.
	if ovr.Depends != nil {
		// Replace, not append. Caller computed the full desired set.
		// unnest unrolls the array into rows; ON CONFLICT covers the
		// (very unlikely) case where the caller's list has duplicates.
		_, err = tx.ExecContext(ctx, `
			INSERT INTO task_dependencies (dependent_task_id, prerequisite_task_id)
			SELECT $1, unnest($2::int[])
			ON CONFLICT (dependent_task_id, prerequisite_task_id) DO NOTHING
		`, newID, pq.Array(ovr.Depends.Values))
		if err != nil {
			return nil, fmt.Errorf("failed to insert overridden prerequisites: %w", err)
		}
	} else {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO task_dependencies (dependent_task_id, prerequisite_task_id)
			SELECT $2, prerequisite_task_id
			FROM task_dependencies
			WHERE dependent_task_id = $1
			ON CONFLICT (dependent_task_id, prerequisite_task_id) DO NOTHING
		`, oldID, newID)
		if err != nil {
			return nil, fmt.Errorf("failed to copy prerequisites: %w", err)
		}
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO task_dependencies (dependent_task_id, prerequisite_task_id)
		SELECT dependent_task_id, $2
		FROM task_dependencies
		WHERE prerequisite_task_id = $1
		ON CONFLICT (dependent_task_id, prerequisite_task_id) DO NOTHING
	`, oldID, newID)
	if err != nil {
		return nil, fmt.Errorf("failed to rewire dependents: %w", err)
	}
	dependents, err := dependentsOf(ctx, tx, newID)
	if err != nil {
		return nil, fmt.Errorf("failed to list dependents of task %d: %w", newID, err)
	}
	reopened, err := reopenUpstream(ctx, tx, dependents)
	if err != nil {
		return nil, err
	}

	// Dependents of a retried reuse hit read the earlier run's folder; the
	// clone writes to this run's.
	var reusedOutput, ownOutput sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT output, reuse_original_output FROM task WHERE task_id = $1 AND reuse_hit
	`, oldID).Scan(&reusedOutput, &ownOutput); err != nil && err != sql.ErrNoRows {
		return nil, fmt.Errorf("failed to read reuse state of task %d: %w", oldID, err)
	}
	if reusedOutput.Valid && ownOutput.Valid {
		repointDependents(ctx, tx, newID, reusedOutput.String, ownOutput.String)
	}
	_, err = tx.ExecContext(ctx, `
		DELETE FROM task_dependencies
		WHERE dependent_task_id = $1 OR prerequisite_task_id = $1
	`, oldID)
	if err != nil {
		return nil, fmt.Errorf("failed to clean up old dependencies: %w", err)
	}

	// Check-and-demote: the retry clone above was inserted with status
	// 'P' hardcoded. For a normal retry that's safe — the failed parent
	// only reached execution because its own deps were 'S', so the
	// copied deps are still 'S'. For an extend-triggered
	// edit_and_retry_task with an explicit `Depends` override
	// (retryOverrides.Depends set), that assumption breaks: the caller
	// may have repointed the clone at freshly-created prereqs that are
	// still in 'P' state themselves.
	//
	// Without this demotion, the P clone is trivially assignable and
	// the scheduler ships it to a worker before its prereqs actually
	// complete — leading to "bin ran while train never succeeded",
	// alpha2 workflow 3174 (2026-07-01).
	//
	// Mirrors the promote-if-all-S logic on the SubmitTask path
	// (server.go:669-690). Kept inside the same tx as the dep INSERTs
	// so no assign loop can pick up the P clone in a race window.
	var demoted bool
	if err := tx.QueryRowContext(ctx, `
		UPDATE task
		   SET status = 'W'
		 WHERE task_id = $1
		   AND status = 'P'
		   AND EXISTS (
		     SELECT 1
		     FROM task_dependencies d
		     JOIN task t ON d.prerequisite_task_id = t.task_id
		     WHERE d.dependent_task_id = $1
		       AND NOT (t.status = 'S' OR (t.status = 'F' AND d.accept_failure AND (t.retry = 0 OR t.failure_class = 'upstream')))
		   )
		RETURNING TRUE
	`, newID).Scan(&demoted); err != nil && err != sql.ErrNoRows {
		return nil, fmt.Errorf("failed to check-and-demote retry clone: %w", err)
	}
	if demoted {
		log.Printf("↩️  task %d demoted P→W after retry clone (unmet prerequisites)", newID)
	} else {
		// Promotion will not run for a clone that stays P: point its
		// inputs (possibly an override list) at reused outputs now.
		s.redirectReuseInputs(ctx, tx, newID)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit retry transaction: %w", err)
	}
	s.afterReopen(ctx, newID, reopened)

	// Watchdog fix-up. Normally s.watchdog.TaskFinished fires from
	// UpdateTaskStatus on the S/F transition; but the retry path
	// terminates the parent's status directly in the hide UPDATE above,
	// so we must fire it here or activeTasks[worker] never decrements —
	// which is exactly how worker 6629 leaked (09-09). Only fire when the
	// parent had actually reached C (TaskAccepted was called), so the
	// decrement corresponds to a real earlier increment. A parent that
	// never got past A means TaskAccepted was never called: nothing to
	// undo. Same for I/W/P (never assigned) and S/F (TaskFinished has
	// already fired via the normal path).
	if oldTaskWorkerID.Valid {
		switch oldTaskStatus.String {
		case "C", "D", "O", "R", "U", "V":
			s.watchdog.TaskFinished(oldTaskWorkerID.Int32)
		}
	}

	// Update step aggregator. The retried task may have been in any visible
	// state — commonly F (the original reason retry exists) but also S when a
	// user manually retries a successful task. We must decrement whichever
	// bucket the old task was counted in, otherwise Succeeded (or Accepted,
	// Running, …) drifts upward by one per manual retry and persists even
	// after the 5-minute Reconcile (since Reconcile historically didn't filter
	// hidden rows out of Succeeded).
	if wfID.Valid && stepID.Valid {
		// Route the compound retry transition (parent-hide + clone-create
		// + optional demote) through s.stats.Adjust so the step is
		// auto-marked dirty and the next snapshot flush emits the truth.
		// Was previously a direct s.stats.data[wid][sid] manipulation with
		// its own mu.Lock/mu.Unlock — replaced as part of the transitions
		// pilot migration (specs/task_transitions.md). No step-stats WS
		// delta emit either: snapshot dispatch is the wire path now.
		s.stats.Adjust(wfID.Int32, stepID.Int32, func(agg *StepAgg) {
			// Decrement the parent's old bucket. The parent is now hidden.
			// F is special: it moves from ReallyFailed (visible F) to
			// Failed (hidden F) — both live in the aggregator, so swap.
			// Every other status's hidden ghost is simply removed from
			// the live counter.
			switch oldTaskStatus.String {
			case "F":
				if agg.ReallyFailed > 0 {
					agg.ReallyFailed--
					agg.Failed++
				}
			case "S":
				if agg.Succeeded > 0 {
					agg.Succeeded--
				}
			case "A", "C", "D", "O":
				if agg.Accepted > 0 {
					agg.Accepted--
				}
			case "R":
				if agg.Running > 0 {
					agg.Running--
				}
			case "U", "V":
				if agg.Uploading > 0 {
					agg.Uploading--
				}
			case "W":
				if agg.Waiting > 0 {
					agg.Waiting--
				}
			case "P", "I":
				if agg.Pending > 0 {
					agg.Pending--
				}
			}
			// New clone's bucket depends on whether the check-and-demote
			// flipped it P→W. Route to the right one — otherwise Pending
			// accumulates ghost count for every retry whose prereqs
			// weren't ready (bug #10 root cause on workflow 3190
			// checkm2, 2026-07-02).
			if demoted {
				agg.Waiting++
			} else {
				agg.Pending++
			}
			// If the old task was itself a retry clone already counted
			// in Retrying, swap it out for the new one rather than
			// double-counting. Otherwise this is the first retry in
			// the chain so Retrying grows by one.
			if agg.RetryingSet[oldID] {
				delete(agg.RetryingSet, oldID)
			} else {
				agg.Retrying++
			}
			agg.RetryingSet[newID] = true
		})
	}

	// The retried task is not done, so neither is its workflow.
	if wfID.Valid {
		s.reopenWorkflow(ctx, wfID.Int32)
	}

	// Step-stats delta emit removed as part of the transitions pilot
	// migration — snapshot dispatch handles the step counter update
	// via the dirty flag set by s.stats.Adjust above. Only per-task
	// events (hidden / status on task/*) remain here.
	newStatus := "P"
	if demoted {
		newStatus = "W"
	}

	// Tell connected UIs the OLD task is now hidden. Dedicated "hidden"
	// action (not "status") so the regular status-merge path doesn't try
	// to apply this as a real transition. The per-status counter on the
	// worker page reads the old status + worker_id from the payload to
	// decrement the right bucket; without this, retrying a task in O
	// state leaves that worker's O count stuck at 1 forever (hidden-F is
	// the only "hidden but counted" case — see GetTaskStatusCounts and
	// stepstats — every other status's hidden ghost should be removed
	// from the live counters).
	if oldTaskWorkerID.Valid {
		ws.EmitWS("task", oldID, "hidden", struct {
			TaskId    int32  `json:"taskId"`
			WorkerId  int32  `json:"workerId"`
			OldStatus string `json:"oldStatus"`
		}{
			TaskId:    oldID,
			WorkerId:  oldTaskWorkerID.Int32,
			OldStatus: oldTaskStatus.String,
		})
	}

	ws.EmitWS("task", newID, "status", struct {
		TaskId       int32  `json:"taskId"`
		ParentTaskId int32  `json:"parentTaskId"`
		WorkerId     int32  `json:"workerId"`
		OldStatus    string `json:"oldStatus"`
		Status       string `json:"status"`
	}{
		TaskId:       newID,
		ParentTaskId: oldID,
		WorkerId:     0,
		OldStatus:    oldTaskStatus.String,
		Status:       newStatus,
	})

	if wfID.Valid {
		var currentStatus string
		err = s.db.QueryRowContext(ctx, `SELECT status FROM workflow WHERE workflow_id = $1`, wfID.Int32).Scan(&currentStatus)
		if err == nil && currentStatus == "F" {
			if _, err := s.db.ExecContext(ctx, `UPDATE workflow SET status = $2 WHERE workflow_id = $1`, wfID.Int32, resumeStatus); err == nil {
				ws.EmitWS("workflow", wfID.Int32, "status", struct {
					WorkflowId int32  `json:"workflowId"`
					Status     string `json:"status"`
				}{
					WorkflowId: wfID.Int32,
					Status:     resumeStatus,
				})
			}
		}
	}

	s.triggerAssign()

	return &pb.TaskResponse{TaskId: newID}, nil
}

// reclaimOfflineWorkerTasks is invoked by the watchdog when a worker
// crosses the OfflineTimeout: any tasks the worker was still supposed
// to be running (A/C/D/O) get reset to P and detached from the worker
// so the assignment loop can hand them to a live one. Without this,
// tasks stay pinned to dead workers until manual intervention and the
// queue silently stalls (alpha2 2026-06-08 incident).
//
// Bookkeeping mirrors what other status transitions do: step aggregator
// counters are decremented for the old status and incremented for
// Pending, and one step-stats/delta WS event is emitted per task so
// live UIs update the progress bars in real time. triggerAssign wakes
// the assignment loop at the end so live workers pick the tasks up on
// their next ping.
func (s *taskQueueServer) reclaimOfflineWorkerTasks(ctx context.Context, workerID int32) error {
	// Single round-trip: capture the pre-update status inside a CTE so
	// we can adjust the step aggregator counters correctly per task.
	rows, err := s.db.QueryContext(ctx, `
		WITH prev AS (
			SELECT task_id, step_id, status AS old_status
			FROM task
			WHERE worker_id = $1 AND status IN ('A','C','D','O') AND NOT hidden
			FOR UPDATE SKIP LOCKED
		),
		updated AS (
			UPDATE task t
			SET status = 'P', worker_id = NULL, modified_at = NOW()
			FROM prev
			WHERE t.task_id = prev.task_id
			RETURNING t.task_id
		)
		SELECT prev.task_id, prev.step_id, prev.old_status
		FROM prev JOIN updated USING (task_id)
		`, workerID)
	if err != nil {
		return fmt.Errorf("reclaim query failed: %w", err)
	}
	defer rows.Close()

	type reclaimed struct {
		taskID    int32
		stepID    int32
		oldStatus string
	}
	var items []reclaimed
	for rows.Next() {
		var r reclaimed
		if err := rows.Scan(&r.taskID, &r.stepID, &r.oldStatus); err != nil {
			return fmt.Errorf("reclaim scan failed: %w", err)
		}
		items = append(items, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reclaim iteration failed: %w", err)
	}
	if len(items) == 0 {
		return nil
	}

	// One reclaim event = one increment (regardless of how many tasks
	// it swept). The count doesn't matter for the "is this happening
	// too often?" question; the number of RECLAIM EVENTS does. `reason`
	// stays "offline" for now — future callers (e.g. an explicit
	// operator-forced reclaim) can pass different values.
	metrics.WatchdogReclaims.WithLabelValues("offline").Inc()

	// Step aggregator + WS notifications. Locking once for the whole
	// batch is fine — reclaim is a single event, not a stream.
	s.stats.mu.Lock()
	for _, r := range items {
		// Find the (workflow, step) aggregator row for this task's step.
		var wfID int32
		for wf, wfmap := range s.stats.data {
			if _, ok := wfmap[r.stepID]; ok {
				wfID = wf
				break
			}
		}
		if wfID == 0 {
			continue
		}
		stepAgg := s.stats.data[wfID][r.stepID]
		switch r.oldStatus {
		case "A", "C", "D", "O":
			if stepAgg.Accepted > 0 {
				stepAgg.Accepted--
			}
		}
		stepAgg.Pending++

		// Emit the delta so live UI progress bars move. Done inside the
		// lock loop but the emit itself is buffered — fine.
		ws.EmitWS("step-stats", wfID, "delta", struct {
			WorkflowId int32  `json:"workflowId"`
			StepId     int32  `json:"stepId"`
			TaskId     int32  `json:"taskId"`
			OldStatus  string `json:"oldStatus"`
			NewStatus  string `json:"newStatus"`
		}{
			WorkflowId: wfID,
			StepId:     r.stepID,
			TaskId:     r.taskID,
			OldStatus:  r.oldStatus,
			NewStatus:  "P",
		})
	}
	s.stats.mu.Unlock()

	log.Printf("🩹 [watchdog] reclaimed %d task(s) from offline worker %d back to Pending", len(items), workerID)
	s.triggerAssign()
	return nil
}

func (s *taskQueueServer) RetryTask(ctx context.Context, req *pb.RetryTaskRequest) (*pb.TaskResponse, error) {
	res, err := s.retryTaskInternal(ctx, req, "R", false, retryOverrides{})
	if err == nil {
		s.audit(ctx, "task.retry", "task", req.TaskId, map[string]any{"new_task_id": res.GetTaskId()})
	}
	return res, err
}

func (s *taskQueueServer) ForceRunTask(ctx context.Context, req *pb.ForceRunTaskRequest) (*pb.Ack, error) {
	if !s.promoteTaskWtoP(ctx, nil, req.TaskId) {
		return nil, fmt.Errorf("task %d is not in waiting (W) status", req.TaskId)
	}
	log.Printf("⚡ Task %d forced from W → P (dependency check bypassed)", req.TaskId)
	var wfID int32
	if err := s.db.QueryRowContext(ctx, `SELECT s.workflow_id FROM task t JOIN step s ON s.step_id = t.step_id WHERE t.task_id = $1`, req.TaskId).Scan(&wfID); err == nil {
		s.reopenWorkflow(ctx, wfID)
	}
	s.audit(ctx, "task.force_run", "task", req.TaskId, nil)
	ws.EmitWS("task", req.TaskId, "status", struct {
		TaskId    int32  `json:"taskId"`
		OldStatus string `json:"oldStatus"`
		Status    string `json:"status"`
	}{TaskId: req.TaskId, OldStatus: "W", Status: "P"})
	s.triggerAssign()
	return &pb.Ack{}, nil
}

func (s *taskQueueServer) SignalTask(ctx context.Context, req *pb.TaskSignalRequest) (*pb.Ack, error) {
	// K = SIGKILL (or "cancel before launch" if the task isn't running yet —
	//     the worker reinterprets at the launch checkpoint).
	// T = SIGTERM (graceful kill of a running container).
	// B = "re-read command before launch" — operator edited the task's
	//     command/container in place while the task is in C/D/O. The
	//     worker re-queries the task from the server right before exec
	//     and runs with the new fields. If the task is already in R, the
	//     worker treats B as K — input may have been touched by the
	//     in-progress run, so we kill and let the operator decide whether
	//     to Edit & Retry deliberately.
	if req.Signal != "K" && req.Signal != "T" && req.Signal != "B" {
		return nil, fmt.Errorf("unsupported signal %q (K for kill, T for terminate, B for reread-on-edit)", req.Signal)
	}
	var grace interface{} = nil
	if req.GracePeriod != nil {
		grace = *req.GracePeriod
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE task SET signal = $1, signal_grace = $3 WHERE task_id = $2 AND status IN ('R','D','O','C')`,
		req.Signal, req.TaskId, grace)
	if err != nil {
		return nil, fmt.Errorf("failed to signal task %d: %w", req.TaskId, err)
	}
	if rows, _ := result.RowsAffected(); rows == 0 {
		return nil, fmt.Errorf("task %d not found or not in a running state", req.TaskId)
	}
	sigName := map[string]string{"K": "SIGKILL", "T": "SIGTERM", "B": "REREAD-ON-EDIT"}[req.Signal]
	log.Printf("🔪 %s signal queued for task %d", sigName, req.TaskId)
	s.audit(ctx, "task.signal", "task", req.TaskId, requestDetails(req))
	return &pb.Ack{}, nil
}

// EditTask updates an arbitrary subset of fields on an existing task in
// place. Designed for operator workflows: fix a typo in container, change
// a wrong publish path, swap inputs, or push a stuck task back to W/P
// without resubmitting. Status transitions into worker-managed running
// states ("A","C","D","O","R","U","V") are rejected — those are owned by
// the worker lifecycle and overriding them from here would corrupt the
// scheduler's view. Use SignalTask / killTask for cancellation, retry for
// re-running, and EditAndRetryTask when you want both a command change
// and a retry in one shot.
func (s *taskQueueServer) EditTask(ctx context.Context, req *pb.EditTaskRequest) (*pb.TaskResponse, error) {
	if req.TaskId == 0 {
		return nil, fmt.Errorf("task_id is required")
	}
	// Block transitions into worker-managed running states. Allow common
	// terminal/quiescent states (P, W, F, S, X, I, Z) — the operator may
	// legitimately want any of those.
	if req.Status != nil {
		switch *req.Status {
		case "A", "C", "D", "O", "R", "U", "V":
			return nil, fmt.Errorf("status %q is worker-managed; cannot set via EditTask", *req.Status)
		}
	}

	// Build a dynamic UPDATE clause. Only fields whose optional pointer is
	// non-nil are touched.
	sets := []string{}
	args := []any{}
	addSet := func(col string, val any) {
		sets = append(sets, fmt.Sprintf("%s = $%d", col, len(args)+1))
		args = append(args, val)
	}
	if req.Command != nil {
		addSet("command", *req.Command)
	}
	if req.Container != nil {
		addSet("container", *req.Container)
	}
	if req.ContainerOptions != nil {
		addSet("container_options", *req.ContainerOptions)
	}
	if req.Shell != nil {
		addSet("shell", *req.Shell)
	}
	if req.Status != nil {
		addSet("status", *req.Status)
	}
	if req.Output != nil {
		addSet("output", *req.Output)
	}
	if req.Publish != nil {
		addSet("publish", *req.Publish)
	}
	if req.Retry != nil {
		addSet("retry", *req.Retry)
	}
	if req.Input != nil {
		addSet("input", pq.StringArray(req.Input.Values))
	}
	if req.Resource != nil {
		addSet("resource", pq.StringArray(req.Resource.Values))
	}
	// Per-task resource floors. Used by the assignment fit predicate
	// (see assigntask.go's fitsWorker). Letting operators edit these
	// makes one-off "try this task on a smaller worker" experiments
	// possible without going to psql.
	if req.MinCpu != nil {
		addSet("min_cpu", *req.MinCpu)
	}
	if req.MinMem != nil {
		addSet("min_mem", *req.MinMem)
	}
	if req.MinDisk != nil {
		addSet("min_disk", *req.MinDisk)
	}
	if req.MinGpu != nil {
		addSet("min_gpu", *req.MinGpu)
		// Operator nudges min_gpu to a concrete count → sentinel
		// turns off so the next assignment doesn't try to re-resolve.
		addSet("gpu_all", false)
	}
	if req.GpuAll != nil {
		addSet("gpu_all", *req.GpuAll)
		if *req.GpuAll {
			// Flip-on flow: clear min_gpu so the next assignment
			// re-resolves against worker.flavor.gpu_count. We allow
			// the operator to send both fields too, in which case
			// the explicit min_gpu above wins (and gpu_all was
			// already turned off two lines up — so we'd reach this
			// branch only when GpuAll==FALSE explicitly, where the
			// clearing isn't needed).
			addSet("min_gpu", nil)
		}
	}

	if len(sets) == 0 {
		return nil, fmt.Errorf("no fields to update")
	}

	// task_id always last in args
	args = append(args, req.TaskId)
	query := fmt.Sprintf(
		`UPDATE task SET %s WHERE task_id = $%d AND NOT hidden`,
		strings.Join(sets, ", "),
		len(args),
	)
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to update task %d: %w", req.TaskId, err)
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		return nil, fmt.Errorf("task %d not found or hidden", req.TaskId)
	}
	log.Printf("✏️ Task %d updated (%d field%s)", req.TaskId, len(sets), pluralS(len(sets)))
	if req.Status != nil {
		// A status change usually wants the assignment loop to wake up.
		s.triggerAssign()
	}

	// 🔔 Broadcast edit. Without this, every connected client keeps its
	// cached task row and the modal reopens with the pre-edit command
	// until a page refresh. Only fields that were actually updated are
	// emitted (omitempty + nil pointers); the client overlays them onto
	// its local copy.
	var inputVals, resourceVals []string
	if req.Input != nil {
		inputVals = req.Input.Values
	}
	if req.Resource != nil {
		resourceVals = req.Resource.Values
	}
	ws.EmitWS("task", req.TaskId, "edited", struct {
		TaskId           int32    `json:"taskId"`
		Command          *string  `json:"command,omitempty"`
		Container        *string  `json:"container,omitempty"`
		ContainerOptions *string  `json:"containerOptions,omitempty"`
		Shell            *string  `json:"shell,omitempty"`
		Status           *string  `json:"status,omitempty"`
		Output           *string  `json:"output,omitempty"`
		Publish          *string  `json:"publish,omitempty"`
		Retry            *int32   `json:"retry,omitempty"`
		Input            []string `json:"input,omitempty"`
		Resource         []string `json:"resource,omitempty"`
	}{
		TaskId:           req.TaskId,
		Command:          req.Command,
		Container:        req.Container,
		ContainerOptions: req.ContainerOptions,
		Shell:            req.Shell,
		Status:           req.Status,
		Output:           req.Output,
		Publish:          req.Publish,
		Retry:            req.Retry,
		Input:            inputVals,
		Resource:         resourceVals,
	})

	s.audit(ctx, "task.edit", "task", req.TaskId, requestDetails(req))
	return &pb.TaskResponse{TaskId: req.TaskId}, nil
}

// pluralS returns "s" when n != 1; tiny helper to clean up log strings.
func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// GetTask returns a single task by id. Used by the worker's pre-launch
// reread checkpoint: when an operator edited a pre-running task's
// command/container in place and parked signal B, the worker calls
// GetTask right before docker run to pick up the new fields. Fewer
// columns than ListTasks — we don't need stats/durations/quality here.
func (s *taskQueueServer) GetTask(ctx context.Context, req *pb.TaskId) (*pb.Task, error) {
	if req.TaskId == 0 {
		return nil, status.Error(codes.InvalidArgument, "task_id is required")
	}
	var (
		task                                                          pb.Task
		taskName, shellNull, outputNull, publishNull                  sql.NullString
		inputNull, resourceNull                                       pq.StringArray
		workerIDNull, stepIDNull, prevTaskID, wfIDNull, retryNull     sql.NullInt32
	)
	err := s.db.QueryRowContext(ctx, `
        SELECT
            t.task_id, t.task_name, t.command, t.container, t.container_options, t.status,
            t.worker_id, t.step_id, t.previous_task_id,
            s.workflow_id, t.weight, t.shell, t.input, t.resource, t.output, t.retry,
            t.publish
        FROM task t
        LEFT JOIN step s ON s.step_id = t.step_id
        WHERE t.task_id = $1
    `, req.TaskId).Scan(
		&task.TaskId, &taskName, &task.Command, &task.Container, &task.ContainerOptions, &task.Status,
		&workerIDNull, &stepIDNull, &prevTaskID,
		&wfIDNull, &task.Weight, &shellNull, &inputNull, &resourceNull, &outputNull, &retryNull,
		&publishNull,
	)
	if err == sql.ErrNoRows {
		return nil, status.Errorf(codes.NotFound, "task %d not found", req.TaskId)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query task %d: %w", req.TaskId, err)
	}
	task.TaskName = utils.NullStringToPtr(taskName)
	task.Shell = utils.NullStringToPtr(shellNull)
	task.Input = utils.StringArrayToSlice(inputNull)
	task.Resource = utils.StringArrayToSlice(resourceNull)
	task.Output = utils.NullStringToPtr(outputNull)
	task.Publish = utils.NullStringToPtr(publishNull)
	task.WorkerId = utils.NullInt32ToPtr(workerIDNull)
	task.StepId = utils.NullInt32ToPtr(stepIDNull)
	task.PreviousTaskId = utils.NullInt32ToPtr(prevTaskID)
	task.WorkflowId = utils.NullInt32ToPtr(wfIDNull)
	task.Retry = utils.NullInt32ToPtr(retryNull)
	return &task, nil
}

func (s *taskQueueServer) EditAndRetryTask(ctx context.Context, req *pb.EditAndRetryTaskRequest) (*pb.TaskResponse, error) {
	// Update the parent task's command (and container, when supplied)
	// in place, then retry. The clone in retryTaskInternal SELECTs
	// t.command and t.container from the parent, so an in-place UPDATE
	// here is enough to make the new attempt use them. Container is
	// optional for backward compatibility with operator-driven retries
	// (UI/CLI "Edit & Retry") that only change the command.
	//
	// Retry-chain redirect: if the caller's task_id has since been
	// hidden (typically because the server's own auto-retry ran after
	// the caller's list_tasks snapshot and before this RPC), walk the
	// previous_task_id chain forward to the current visible head and
	// operate on that. This is the DSL-extend race case
	// (specs/workflow_extend.md): an extend that prefetches an F task,
	// then races with UpdateTaskStatus auto-retry hiding it, would
	// otherwise crash with "task N not found or hidden". Walking to
	// the head keeps `--extend-workflow` idempotent under concurrency.
	var chainHead int32
	if err := s.db.QueryRowContext(ctx, `
		WITH RECURSIVE chain AS (
			SELECT task_id, hidden, 0 AS depth
			  FROM task WHERE task_id = $1
			UNION ALL
			SELECT t.task_id, t.hidden, c.depth + 1
			  FROM task t
			  JOIN chain c ON t.previous_task_id = c.task_id
			 WHERE c.depth < 32
		)
		SELECT task_id FROM chain WHERE NOT hidden ORDER BY depth LIMIT 1
	`, req.TaskId).Scan(&chainHead); err == nil && chainHead != 0 && chainHead != req.TaskId {
		log.Printf("↻ EditAndRetryTask: parent %d already hidden, redirecting to head %d", req.TaskId, chainHead)
		req.TaskId = chainHead
	}
	var (
		setClauses = []string{"command = $1"}
		args       = []any{req.Command}
	)
	if req.Container != nil {
		args = append(args, *req.Container)
		setClauses = append(setClauses, fmt.Sprintf("container = $%d", len(args)))
	}
	if req.Publish != nil {
		args = append(args, *req.Publish)
		setClauses = append(setClauses, fmt.Sprintf("publish = $%d", len(args)))
	}
	if req.Shell != nil {
		args = append(args, *req.Shell)
		setClauses = append(setClauses, fmt.Sprintf("shell = $%d", len(args)))
	}
	args = append(args, req.TaskId)
	query := fmt.Sprintf(
		`UPDATE task SET %s WHERE task_id = $%d AND NOT hidden`,
		strings.Join(setClauses, ", "), len(args))
	result, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to update task %d: %w", req.TaskId, err)
	}
	if rows, _ := result.RowsAffected(); rows == 0 {
		return nil, fmt.Errorf("task %d not found or hidden", req.TaskId)
	}
	var edits []string
	if req.Container != nil {
		edits = append(edits, "container")
	}
	if req.Publish != nil {
		edits = append(edits, "publish")
	}
	if req.Shell != nil {
		edits = append(edits, "shell")
	}
	if len(edits) == 0 {
		log.Printf("✏️ Task %d command edited, retrying", req.TaskId)
	} else {
		log.Printf("✏️ Task %d command + %s edited, retrying", req.TaskId, strings.Join(edits, " + "))
	}

	// 🔔 Broadcast the edit on the OLD task BEFORE retryTaskInternal
	// emits the clone's status. The UI merges the clone with its parent
	// (taking command from the parent's local row), so the parent's
	// cached command must be refreshed first or the new row shows the
	// stale text until a manual reload.
	editEvt := struct {
		TaskId    int32   `json:"taskId"`
		Command   string  `json:"command"`
		Container *string `json:"container,omitempty"`
		Publish   *string `json:"publish,omitempty"`
		Shell     *string `json:"shell,omitempty"`
	}{
		TaskId:    req.TaskId,
		Command:   req.Command,
		Container: req.Container,
		Publish:   req.Publish,
		Shell:     req.Shell,
	}
	ws.EmitWS("task", req.TaskId, "edited", editEvt)

	res, err := s.retryTaskInternal(ctx, &pb.RetryTaskRequest{TaskId: req.TaskId}, "R", false, retryOverrides{
		Inputs:    req.Inputs,
		Resources: req.Resources,
		Depends:   req.Depends,
	})
	if err == nil {
		details := requestDetails(req)
		details["new_task_id"] = res.GetTaskId()
		s.audit(ctx, "task.edit_and_retry", "task", req.TaskId, details)
	}
	return res, err
}

func (s *taskQueueServer) EditStepCommand(ctx context.Context, req *pb.EditStepCommandRequest) (*pb.EditStepCommandResponse, error) {
	// Compile the regexp once (if regexp mode) so a bad pattern fails fast
	// before we touch any DB rows.
	var re *regexp.Regexp
	if req.IsRegexp {
		var err error
		re, err = regexp.Compile(req.Find)
		if err != nil {
			return nil, fmt.Errorf("invalid regexp %q: %w", req.Find, err)
		}
	}

	// Scan every non-hidden, non-succeeded task in the step — not just
	// F. Historically this handler only touched F tasks and retried
	// them; the 2026-07-02 checkm2 crisis surfaced why that's not
	// enough. During an incident the operator wants to update the
	// command (or the container / resources / inputs) on tasks that
	// haven't failed yet (P/W/A/C/D/O/R) so they don't fail the same
	// way when they run. F tasks still get the extra retry step;
	// non-F tasks just get their row rewritten in place.
	rows, err := s.db.QueryContext(ctx,
		`SELECT task_id, command, status FROM task
		 WHERE step_id = $1 AND status <> 'S' AND NOT hidden`,
		req.StepId)
	if err != nil {
		return nil, fmt.Errorf("failed to query tasks for step %d: %w", req.StepId, err)
	}
	defer rows.Close()

	type candidate struct {
		taskID  int32
		command string
		status  string
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if rows.Scan(&c.taskID, &c.command, &c.status) == nil {
			candidates = append(candidates, c)
		}
	}
	rows.Close()

	if len(candidates) == 0 {
		return &pb.EditStepCommandResponse{}, nil
	}

	// Marshal the optional overrides once — reused per row.
	var containerOverride *string
	if req.Container != nil {
		containerOverride = req.Container
	}
	var resourcesOverride *pb.StringList
	if req.Resources != nil {
		resourcesOverride = req.Resources
	}
	var inputsOverride *pb.StringList
	if req.Inputs != nil {
		inputsOverride = req.Inputs
	}

	var newTaskIDs []int32
	var edited int32
	for _, c := range candidates {
		var newCmd string
		if re != nil {
			newCmd = re.ReplaceAllString(c.command, req.Replace)
		} else {
			newCmd = strings.ReplaceAll(c.command, req.Find, req.Replace)
		}
		commandChanged := newCmd != c.command
		anyOverride := containerOverride != nil || resourcesOverride != nil || inputsOverride != nil
		if !commandChanged && !anyOverride {
			continue // nothing to do for this row
		}

		if c.status == "F" {
			// For F tasks, defer to EditAndRetryTask — it UPDATEs the
			// parent's command/container/publish then retryTaskInternal
			// clones a fresh row with the parent's updated values +
			// any additional retry-scope overrides (inputs/resources/
			// depends). One call handles all three concerns.
			retryReq := &pb.EditAndRetryTaskRequest{
				TaskId:    c.taskID,
				Command:   newCmd,
				Container: containerOverride,
				Inputs:    inputsOverride,
				Resources: resourcesOverride,
			}
			resp, err := s.EditAndRetryTask(ctx, retryReq)
			if err != nil {
				log.Printf("⚠️ EditStepCommand: failed to edit+retry task %d: %v", c.taskID, err)
				continue
			}
			newTaskIDs = append(newTaskIDs, resp.TaskId)
			edited++
			continue
		}

		// Non-F path: UPDATE the task row in place. No clone, no retry.
		// The task's own worker (if any is holding it) won't see the
		// change until it next fetches — that's the operator's call.
		sets := []string{"modified_at = NOW()"}
		args := []any{}
		if commandChanged {
			args = append(args, newCmd)
			sets = append(sets, fmt.Sprintf("command = $%d", len(args)))
		}
		if containerOverride != nil {
			args = append(args, *containerOverride)
			sets = append(sets, fmt.Sprintf("container = $%d", len(args)))
		}
		if resourcesOverride != nil {
			args = append(args, pq.Array(resourcesOverride.Values))
			sets = append(sets, fmt.Sprintf("resources = $%d", len(args)))
		}
		if inputsOverride != nil {
			args = append(args, pq.Array(inputsOverride.Values))
			sets = append(sets, fmt.Sprintf("input = $%d", len(args)))
		}
		if len(sets) == 1 {
			// Only modified_at would change — skip, otherwise we'd
			// bump modified_at on rows we're not actually editing.
			continue
		}
		args = append(args, c.taskID)
		q := fmt.Sprintf(`UPDATE task SET %s WHERE task_id = $%d AND NOT hidden`,
			strings.Join(sets, ", "), len(args))
		if _, err := s.db.ExecContext(ctx, q, args...); err != nil {
			log.Printf("⚠️ EditStepCommand: failed to update task %d in-place: %v", c.taskID, err)
			continue
		}
		edited++
	}

	log.Printf("✏️ EditStepCommand: step %d — %d tasks touched (%d F retried, %d in-place)",
		req.StepId, edited, len(newTaskIDs), int(edited)-len(newTaskIDs))
	details := requestDetails(req)
	details["edited_count"] = edited
	details["new_task_ids"] = newTaskIDs
	s.audit(ctx, "step.edit_command", "step", req.StepId, details)
	return &pb.EditStepCommandResponse{
		EditedCount: edited,
		NewTaskIds:  newTaskIDs,
	}, nil
}

func (s *taskQueueServer) SendTaskLogs(stream pb.TaskQueue_SendTaskLogsServer) error {
	var taskID int32
	var registered bool
	legacy, _ := stream.Context().Value(legacyLogWriterKey).(bool)
	legacyChecked := map[int32]bool{}
	for {
		logEntry, err := stream.Recv()
		if err != nil {
			if err.Error() == "EOF" {
				// Signal that log stream is done for this task
				if registered {
					if ch, ok := s.activeLogStreams.LoadAndDelete(taskID); ok {
						close(ch.(chan struct{}))
					}
				}
				return stream.SendAndClose(&pb.Ack{Success: true})
			}
			if registered {
				if ch, ok := s.activeLogStreams.LoadAndDelete(taskID); ok {
					close(ch.(chan struct{}))
				}
			}
			return err
		}
		if legacy && !legacyChecked[logEntry.TaskId] {
			if !legacyLogWriterAllowed(s.db, logEntry.TaskId) {
				return status.Error(codes.Unauthenticated, "missing token")
			}
			log.Printf("⚠️ Task %d: log stream without a token from a pre-v1.0 worker; upgrade the worker", logEntry.TaskId)
			legacyChecked[logEntry.TaskId] = true
		}
		// Register log stream on first message
		if !registered {
			taskID = logEntry.TaskId
			ch := make(chan struct{})
			s.activeLogStreams.Store(taskID, ch)
			registered = true
		}
		logPath := getLogPath(logEntry.TaskId, logEntry.LogType, s.logRoot)
		file, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if err != nil {
			return fmt.Errorf("failed to open log file: %w", err)
		}
		fmt.Fprintln(file, logEntry.LogText)
		file.Close()
	}
}

func (s *taskQueueServer) StreamTaskLogsErr(req *pb.TaskId, stream pb.TaskQueue_StreamTaskLogsErrServer) error {
	var status string
	fmt.Printf("Streaming logs for task %v\n", req.TaskId)
	logPath := getLogPath(req.TaskId, "stderr", s.logRoot)

	// Configure tail to follow the file in follow mode
	t, err := tail.TailFile(logPath, tail.Config{
		Follow:    true,  // keep reading new appended lines
		ReOpen:    true,  // reopen file automatically if rotated
		MustExist: false, // do not block if file does not exist yet
		Poll:      true,  // use polling instead of inotify for compatibility
	})
	if err != nil {
		return fmt.Errorf("failed to tail file: %w", err)
	}
	defer t.Cleanup()

	for {
		select {
		case line, ok := <-t.Lines:
			if !ok {
				fmt.Println("tail.Lines channel closed, stopping stream")
				return nil
			}

			// Send the log line to the client
			err := stream.Send(&pb.TaskLog{
				TaskId:  req.TaskId,
				LogType: "stderr",
				LogText: line.Text,
			})
			if err != nil {
				return err
			}

		case <-time.After(500 * time.Millisecond):
			// Periodically check if the task is finished
			err := s.db.QueryRow(`SELECT status FROM task WHERE task_id = $1`, req.TaskId).Scan(&status)
			if err != nil {
				return fmt.Errorf("failed to query task status: %w", err)
			}
			if status == "S" || status == "F" {
				log.Printf("Task %d is finished (success or failed).", req.TaskId)
				return nil
			}
		}
	}
}

func (s *taskQueueServer) StreamTaskLogsOutput(req *pb.TaskId, stream pb.TaskQueue_StreamTaskLogsOutputServer) error {
	var status string
	fmt.Printf("Streaming logs for task %v\n", req.TaskId)
	logPath := getLogPath(req.TaskId, "stdout", s.logRoot)

	// Configure tail to follow the file in follow mode
	t, err := tail.TailFile(logPath, tail.Config{
		Follow:    true,  // keep reading new appended lines
		ReOpen:    true,  // reopen file automatically if rotated
		MustExist: false, // do not block if file does not exist yet
		Poll:      true,  // use polling instead of inotify for compatibility
	})
	if err != nil {
		return fmt.Errorf("failed to tail file: %w", err)
	}
	defer t.Cleanup()

	for {
		select {
		case line, ok := <-t.Lines:
			if !ok {
				fmt.Println("tail.Lines channel closed, stopping stream")
				return nil
			}

			// Send the log line to the client
			err := stream.Send(&pb.TaskLog{
				TaskId:  req.TaskId,
				LogType: "stdout",
				LogText: line.Text,
			})
			if err != nil {
				return err
			}

		case <-time.After(500 * time.Millisecond):
			// Periodically check if the task is finished
			err := s.db.QueryRow(`SELECT status FROM task WHERE task_id = $1`, req.TaskId).Scan(&status)
			if err != nil {
				return fmt.Errorf("failed to query task status: %w", err)
			}
			if status == "S" || status == "F" {
				log.Printf("Task %d is finished (success or failed).", req.TaskId)
				return nil
			}
		}
	}
}

// totalLines = number of lines to return
// skipFromEnd = number of lines to skip from the end (for "load more")
func tailLines(path string, totalLines int, skipFromEnd int) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	// Use a ring buffer to keep only the last (totalLines + skipFromEnd) lines
	need := totalLines + skipFromEnd
	ring := make([]string, 0, need+1)
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		if len(ring) < need {
			ring = append(ring, scanner.Text())
		} else {
			// Shift left and append (ring buffer)
			copy(ring, ring[1:])
			ring[need-1] = scanner.Text()
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	// Calculate the range to return
	end := len(ring) - skipFromEnd
	start := end - totalLines
	if start < 0 {
		start = 0
	}
	if end < 0 {
		end = 0
	}
	if end > len(ring) {
		end = len(ring)
	}

	return ring[start:end], nil
}

func (s *taskQueueServer) GetLogsChunk(ctx context.Context, req *pb.GetLogsRequest) (*pb.LogChunkList, error) {
	var result []*pb.LogChunk

	// Iterate over each requested task ID
	for _, taskId := range req.TaskIds {
		skip := 0
		// If a skip value is provided, use it to skip lines from the end of the log
		if req.SkipFromEnd != nil {
			skip = int(*req.SkipFromEnd)
		}

		// If the requested log type is stdout, fetch only stdout logs
		if req.LogType != nil && *req.LogType == "stdout" {
			stdoutPath := getLogPath(taskId, "stdout", s.logRoot)
			stdoutTail, _ := tailLines(stdoutPath, int(req.ChunkSize), skip) // Read last chunk of stdout log lines
			result = append(result, &pb.LogChunk{
				TaskId: taskId,
				Stdout: stdoutTail,
			})

			// If the requested log type is stderr, fetch only stderr logs
		} else if req.LogType != nil && *req.LogType == "stderr" {
			stderrPath := getLogPath(taskId, "stderr", s.logRoot)
			stderrTail, _ := tailLines(stderrPath, int(req.ChunkSize), skip) // Read last chunk of stderr log lines
			result = append(result, &pb.LogChunk{
				TaskId: taskId,
				Stderr: stderrTail,
			})

			// If no specific log type is requested, fetch both stdout and stderr logs
		} else {
			stdoutPath := getLogPath(taskId, "stdout", s.logRoot)
			stderrPath := getLogPath(taskId, "stderr", s.logRoot)
			stdoutTail, _ := tailLines(stdoutPath, int(req.ChunkSize), skip) // Read last chunk of stdout log lines
			stderrTail, _ := tailLines(stderrPath, int(req.ChunkSize), skip) // Read last chunk of stderr log lines
			result = append(result, &pb.LogChunk{
				TaskId: taskId,
				Stdout: stdoutTail,
				Stderr: stderrTail,
			})
		}
	}

	// Return the list of log chunks for all requested tasks
	return &pb.LogChunkList{Logs: result}, nil
}

// tryRecoverWorkerRegion tries to find a region for a worker that registered without one.
// It queries all providers and their regions, comparing worker names returned by List(location).
func (s *taskQueueServer) tryRecoverWorkerRegion(workerID int32, name string) {
	log.Printf("🔍 Attempting to recover region for worker %s (%d)", name, workerID)

	for pid, provider := range s.providers {
		regions, err := s.db.Query(`
            SELECT r.region_name
            FROM region r
            WHERE r.provider_id = $1
        `, pid)
		if err != nil {
			log.Printf("⚠️ Failed to query regions for provider %d: %v", pid, err)
			continue
		}

		for regions.Next() {
			var regionName string
			if err := regions.Scan(&regionName); err != nil {
				log.Printf("⚠️ Failed to scan region: %v", err)
				continue
			}

			workers, err := provider.List(regionName)
			if err != nil {
				log.Printf("⚠️ Provider %d region %s listing failed: %v", pid, regionName, err)
				continue
			}

			if _, exists := workers[name]; exists {
				// Found a match: update worker region_id
				_, err := s.db.Exec(`
                    UPDATE worker
                    SET region_id = r.region_id
                    FROM region r
                    WHERE r.region_name = $1
                      AND r.provider_id = $2
                      AND worker.worker_id = $3
                `, regionName, pid, workerID)
				if err != nil {
					log.Printf("⚠️ Failed to update region for worker %s (%d): %v", name, workerID, err)
				} else {
					log.Printf("✅ Worker %s (%d) successfully reattached to region %s (provider %d)",
						name, workerID, regionName, pid)
				}
				regions.Close()
				return
			}
		}
		regions.Close()
	}

	log.Printf("❌ Could not recover region for worker %s (%d)", name, workerID)
}

func (s *taskQueueServer) RegisterWorker(ctx context.Context, req *pb.WorkerInfo) (*pb.WorkerId, error) {
	var workerID int32
	var keptTaskIDs []int32 // re-registration: tasks the client re-attaches to
	var isPermanent bool
	var recoveryNeeded bool

	tx, err := s.db.Begin()
	if err != nil {
		log.Printf("⚠️ Failed to start transaction: %v", err)
		return nil, fmt.Errorf("failed to start transaction: %w", err)
	}
	defer tx.Rollback()

	// Debug: log incoming provider/region (including nil) to diagnose missing region assignment
	funcStr := func(p *string) string {
		if p == nil {
			return "<nil>"
		}
		if strings.TrimSpace(*p) == "" {
			return "<empty>"
		}
		return *p
	}
	log.Printf("🔎 RegisterWorker request: name=%s provider=%s region=%s isPermanent=%v",
		req.Name, funcStr(req.Provider), funcStr(req.Region),
		(req.IsPermanent != nil && *req.IsPermanent))

	// **Check if worker already exists**
	err = tx.QueryRow(`SELECT worker_id,is_permanent FROM worker WHERE worker_name = $1 AND deleted_at IS NULL`, req.Name).Scan(&workerID, &isPermanent)
	if err == sql.ErrNoRows {
		if req.IsPermanent != nil {
			isPermanent = *req.IsPermanent
		} else {
			isPermanent = false
		}
		// **Worker doesn't exist, create a new worker ID**
		if req.Provider != nil && req.Region != nil {
			var regionID int32
			errLookup := tx.QueryRow(`SELECT r.region_id FROM region r
			JOIN provider p ON r.provider_id=p.provider_id
			WHERE p.provider_name||'.'||p.config_name=$1 AND r.region_name=$2`, *req.Provider, *req.Region).Scan(&regionID)
			if errLookup == nil {
				// Insert new region
				err = tx.QueryRow(`INSERT INTO worker (worker_name, concurrency, status, is_permanent, region_id, last_ping)
						VALUES ($1, $2, 'R', $3, $4, NOW()) RETURNING worker_id`,
					req.Name, req.Concurrency, isPermanent, regionID).Scan(&workerID)
			} else {
				// --- in RegisterWorker(), after failed region lookup ---
				log.Printf("⚠️ Region lookup failed for %s (%v): registering without region", req.Name, errLookup)
				err = tx.QueryRow(`
					INSERT INTO worker (worker_name, concurrency, status, is_permanent, last_ping)
					VALUES ($1, $2, 'R', $3, NOW())
					RETURNING worker_id
				`, req.Name, req.Concurrency, isPermanent).Scan(&workerID)
				if err != nil {
					tx.Rollback()
					return nil, fmt.Errorf("failed to register worker %s without region: %v", req.Name, err)
				}
				if !isPermanent {
					recoveryNeeded = true
				}
			}
		} else {
			// Log missing provider/region path
			log.Printf("⚠️ RegisterWorker: missing provider/region for %s (provider=%s, region=%s) — registering without region",
				req.Name, funcStr(req.Provider), funcStr(req.Region))
			err = tx.QueryRow(`INSERT INTO worker (worker_name, concurrency, status, is_permanent, last_ping)
							VALUES ($1, $2, 'R', $3, NOW()) RETURNING worker_id`,
				req.Name, req.Concurrency, isPermanent).Scan(&workerID)
		}
		if err != nil {
			log.Printf("⚠️ Failed to create worker: %v", err)
			return nil, fmt.Errorf("failed to create worker: %w", err)
		}
		log.Printf("✅ Registered new worker %s with ID %d", req.Name, workerID)
	} else if err != nil {
		log.Printf("⚠️ Failed to check existing worker: %v", err)
		return nil, fmt.Errorf("failed to check existing worker: %w", err)
	} else {
		// **Worker already exists, update concurrency & last ping**
		//_, err = tx.Exec(`UPDATE worker SET concurrency = $1, last_ping = NOW() WHERE worker_id = $2`, req.Concurrency, workerID)
		//if err != nil {
		//	log.Printf("⚠️ Failed to update worker %s: %v", req.Name, err)
		//	return nil, fmt.Errorf("failed to update worker: %w", err)
		//}
		// Collect the tasks the previous client process held. Those whose
		// container the new process found still on the worker
		// (running_task_ids) stay assigned: it re-attaches to them. The
		// others are failed after commit using UpdateTaskStatus. A tasks
		// stay: the new process receives them on its next ping.
		rows, err := tx.Query(`SELECT task_id, COALESCE(task_id = ANY($2), false) FROM task
			WHERE status IN ('C','D','O','R','U','V') AND worker_id=$1 AND NOT hidden`, workerID, pq.Array(req.RunningTaskIds))
		if err != nil {
			return nil, fmt.Errorf("failed to list tasks that were running when client %d crashed: %w", workerID, err)
		}
		defer rows.Close()
		var failedTaskIDs []int32
		for rows.Next() {
			var id int32
			var kept bool
			if err := rows.Scan(&id, &kept); err != nil {
				return nil, fmt.Errorf("failed to scan running task for worker %d: %w", workerID, err)
			}
			if kept {
				keptTaskIDs = append(keptTaskIDs, id)
			} else {
				failedTaskIDs = append(failedTaskIDs, id)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("error iterating running tasks for worker %d: %w", workerID, err)
		}

		// Store the list on the context so we can use it after commit
		ctx = context.WithValue(ctx, struct{ k string }{"reRegFailTaskIDs"}, failedTaskIDs)

		log.Printf("✅ Worker %s already registered, sending back id %d", req.Name, workerID)
	}

	// Persist the worker's reported build identity. Done as a single UPDATE
	// after the create/find branches so we don't have to thread the fields
	// through every INSERT path. NULLs (pre-Phase-I workers) leave existing
	// columns untouched. See specs/worker_autoupgrade.md.
	if req.Version != nil || req.Commit != nil || req.BuildArch != nil {
		if _, err := tx.Exec(`
			UPDATE worker
			   SET version    = COALESCE($2, version),
			       commit_sha = COALESCE($3, commit_sha),
			       build_arch = COALESCE($4, build_arch)
			 WHERE worker_id = $1
		`, workerID, req.Version, req.Commit, req.BuildArch); err != nil {
			log.Printf("⚠️ Failed to persist build identity for worker %d: %v", workerID, err)
		}
	}
	// Phase II: a worker re-registering on the server's own commit means
	// the requested upgrade has landed — clear the pending request so the
	// next ping doesn't re-fire the upgrade flow. Only act when we have
	// both commits in hand.
	if req.Commit != nil && *req.Commit != "" {
		if sc := s.serverCommit(); sc != "" && *req.Commit == sc {
			if _, err := tx.Exec(`
				UPDATE worker SET upgrade_requested = NULL
				 WHERE worker_id = $1 AND upgrade_requested IS NOT NULL
			`, workerID); err != nil {
				log.Printf("⚠️ Failed to clear upgrade_requested for worker %d: %v", workerID, err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		log.Printf("⚠️ Failed to commit worker registration: %v", err)
		return nil, fmt.Errorf("failed to commit worker registration: %w", err)
	}

	// Ensure status goes through UpdateWorkerStatus (and emits WS)
	if _, err := s.UpdateWorkerStatus(context.Background(), &pb.WorkerStatus{WorkerId: workerID, Status: "R"}); err != nil {
		log.Printf("⚠️ Failed to set worker %d status to 'R' via UpdateWorkerStatus: %v", workerID, err)
	}

	// After successful tx.Commit(), if recoveryNeeded, launch the recovery goroutine
	if recoveryNeeded {
		go s.tryRecoverWorkerRegion(workerID, req.Name)
	}

	// After committing, fail previously active tasks via UpdateTaskStatus so that retries/WS/stats are handled uniformly.
	// failure_class="eviction": the worker disappeared / re-registered out from under the task; the task didn't get a fair
	// chance, so the retry-decision path doesn't advance the resource-escalation curve.
	if v := ctx.Value(struct{ k string }{"reRegFailTaskIDs"}); v != nil {
		if ids, ok := v.([]int32); ok {
			eviction := "eviction"
			auditCtx := withSchedulerActor(context.Background(), fmt.Sprintf("worker %d re-registration", workerID))
			for _, tid := range ids {
				if _, upErr := s.UpdateTaskStatus(auditCtx, &pb.TaskStatusUpdate{TaskId: tid, NewStatus: "F", FreeRetry: proto.Bool(true), FailureClass: &eviction}); upErr != nil {
					log.Printf("❌ failed to set task %d to 'F' on worker re-registration: %v", tid, upErr)
				} else {
					log.Printf("🔄 task %d failed due to worker %d re-registration", tid, workerID)
					// Append a synthetic stderr line to the task log explaining the cause
					func() {
						logPath := getLogPath(tid, "stderr", s.logRoot)
						f, ferr := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
						if ferr != nil {
							log.Printf("⚠️ failed to open stderr log for task %d: %v", tid, ferr)
							return
						}
						defer f.Close()
						ts := time.Now().UTC().Format(time.RFC3339)
						fmt.Fprintf(f, "%s scitq-server: worker %d re-registered while task was active; marking task as failed and retrying if allowed.\n", ts, workerID)
					}()
				}
			}
		}
	}

	s.watchdog.WorkerRegistered(workerID, isPermanent)

	// GPU count cross-check. The worker reports its host-measured
	// nvidia-smi count; a provider flavor carries the theoretical
	// count from the provider catalog. Mismatch usually means catalog
	// drift (the updater misread a GPU SKU). Emit a W-level
	// worker_event so the operator sees it on the worker's badge
	// without overriding the catalog — auto-override on a single
	// worker's report would mis-correct a per-VM hardware fault
	// (broken GPU on one host of an otherwise healthy flavor) into a
	// fleet-wide downgrade. A local flavor is the host's own and
	// RegisterSpecifications syncs it from the same count, so it is
	// left out. Skip when the worker reported nothing (legacy client).
	if req.GpuCount != nil {
		var theoretical sql.NullInt32
		_ = s.db.QueryRow(`
			SELECT f.gpu_count
			FROM worker w
			JOIN flavor f ON f.flavor_id = w.flavor_id
			LEFT JOIN provider p ON p.provider_id = f.provider_id
			WHERE w.worker_id = $1 AND p.provider_name IS DISTINCT FROM 'local'
		`, workerID).Scan(&theoretical)
		measured := *req.GpuCount
		if theoretical.Valid && theoretical.Int32 != measured {
			msg := fmt.Sprintf(
				"flavor catalog reports gpu_count=%d but host nvidia-smi reports %d",
				theoretical.Int32, measured)
			details := fmt.Sprintf(
				`{"theoretical": %d, "measured": %d}`,
				theoretical.Int32, measured)
			if _, werr := s.db.Exec(`
				INSERT INTO worker_event (worker_id, event_class, level, message, details_json)
				VALUES ($1, 'gpu_count_mismatch', 'W', $2, $3::jsonb)
			`, workerID, msg, details); werr != nil {
				log.Printf("⚠️ Failed to record gpu_count mismatch event for worker %d: %v", workerID, werr)
			}
		}
	}

	// **Trigger task assignment**
	s.triggerAssign()

	return &pb.WorkerId{WorkerId: workerID, KeptTaskIds: keptTaskIDs}, nil
}

// FetchWorkersForWatchdog reads workers and builds WorkerInfo list
func FetchWorkersForWatchdog(ctx context.Context, db *sql.DB) ([]watchdog.WorkerInfo, error) {
	// Example: adapt fields if needed
	rows, err := db.QueryContext(ctx, `
        SELECT w.worker_id, w.status, w.is_permanent,
               COALESCE(t.active_tasks, 0) as active_tasks,
               (SELECT MAX(t2.modified_at) FROM task t2 where t2.worker_id=w.worker_id AND t2.status in ('F','S')) as last_not_idle
        FROM worker w
        LEFT JOIN (
            SELECT worker_id, COUNT(*) as active_tasks
            FROM task
            WHERE status IN ('A', 'C', 'D', 'O', 'R') AND NOT hidden
            GROUP BY worker_id
        ) t ON w.worker_id = t.worker_id
        WHERE w.deleted_at IS NULL
    `)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch workers: %w", err)
	}
	defer rows.Close()

	var workers []watchdog.WorkerInfo

	for rows.Next() {
		var workerID int32
		var status string
		var isPermanent bool
		var activeTasks int
		var lastNotIdle *time.Time
		var lastNotIdleProxy sql.NullTime

		err := rows.Scan(&workerID, &status, &isPermanent, &activeTasks, &lastNotIdleProxy)
		if err != nil {
			return nil, fmt.Errorf("failed to scan worker row: %w", err)
		}
		if lastNotIdleProxy.Valid {
			lastNotIdle = &lastNotIdleProxy.Time
		}

		workers = append(workers, watchdog.WorkerInfo{
			WorkerID:    workerID,
			Status:      status,
			IsPermanent: isPermanent,
			ActiveTasks: activeTasks,
			LastNotIdle: lastNotIdle,
		})
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating over worker rows: %w", err)
	}

	return workers, nil
}

func (s *taskQueueServer) CreateWorker(ctx context.Context, req *pb.WorkerRequest) (*pb.WorkerIds, error) {
	if err := s.refuseIfGating("CreateWorker"); err != nil {
		return nil, err
	}
	var workerDetailsList []*pb.WorkerDetails
	var jobs []Job

	for req.Number > 0 {
		req.Number--

		tx, err := s.db.Begin()
		if err != nil {
			log.Printf("⚠️ Failed to start transaction: %v", err)
			return nil, fmt.Errorf("failed to start transaction: %w", err)
		}

		var workerID int32
		var workerName string
		var providerID int32
		var regionName string
		var flavorName string
		var provider string
		var cpu int32
		var memory float32
		var gpuCount sql.NullInt32
		var stepName sql.NullString

		err = tx.QueryRow(`WITH insertquery AS (
			INSERT INTO worker (step_id, worker_name, concurrency, prefetch, flavor_id, region_id, is_permanent, status, swap_proportion, extra_storage_gb, extra_storage_type)
			VALUES (NULLIF($1,0), $6 || 'worker' || CURRVAL('worker_worker_id_seq'), $2, $3, $4, $5, FALSE, 'I', $7, $8, $9)
			RETURNING worker_id, worker_name, region_id, flavor_id, step_id
		)
		SELECT iq.worker_id, iq.worker_name, r.provider_id, p.provider_name||'.'||p.config_name, r.region_name, f.flavor_name, f.cpu, f.mem, f.gpu_count, s.step_name
		FROM insertquery iq
		JOIN region r ON iq.region_id = r.region_id
		JOIN flavor f ON iq.flavor_id = f.flavor_id
		JOIN provider p ON r.provider_id = p.provider_id
		LEFT JOIN step s ON s.step_id = iq.step_id`,
			req.StepId, req.Concurrency, req.Prefetch, req.FlavorId, req.RegionId, s.cfg.Scitq.ServerName, req.SwapProportion, req.ExtraStorageGb, req.ExtraStorageType).Scan(
			&workerID, &workerName, &providerID, &provider, &regionName, &flavorName, &cpu, &memory, &gpuCount, &stepName)
		if err != nil {
			tx.Rollback()
			return nil, fmt.Errorf(
				"failed to register worker [step:%d, concurrency:%d, flavor:%d, region:%d]: %w",
				req.StepId, req.Concurrency, req.FlavorId, req.RegionId, err)
		}

		var jobID int32
		jobID, err = s.createJob(ctx, tx, workerID, "C", req.RegionId, defaultJobRetry, &req.FlavorId)
		if err != nil {
			tx.Rollback()
			return nil, err
		}

		s.qm.RegisterLaunch(regionName, provider, cpu, memory)

		job := Job{
			JobID:            jobID,
			WorkerID:         workerID,
			WorkerName:       workerName,
			ProviderID:       providerID,
			ProviderName:     provider,
			Region:           regionName,
			Flavor:           flavorName,
			HasGPU:           gpuCount.Valid && gpuCount.Int32 > 0,
			Image:            req.Image,
			GPUImage:         req.GpuImage,
			SwapProportion:   req.SwapProportion,
			ExtraStorageGB:   req.ExtraStorageGb,
			ExtraStorageType: req.ExtraStorageType,
			Action:           'C',
			Retry:            defaultJobRetry,
			Timeout:          defaultJobTimeout,
		}
		jobs = append(jobs, job)

		workerDetailsList = append(workerDetailsList, &pb.WorkerDetails{
			WorkerId:   workerID,
			WorkerName: workerName,
			JobId:      jobID,
		})

		if err := tx.Commit(); err != nil {
			log.Printf("⚠️ Failed to commit worker registration: %v", err)
			return nil, fmt.Errorf("failed to commit worker registration: %w", err)
		}
		// Seed watchdog supervision right away so stuck installs are cleaned up
		s.watchdog.WorkerSpawned(workerID, false)

		type workerPayload struct {
			WorkerId    int32  `json:"workerId"`
			Name        string `json:"name"`
			StepName    string `json:"stepName"`
			StepId      *int32 `json:"stepId,omitempty"`
			Concurrency int32  `json:"concurrency"`
			Prefetch    int32  `json:"prefetch"`
			Status      string `json:"status"`
		}

		type jobPayload struct {
			JobId      int32     `json:"jobId"`
			Action     string    `json:"action,omitempty"`
			Status     string    `json:"status,omitempty"`
			WorkerID   int32     `json:"workerId,omitempty"`
			ModifiedAt time.Time `json:"modifiedAt,omitempty"`
		}

		var stepDisplayName string
		if stepName.Valid {
			stepDisplayName = stepName.String
		}
		ws.EmitWS("worker", workerID, "created", struct {
			Worker workerPayload `json:"worker"`
			Job    jobPayload    `json:"job"`
		}{
			Worker: workerPayload{
				WorkerId:    workerID,
				Name:        workerName,
				StepName:    stepDisplayName,
				StepId:      req.StepId,
				Concurrency: req.Concurrency,
				// Was `req.Concurrency` — copy-paste bug that made the
				// worker/created WS payload lie about the prefetch value
				// (UI showed prefetch=concurrency until refresh). The DB
				// row was written correctly; only the broadcast was off.
				Prefetch: req.Prefetch,
				Status:   "P",
			},
			Job: jobPayload{
				JobId:      jobID,
				Action:     "C",
				Status:     "P",
				WorkerID:   workerID,
				ModifiedAt: time.Now(),
			},
		})
	}

	for _, job := range jobs {
		s.addJob(job)
	}

	for _, wd := range workerDetailsList {
		s.audit(ctx, "worker.deploy", "worker", wd.WorkerId, requestDetails(req))
	}
	s.triggerAssign()

	return &pb.WorkerIds{
		WorkersDetails: workerDetailsList,
	}, nil
}

func (s *taskQueueServer) CreateWorkerByName(ctx context.Context, req *pb.CreateWorkerByNameRequest) (*pb.WorkerIds, error) {
	if err := s.refuseIfGating("CreateWorkerByName"); err != nil {
		return nil, err
	}
	// Resolve names to IDs via ListFlavors (same approach as CLI)
	regionFilter := "region is default"
	if req.Region != "" {
		regionFilter = fmt.Sprintf("region=%s", req.Region)
	}
	filter := fmt.Sprintf("provider=%s:flavor_name=%s:%s", req.Provider, req.Flavor, regionFilter)
	flavors, err := s.ListFlavors(ctx, &pb.ListFlavorsRequest{Limit: 1, Filter: filter})
	if err != nil {
		return nil, fmt.Errorf("failed to resolve flavor: %w", err)
	}
	if len(flavors.Flavors) == 0 {
		return nil, fmt.Errorf("no flavor found for provider=%s flavor=%s region=%s", req.Provider, req.Flavor, req.Region)
	}
	f := flavors.Flavors[0]
	count := req.Count
	if count == 0 {
		count = 1
	}
	concurrency := req.Concurrency
	if concurrency == 0 {
		concurrency = 1
	}
	return s.CreateWorker(ctx, &pb.WorkerRequest{
		ProviderId:  f.ProviderId,
		FlavorId:    f.FlavorId,
		RegionId:    f.RegionId,
		Number:      count,
		Concurrency: concurrency,
		Prefetch:    req.Prefetch,
		StepId:      req.StepId,
	})
}

func (s *taskQueueServer) GetWorkerStatuses(ctx context.Context, req *pb.WorkerStatusRequest) (*pb.WorkerStatusResponse, error) {
	var statuses []*pb.WorkerStatus

	for _, workerID := range req.WorkerIds {
		var status string

		err := s.db.QueryRow("SELECT status FROM worker WHERE worker_id = $1 AND deleted_at IS NULL", workerID).Scan(&status)
		if err != nil {
			log.Printf("⚠️ Error retrieving status for worker_id %d: %v", workerID, err)
			status = "unknown"
		}

		statuses = append(statuses, &pb.WorkerStatus{
			WorkerId: workerID,
			Status:   status,
		})
	}

	return &pb.WorkerStatusResponse{Statuses: statuses}, nil
}

func (s *taskQueueServer) UpdateWorker(ctx context.Context, req *pb.WorkerUpdateRequest) (*pb.Ack, error) {
	tx, err := s.db.Begin()
	if err != nil {
		log.Printf("⚠️ Failed to start transaction: %v", err)
		return nil, fmt.Errorf("failed to start transaction: %w", err)
	}
	defer tx.Rollback()

	query := "UPDATE worker SET "
	args := []interface{}{}
	sets := []string{}

	i := 1

	if req.ProviderId != nil {
		sets = append(sets, fmt.Sprintf("provider_id=$%d", i))
		args = append(args, req.GetProviderId())
		i++
	}
	if req.FlavorId != nil {
		sets = append(sets, fmt.Sprintf("flavor_id=$%d", i))
		args = append(args, req.GetFlavorId())
		i++
	}
	if req.RegionId != nil {
		sets = append(sets, fmt.Sprintf("region_id=$%d", i))
		args = append(args, req.GetRegionId())
		i++
	}
	if req.Concurrency != nil {
		sets = append(sets, fmt.Sprintf("concurrency=$%d", i))
		args = append(args, req.GetConcurrency())
		i++
	}
	if req.Prefetch != nil {
		sets = append(sets, fmt.Sprintf("prefetch=$%d", i))
		args = append(args, req.GetPrefetch())
		i++
	}
	if req.StepId != nil {
		sets = append(sets, fmt.Sprintf("step_id=$%d", i))
		args = append(args, req.GetStepId())
		i++
	} else if req.ClearStep != nil && *req.ClearStep {
		sets = append(sets, "step_id=NULL")
	}
	if req.IsPermanent != nil {
		sets = append(sets, fmt.Sprintf("is_permanent=$%d", i))
		args = append(args, req.GetIsPermanent())
		i++
	}
	if req.RecyclableScope != nil {
		sets = append(sets, fmt.Sprintf("recyclable_scope=$%d", i))
		args = append(args, req.GetRecyclableScope())
		i++
	}

	// max_cpu / max_mem update the worker's flavor row, not the worker
	// row. On the next ping, the new values get pushed back to the
	// client via TaskListAndOther.max_cpu / max_mem so the client can
	// resize its semaphore + per-task $CPU/$MEM without restart. If
	// these are the only fields in the request, len(sets) may be 0 —
	// we handle that case after running the flavor update.
	updateFlavor := req.MaxCpu != nil || req.MaxMem != nil

	if len(sets) == 0 && !updateFlavor {
		return &pb.Ack{Success: false}, fmt.Errorf("no fields provided to update")
	}

	if len(sets) > 0 {
		query += strings.Join(sets, ", ") + fmt.Sprintf(" WHERE worker_id=$%d AND deleted_at IS NULL", i)
		args = append(args, req.GetWorkerId())

		_, err = tx.Exec(query, args...)
		if err != nil {
			log.Printf("⚠️ Failed to execute update: %v", err)
			return &pb.Ack{Success: false}, fmt.Errorf("failed to update worker: %w", err)
		}
	}

	if updateFlavor {
		flavorSets := []string{}
		flavorArgs := []interface{}{}
		fi := 1
		if req.MaxCpu != nil {
			if req.GetMaxCpu() <= 0 {
				return &pb.Ack{Success: false}, fmt.Errorf("max_cpu must be > 0")
			}
			flavorSets = append(flavorSets, fmt.Sprintf("cpu=$%d", fi))
			flavorArgs = append(flavorArgs, req.GetMaxCpu())
			fi++
		}
		if req.MaxMem != nil {
			if req.GetMaxMem() <= 0 {
				return &pb.Ack{Success: false}, fmt.Errorf("max_mem must be > 0")
			}
			flavorSets = append(flavorSets, fmt.Sprintf("mem=$%d", fi))
			flavorArgs = append(flavorArgs, req.GetMaxMem())
			fi++
		}
		flavorArgs = append(flavorArgs, req.GetWorkerId())
		flavorQuery := fmt.Sprintf(
			"UPDATE flavor SET %s WHERE flavor_id = (SELECT flavor_id FROM worker WHERE worker_id=$%d)",
			strings.Join(flavorSets, ", "), fi,
		)
		if _, err = tx.Exec(flavorQuery, flavorArgs...); err != nil {
			log.Printf("⚠️ Failed to update flavor caps: %v", err)
			return &pb.Ack{Success: false}, fmt.Errorf("failed to update flavor caps: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		log.Printf("⚠️ Failed to commit transaction: %v", err)
		return &pb.Ack{Success: false}, fmt.Errorf("failed to commit transaction: %w", err)
	}

	// Notify watchdog of permanent flag change
	if req.IsPermanent != nil && s.watchdog != nil {
		s.watchdog.SetPermanent(req.GetWorkerId(), req.GetIsPermanent())
	}

	s.audit(ctx, "worker.update", "worker", req.WorkerId, requestDetails(req))
	s.triggerAssign()
	return &pb.Ack{Success: true}, nil
}

func (s *taskQueueServer) UserUpdateWorker(ctx context.Context, req *pb.WorkerUpdateRequest) (*pb.Ack, error) {
	if GetUserFromContext(ctx) == nil {
		return nil, status.Error(codes.PermissionDenied, "user authentication required")
	}
	if req.WorkerId == 0 {
		return nil, status.Error(codes.InvalidArgument, "worker_id is required")
	}

	if (req.WorkflowName != nil || req.StepName != nil) && req.StepId != nil {
		return nil, status.Error(codes.InvalidArgument, "provide either step_id or workflow_name/step_name, not both")
	}
	if req.StepName != nil && req.WorkflowName == nil {
		return nil, status.Error(codes.InvalidArgument, "workflow_name is required when step_name is provided")
	}
	if req.ClearStep != nil && *req.ClearStep && (req.StepId != nil || req.WorkflowName != nil || req.StepName != nil) {
		return nil, status.Error(codes.InvalidArgument, "clear_step is mutually exclusive with step_id / workflow_name / step_name")
	}

	tx, err := s.db.Begin()
	if err != nil {
		log.Printf("⚠️ Failed to start transaction: %v", err)
		return nil, fmt.Errorf("failed to start transaction: %w", err)
	}
	defer tx.Rollback()

	var resolvedStepID *int32
	if req.WorkflowName != nil {
		var stepID int32
		if req.StepName != nil {
			err = tx.QueryRow(`
				SELECT s.step_id
				FROM step s
				JOIN workflow w ON w.workflow_id = s.workflow_id
				WHERE w.workflow_name = $1 AND s.step_name = $2
				ORDER BY s.step_id ASC
				LIMIT 1
			`, req.GetWorkflowName(), req.GetStepName()).Scan(&stepID)
		} else {
			err = tx.QueryRow(`
				SELECT s.step_id
				FROM step s
				JOIN workflow w ON w.workflow_id = s.workflow_id
				WHERE w.workflow_name = $1
				ORDER BY s.step_id ASC
				LIMIT 1
			`, req.GetWorkflowName()).Scan(&stepID)
		}
		if err == sql.ErrNoRows {
			return nil, status.Error(codes.NotFound, "step not found for workflow")
		}
		if err != nil {
			return nil, fmt.Errorf("failed to resolve step: %w", err)
		}
		resolvedStepID = &stepID
	} else if req.StepId != nil {
		stepID := req.GetStepId()
		resolvedStepID = &stepID
	}

	query := "UPDATE worker SET "
	args := []interface{}{}
	sets := []string{}
	i := 1

	if req.Concurrency != nil {
		sets = append(sets, fmt.Sprintf("concurrency=$%d", i))
		args = append(args, req.GetConcurrency())
		i++
	}
	if req.Prefetch != nil {
		sets = append(sets, fmt.Sprintf("prefetch=$%d", i))
		args = append(args, req.GetPrefetch())
		i++
	}
	if resolvedStepID != nil {
		sets = append(sets, fmt.Sprintf("step_id=$%d", i))
		args = append(args, *resolvedStepID)
		i++
	} else if req.ClearStep != nil && *req.ClearStep {
		sets = append(sets, "step_id=NULL")
	}
	if req.IsPermanent != nil {
		sets = append(sets, fmt.Sprintf("is_permanent=$%d", i))
		args = append(args, req.GetIsPermanent())
		i++
	}
	if req.RecyclableScope != nil {
		sets = append(sets, fmt.Sprintf("recyclable_scope=$%d", i))
		args = append(args, req.GetRecyclableScope())
		i++
	}

	// max_cpu / max_mem update the worker's flavor row, not the worker
	// row. Mirrors the handling in UpdateWorker — both code paths must
	// accept these fields for the CLI (UserUpdateWorker) and admin
	// (UpdateWorker) paths to behave the same.
	updateFlavor := req.MaxCpu != nil || req.MaxMem != nil

	if len(sets) == 0 && !updateFlavor {
		return &pb.Ack{Success: false}, status.Error(codes.InvalidArgument, "no fields provided to update")
	}

	if len(sets) > 0 {
		query += strings.Join(sets, ", ") + fmt.Sprintf(" WHERE worker_id=$%d AND deleted_at IS NULL", i)
		args = append(args, req.GetWorkerId())

		_, err = tx.Exec(query, args...)
		if err != nil {
			log.Printf("⚠️ Failed to execute update: %v", err)
			return &pb.Ack{Success: false}, fmt.Errorf("failed to update worker: %w", err)
		}
	}

	if updateFlavor {
		flavorSets := []string{}
		flavorArgs := []interface{}{}
		fi := 1
		if req.MaxCpu != nil {
			if req.GetMaxCpu() <= 0 {
				return &pb.Ack{Success: false}, status.Error(codes.InvalidArgument, "max_cpu must be > 0")
			}
			flavorSets = append(flavorSets, fmt.Sprintf("cpu=$%d", fi))
			flavorArgs = append(flavorArgs, req.GetMaxCpu())
			fi++
		}
		if req.MaxMem != nil {
			if req.GetMaxMem() <= 0 {
				return &pb.Ack{Success: false}, status.Error(codes.InvalidArgument, "max_mem must be > 0")
			}
			flavorSets = append(flavorSets, fmt.Sprintf("mem=$%d", fi))
			flavorArgs = append(flavorArgs, req.GetMaxMem())
			fi++
		}
		flavorArgs = append(flavorArgs, req.GetWorkerId())
		flavorQuery := fmt.Sprintf(
			"UPDATE flavor SET %s WHERE flavor_id = (SELECT flavor_id FROM worker WHERE worker_id=$%d)",
			strings.Join(flavorSets, ", "), fi,
		)
		if _, err = tx.Exec(flavorQuery, flavorArgs...); err != nil {
			log.Printf("⚠️ Failed to update flavor caps: %v", err)
			return &pb.Ack{Success: false}, fmt.Errorf("failed to update flavor caps: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		log.Printf("⚠️ Failed to commit transaction: %v", err)
		return &pb.Ack{Success: false}, fmt.Errorf("failed to commit transaction: %w", err)
	}

	// Notify watchdog of permanent flag change
	if req.IsPermanent != nil && s.watchdog != nil {
		s.watchdog.SetPermanent(req.GetWorkerId(), req.GetIsPermanent())
	}

	s.audit(ctx, "worker.update", "worker", req.WorkerId, requestDetails(req))
	s.triggerAssign()
	return &pb.Ack{Success: true}, nil
}

// ResetWorkerCounters lets the operator dismiss persistent
// "needs attention" signal on a worker without writing SQL. Two
// orthogonal flags:
//   - clear_failures: bumps worker.failures_cleared_at; ListWorkers'
//     recent_failures subquery uses GREATEST(last_S_modified_at,
//     failures_cleared_at) as the lower bound, so older F-tasks drop
//     out of the count without being deleted.
//   - clear_warnings: marks every unread W-level worker_event for this
//     worker as acknowledged. The UI's pending_warnings (count of
//     unacked W events) falls to 0 and the warn badge reverts to ⓘ.
//
// Either or both may be set in a single call; both no-ops if neither
// is true. Auth: any signed-in user — same level as UserUpdateWorker.
func (s *taskQueueServer) ResetWorkerCounters(ctx context.Context, req *pb.ResetWorkerCountersRequest) (*pb.Ack, error) {
	if GetUserFromContext(ctx) == nil {
		return nil, status.Error(codes.PermissionDenied, "user authentication required")
	}
	if req.WorkerId == 0 {
		return nil, status.Error(codes.InvalidArgument, "worker_id is required")
	}
	if !req.ClearFailures && !req.ClearWarnings && !req.ClearSuccesses {
		return &pb.Ack{Success: true}, nil
	}

	if req.ClearFailures {
		if _, err := s.db.Exec(`
			UPDATE worker SET failures_cleared_at = NOW()
			WHERE worker_id = $1 AND deleted_at IS NULL
		`, req.WorkerId); err != nil {
			return nil, fmt.Errorf("failed to clear failures: %w", err)
		}
	}
	if req.ClearSuccesses {
		if _, err := s.db.Exec(`
			UPDATE worker SET successes_cleared_at = NOW()
			WHERE worker_id = $1 AND deleted_at IS NULL
		`, req.WorkerId); err != nil {
			return nil, fmt.Errorf("failed to clear successes: %w", err)
		}
	}
	if req.ClearWarnings {
		if _, err := s.db.Exec(`
			UPDATE worker_event
			   SET acknowledged_at = NOW()
			 WHERE worker_id = $1
			   AND level = 'W'
			   AND acknowledged_at IS NULL
		`, req.WorkerId); err != nil {
			return nil, fmt.Errorf("failed to clear warnings: %w", err)
		}
	}

	// Nudge any open UI: re-broadcast the worker so its counters refresh
	// without waiting for the next list-poll. The payload is intentionally
	// thin — the UI's WS handler does a full re-fetch on 'reset' events.
	ws.EmitWS("worker", req.WorkerId, "reset", map[string]any{
		"workerId":       req.WorkerId,
		"clearFailures":  req.ClearFailures,
		"clearSuccesses": req.ClearSuccesses,
		"clearWarnings":  req.ClearWarnings,
	})
	return &pb.Ack{Success: true}, nil
}

func (s *taskQueueServer) DeleteWorker(ctx context.Context, req *pb.WorkerDeletion) (*pb.JobId, error) {
	if err := s.refuseIfGating("DeleteWorker"); err != nil {
		return nil, err
	}
	var job Job

	tx, err := s.db.Begin()
	if err != nil {
		log.Printf("⚠️ Failed to start transaction: %v", err)
		return nil, fmt.Errorf("failed to start transaction: %w", err)
	}
	defer tx.Rollback()

	var workerName string
	var providerId int32
	var regionId int32
	var regionName string
	var is_permanent bool
	var statusStr string
	err = tx.QueryRow(`SELECT w.worker_name, r.provider_id, r.region_id, r.region_name, w.is_permanent, w.status FROM worker w
	JOIN region r ON w.region_id=r.region_id
	WHERE w.worker_id=$1 AND w.deleted_at IS NULL`, req.WorkerId).Scan(&workerName, &providerId, &regionId, &regionName, &is_permanent, &statusStr)
	// Protective check: avoid panic on empty status string
	if len(statusStr) == 0 {
		return nil, fmt.Errorf("empty status string for worker %d", req.WorkerId)
	}
	status := rune(statusStr[0])
	if err != nil {
		return nil, fmt.Errorf("failed to find worker %d: %w", req.WorkerId, err)
	}

	undeployed := req.Undeployed != nil && *req.Undeployed

	// Collect active tasks for this worker to fail them via UpdateTaskStatus after commit
	rows, err := tx.Query(`SELECT task_id FROM task WHERE status NOT IN ('F','S') AND worker_id=$1`, req.WorkerId)
	if err != nil {
		return nil, fmt.Errorf("failed to list tasks to fail for worker %d deletion: %w", req.WorkerId, err)
	}
	defer rows.Close()
	var delFailTaskIDs []int32
	for rows.Next() {
		var id int32
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("failed to scan task to fail for worker %d deletion: %w", req.WorkerId, err)
		}
		delFailTaskIDs = append(delFailTaskIDs, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating tasks to fail for worker %d deletion: %w", req.WorkerId, err)
	}
	ctx = context.WithValue(ctx, struct{ k string }{"delFailTaskIDs"}, delFailTaskIDs)

	if !is_permanent {
		if !undeployed {
			var jobId int32
			jobId, err = s.createJob(ctx, tx, req.WorkerId, "D", regionId, defaultJobRetry, nil)
			if err != nil {
				return nil, err
			}
			job = Job{
				JobID:      jobId,
				WorkerID:   req.WorkerId,
				WorkerName: workerName,
				ProviderID: int32(providerId),
				Region:     regionName,
				Action:     'D',
				Retry:      defaultJobRetry,
				Timeout:    defaultJobTimeout,
			}
			// Defer status change to after commit via UpdateWorkerStatus (which also emits a plain worker.status event)
			s.addJob(job)
		} else {
			// Soft-delete & quota/watchdog updates (worker already undeployed)
			var provider string
			var cpu int32
			var mem float32
			err = tx.QueryRow(`
				UPDATE worker SET deleted_at = now(), status = 'D'
				FROM flavor f, provider p
				WHERE worker.worker_id = $1
				  AND worker.flavor_id = f.flavor_id
				  AND f.provider_id = p.provider_id
				RETURNING p.provider_name || '.' || p.config_name AS provider,
						  f.cpu,
						  f.mem
			`, req.WorkerId).Scan(&provider, &cpu, &mem)
			if err != nil {
				return nil, fmt.Errorf("failed to soft-delete worker %d with quota data: %v", req.WorkerId, err)
			}
			// Update quota manager and watchdog after commit
			defer func(region, prov string, c int32, m float32, id int32) {
				s.qm.RegisterDelete(region, prov, c, m)
				s.watchdog.WorkerDeleted(id)
				s.workerStats.Delete(id)
			}(regionName, provider, cpu, mem, req.WorkerId)
		}
	} else {
		if status == 'O' || status == 'I' {
			_, err = tx.Exec("UPDATE worker SET deleted_at = now(), status = 'D' WHERE worker_id=$1", req.WorkerId)
			if err != nil {
				return nil, fmt.Errorf("failed to soft-delete worker %d: %w", req.WorkerId, err)
			}
		} else {
			return nil, fmt.Errorf("will not delete permanent worker %d with status %c", req.WorkerId, status)
		}
	}

	if err := tx.Commit(); err != nil {
		log.Printf("⚠️ Failed to commit worker deletion: %v", err)
		return nil, fmt.Errorf("failed to commit worker deletion: %w", err)
	}

	if !is_permanent && !undeployed {
		// 1) Change status via the canonical API (emits a plain worker.status event)
		if _, err := s.UpdateWorkerStatus(context.Background(), &pb.WorkerStatus{WorkerId: req.WorkerId, Status: "D"}); err != nil {
			log.Printf("⚠️ Failed to set worker %d status to 'D' via UpdateWorkerStatus: %v", req.WorkerId, err)
		}
		// 2) Emit a dedicated event tying the deletion status to its job id
		ws.EmitWS("worker", req.WorkerId, "deletionScheduled", struct {
			WorkerId int32 `json:"workerId"`
			JobId    int32 `json:"jobId"`
		}{WorkerId: req.WorkerId, JobId: job.JobID})
	} else {
		ws.EmitWS("worker", req.WorkerId, "deleted", struct {
			WorkerId int32 `json:"workerId"`
		}{WorkerId: req.WorkerId})
	}

	// After commit, fail previously active tasks attributed to this worker.
	// failure_class="eviction": worker deletion is operator-driven, not a
	// task-side problem; the retry-decision path won't advance the curve.
	if v := ctx.Value(struct{ k string }{"delFailTaskIDs"}); v != nil {
		if ids, ok := v.([]int32); ok {
			eviction := "eviction"
			for _, tid := range ids {
				if _, upErr := s.UpdateTaskStatus(context.Background(), &pb.TaskStatusUpdate{TaskId: tid, NewStatus: "F", FreeRetry: proto.Bool(true), FailureClass: &eviction}); upErr != nil {
					log.Printf("❌ failed to set task %d to 'F' on worker deletion %d: %v", tid, req.WorkerId, upErr)
				} else {
					log.Printf("🔄 task %d failed due to worker %d deletion", tid, req.WorkerId)
					// Append a synthetic stderr line to the task log explaining the cause
					func() {
						logPath := getLogPath(tid, "stderr", s.logRoot)
						f, ferr := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
						if ferr != nil {
							log.Printf("⚠️ failed to open stderr log for task %d: %v", tid, ferr)
							return
						}
						defer f.Close()
						ts := time.Now().UTC().Format(time.RFC3339)
						fmt.Fprintf(f, "%s scitq-server: worker %d was deleted while task was active; marking task as failed and retrying if allowed.\n", ts, req.WorkerId)
					}()
				}
			}
		}
	}

	s.audit(ctx, "worker.delete", "worker", req.WorkerId, requestDetails(req))
	if !is_permanent && !undeployed {
		return &pb.JobId{JobId: job.JobID}, nil
	}
	// For undeployed or permanent delete, return nil JobId
	return &pb.JobId{}, nil
}

func (s *taskQueueServer) ListJobs(ctx context.Context, req *pb.ListJobsRequest) (*pb.JobsList, error) {
	// Set default values
	var limit *int // nil means no limit
	offset := 0

	// Override defaults if values are provided in the request
	if req.Limit != nil {
		l := int(*req.Limit)
		if l < 1 {
			l = 1 // Minimum 1 result
		}
		limit = &l
	}

	if req.Offset != nil {
		offset = int(*req.Offset)
		if offset < 0 {
			offset = 0 // No negative offset
		}
	}

	// Build base SQL query
	query := `
        SELECT
            j.job_id,
            j.status,
            COALESCE(j.flavor_id, 0) AS flavor_id,
            j.retry,
            COALESCE(j.worker_id, 0) AS worker_id,
            j.action,
            j.created_at,
            j.modified_at,
            j.progression,
            COALESCE(j.log, ''),
            w.worker_name,
            CASE WHEN f.flavor_name IS NOT NULL
                THEN f.flavor_name || ' — ' || f.cpu || ' CPU, ' || ROUND(f.mem::numeric) || 'GB mem'
                ELSE NULL
            END,
            j.error_class,
            j.error_message
        FROM job j
        LEFT JOIN worker w ON w.worker_id = j.worker_id
        LEFT JOIN flavor f ON f.flavor_id = j.flavor_id
		ORDER BY j.job_id DESC
    `

	// Add pagination clauses
	var rows *sql.Rows
	var err error

	if limit != nil {
		query += " LIMIT $1 OFFSET $2"
		rows, err = s.db.Query(query, *limit, offset)
	} else {
		query += " OFFSET $1"
		rows, err = s.db.Query(query, offset)
	}

	if err != nil {
		log.Printf("⚠️ Failed to query jobs: %v", err)
		return nil, fmt.Errorf("failed to query jobs: %w", err)
	}
	defer rows.Close()

	// Process query results
	var jobs []*pb.Job
	for rows.Next() {
		var job pb.Job
		var workerName, flavorInfo, errorClass, errorMessage sql.NullString
		err := rows.Scan(
			&job.JobId,
			&job.Status,
			&job.FlavorId,
			&job.Retry,
			&job.WorkerId,
			&job.Action,
			&job.CreatedAt,
			&job.ModifiedAt,
			&job.Progression,
			&job.Log,
			&workerName,
			&flavorInfo,
			&errorClass,
			&errorMessage,
		)
		if err != nil {
			log.Printf("⚠️ Failed to scan job: %v", err)
			continue
		}
		job.WorkerName = utils.NullStringToPtr(workerName)
		job.FlavorInfo = utils.NullStringToPtr(flavorInfo)
		job.ErrorClass = utils.NullStringToPtr(errorClass)
		job.ErrorMessage = utils.NullStringToPtr(errorMessage)
		jobs = append(jobs, &job)
	}

	if err := rows.Err(); err != nil {
		log.Printf("⚠️ Error iterating jobs: %v", err)
		return nil, fmt.Errorf("error iterating jobs: %w", err)
	}

	return &pb.JobsList{Jobs: jobs}, nil
}

func (s *taskQueueServer) GetJobStatuses(ctx context.Context, req *pb.JobStatusRequest) (*pb.JobStatusResponse, error) {
	var statuses []*pb.JobStatus

	for _, jobID := range req.JobIds {
		var status string
		var progression int32

		err := s.db.QueryRow("SELECT status, progression FROM job WHERE job_id = $1", jobID).Scan(&status, &progression)
		if err != nil {
			log.Printf("⚠️ Error retrieving status for job_id %d: %v", jobID, err)
			status = "unknown"
		}

		statuses = append(statuses, &pb.JobStatus{
			JobId:       jobID,
			Status:      status,
			Progression: progression,
		})
	}

	return &pb.JobStatusResponse{Statuses: statuses}, nil
}

func (s *taskQueueServer) DeleteJob(ctx context.Context, req *pb.JobId) (*pb.Ack, error) {
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM job
		WHERE job_id = $1
	`, req.JobId)

	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to delete job: %w", err)
	}

	ws.EmitWS("job", req.JobId, "deleted", struct {
		JobId int32 `json:"jobId"`
	}{JobId: req.JobId})
	return &pb.Ack{Success: true}, nil
}

// createJob inserts a job row using the provided transaction and returns the job_id.
// action is a single-letter string (e.g., "C" for create/deploy, "D" for delete/destroy).
// Emits the corresponding job.created event immediately after the DB change.
func (s *taskQueueServer) createJob(ctx context.Context, tx *sql.Tx, workerID int32, action string, regionID int32, retry int32, flavorID *int32) (int32, error) {
	if (flavorID == nil || *flavorID == 0) && action == "C" {
		return 0, fmt.Errorf("createJob: flavorID must be non-nul and non zero for worker creation %d", workerID)
	}
	// The event carries the row as ListJobs shows it, so the UI inserts a
	// complete row rather than a placeholder that fills in later.
	var (
		jobID      int32
		workerName sql.NullString
		flavorInfo sql.NullString
		createdAt  time.Time
	)
	err := tx.QueryRowContext(ctx, `
		WITH j AS (
			INSERT INTO job (worker_id, flavor_id, region_id, action, retry) VALUES ($1,$2,$3,$4,$5)
			RETURNING job_id, worker_id, flavor_id, created_at
		)
		SELECT j.job_id, w.worker_name,
			CASE WHEN f.flavor_name IS NOT NULL
				THEN f.flavor_name || ' — ' || f.cpu || ' CPU, ' || ROUND(f.mem::numeric) || 'GB mem'
			END,
			j.created_at
		FROM j
		LEFT JOIN worker w ON w.worker_id = j.worker_id
		LEFT JOIN flavor f ON f.flavor_id = j.flavor_id`,
		workerID, flavorID, regionID, action, retry,
	).Scan(&jobID, &workerName, &flavorInfo, &createdAt)
	if err != nil {
		return 0, fmt.Errorf("failed to insert job for worker %d: %w", workerID, err)
	}
	// 🔔 Event tied to the DB change (within the same code path)
	type jobPayload struct {
		JobId       int32     `json:"jobId"`
		Action      string    `json:"action"`
		Status      string    `json:"status"`
		WorkerID    int32     `json:"workerId"`
		WorkerName  *string   `json:"workerName,omitempty"`
		FlavorInfo  *string   `json:"flavorInfo,omitempty"`
		Progression int32     `json:"progression"`
		CreatedAt   time.Time `json:"createdAt"`
		ModifiedAt  time.Time `json:"modifiedAt"`
	}
	ws.EmitWS("job", jobID, "created", jobPayload{
		JobId:      jobID,
		Action:     action,
		Status:     "P",
		WorkerID:   workerID,
		WorkerName: utils.NullStringToPtr(workerName),
		FlavorInfo: utils.NullStringToPtr(flavorInfo),
		CreatedAt:  createdAt,
		ModifiedAt: createdAt,
	})
	return jobID, nil
}

func (s *taskQueueServer) UpdateJob(ctx context.Context, req *pb.JobUpdate) (*pb.Ack, error) {
	if req.JobId == 0 {
		return nil, fmt.Errorf("a non zero JobId is required")
	}

	sets := []string{"modified_at = NOW()"}
	args := []any{}
	i := 1

	// Append log (timestamped)
	if req.AppendLog != nil && strings.TrimSpace(*req.AppendLog) != "" {
		sets = append(sets, "log = "+jobLogAppend(i))
		args = append(args, strings.TrimSpace(*req.AppendLog))
		i++
	}

	// Status
	if req.Status != nil && *req.Status != "" {
		sets = append(sets, "status = $"+itoa(i))
		args = append(args, *req.Status)
		i++
	}

	// Progression (clamp 0..100)
	if req.Progression != nil {
		p := *req.Progression
		if p > 100 {
			p = 100
		}
		sets = append(sets, "progression = $"+itoa(i))
		args = append(args, p)
		i++
	}

	q := "UPDATE job SET " + strings.Join(sets, ", ") + " WHERE job_id = $" + itoa(i)
	args = append(args, req.JobId)

	if _, err := s.db.ExecContext(ctx, q, args...); err != nil {
		return nil, err
	}
	// Emit a normalized job.updated event, now including modifiedAt
	ws.EmitWS("job", req.JobId, "updated", struct {
		JobId       int32     `json:"jobId"`
		Status      *string   `json:"status,omitempty"`
		Progression *int32    `json:"progression,omitempty"`
		ModifiedAt  time.Time `json:"modifiedAt"`
	}{
		JobId:       req.JobId,
		Status:      req.Status,
		Progression: req.Progression,
		ModifiedAt:  time.Now(),
	})
	return &pb.Ack{Success: true}, nil
}

// RetryJob re-enqueues a terminal job (status F/X). Reads the job row
// plus the worker/flavor/region/provider it targets, resets the job
// (status→P, retry→defaultJobRetry, error_class/error_message→NULL),
// and calls addJob so the queue picks it up. Fails cleanly if the
// worker record has already been cleaned up — retrying a job whose
// worker is gone would leak DB rows and mislead the operator.
func (s *taskQueueServer) RetryJob(ctx context.Context, req *pb.JobId) (*pb.Ack, error) {
	if req.JobId == 0 {
		return nil, fmt.Errorf("a non zero JobId is required")
	}

	// Pull everything we need to rebuild the Job struct in one shot.
	// LEFT JOIN worker so a job whose worker row was deleted still
	// returns something we can complain about clearly. flavor_id and
	// region_id are the job's own FKs (populated at createJob time).
	var (
		action                        string
		status                        string
		workerID                      int32
		workerName                    sql.NullString
		workerDeletedAt               sql.NullTime
		providerID                    sql.NullInt32
		providerName                  sql.NullString
		configName                    sql.NullString
		regionName                    sql.NullString
		flavorName                    sql.NullString
		gpuCount                      sql.NullInt32
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT j.action, j.status, j.worker_id,
		       w.worker_name, w.deleted_at,
		       f.provider_id, p.provider_name, p.config_name,
		       r.region_name,
		       f.flavor_name, f.gpu_count
		  FROM job j
		  LEFT JOIN worker   w ON w.worker_id   = j.worker_id
		  LEFT JOIN flavor   f ON f.flavor_id   = j.flavor_id
		  LEFT JOIN provider p ON p.provider_id = f.provider_id
		  LEFT JOIN region   r ON r.region_id   = j.region_id
		 WHERE j.job_id = $1
	`, req.JobId).Scan(&action, &status, &workerID,
		&workerName, &workerDeletedAt,
		&providerID, &providerName, &configName,
		&regionName,
		&flavorName, &gpuCount)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("job %d not found", req.JobId)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to load job %d: %w", req.JobId, err)
	}

	// Only terminal statuses can be retried. Re-enqueuing a job that's
	// still R would double-process it; re-enqueuing a P job is a no-op
	// with extra WS noise. S is a successful past — no reason to retry.
	if status != "F" && status != "X" {
		return nil, fmt.Errorf("job %d has status %q — only terminal jobs (F, X) can be retried", req.JobId, status)
	}
	if !workerName.Valid || workerDeletedAt.Valid {
		return nil, fmt.Errorf("job %d's worker %d is gone (already cleaned up) — deploy a fresh worker instead", req.JobId, workerID)
	}
	if action != "C" && action != "D" && action != "R" {
		return nil, fmt.Errorf("job %d has action %q which isn't retryable", req.JobId, action)
	}
	if action == "C" && !flavorName.Valid {
		return nil, fmt.Errorf("job %d is a Create but the flavor row is missing — deploy fresh", req.JobId)
	}

	// Reset the row: status→P, retry counter back to default, and
	// clear the error columns so the UI display resets in lock-step.
	if _, err := s.db.ExecContext(ctx, `
		UPDATE job
		   SET status        = 'P',
		       retry         = $2,
		       error_class   = NULL,
		       error_message = NULL,
		       modified_at   = NOW()
		 WHERE job_id = $1
	`, req.JobId, int32(defaultJobRetry)); err != nil {
		return nil, fmt.Errorf("failed to reset job %d for retry: %w", req.JobId, err)
	}

	// Mirror the shape of updateJobStatus's event so the UI's job.updated
	// handler drops the stale error_class/error_message on the row
	// without needing a new event type. Empty pointers signal "cleared".
	pending := "P"
	ws.EmitWS("job", req.JobId, "updated", struct {
		JobId        int32     `json:"jobId"`
		Status       *string   `json:"status,omitempty"`
		ErrorClass   *string   `json:"errorClass,omitempty"`
		ErrorMessage *string   `json:"errorMessage,omitempty"`
		ModifiedAt   time.Time `json:"modifiedAt"`
	}{
		JobId:      req.JobId,
		Status:     &pending,
		ModifiedAt: time.Now(),
	})

	// Rebuild the Job struct. Image / GPUImage are NOT persisted on
	// the job or worker rows, so they come back as nil on retry — the
	// worker will fall back to the scitq.yaml defaults (or the gpu_image
	// override when has_gpu). This is the same behavior a fresh
	// CreateWorker without explicit image overrides gets.
	pName := ""
	if providerName.Valid && configName.Valid {
		pName = providerName.String + "." + configName.String
	}
	job := Job{
		JobID:        req.JobId,
		WorkerID:     workerID,
		WorkerName:   workerName.String,
		ProviderID:   providerID.Int32,
		ProviderName: pName,
		Region:       regionName.String,
		Flavor:       flavorName.String,
		HasGPU:       gpuCount.Valid && gpuCount.Int32 > 0,
		Action:       rune(action[0]),
		Retry:        defaultJobRetry,
		Timeout:      defaultJobTimeout,
	}
	s.addJob(job)
	return &pb.Ack{Success: true}, nil
}

func (s *taskQueueServer) UpdateWorkerStatus(ctx context.Context, req *pb.WorkerStatus) (*pb.Ack, error) {
	_, err := s.db.Exec("UPDATE worker SET status = $1 WHERE worker_id = $2 AND deleted_at IS NULL", req.Status, req.WorkerId)
	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to update worker status: %w", err)
	}
	// 🔔 WS notify: worker status changed
	ws.EmitWS("worker", req.WorkerId, "status", struct {
		WorkerId int32  `json:"workerId"`
		Status   string `json:"status"`
	}{WorkerId: req.WorkerId, Status: req.Status})
	return &pb.Ack{Success: true}, nil
}

func (s *taskQueueServer) ListTasks(ctx context.Context, req *pb.ListTasksRequest) (*pb.TaskList, error) {
	// Collect WHERE clauses and args in order
	where := []string{}
	args := []any{}

	// Status filter
	if req.StatusFilter != nil && *req.StatusFilter != "" {
		where = append(where, fmt.Sprintf("t.status = $%d", len(args)+1))
		args = append(args, *req.StatusFilter)
	}
	// Worker filter
	if req.WorkerIdFilter != nil && *req.WorkerIdFilter != 0 {
		where = append(where, fmt.Sprintf("t.worker_id = $%d", len(args)+1))
		args = append(args, *req.WorkerIdFilter)
	}
	// Step filter
	if req.StepIdFilter != nil && *req.StepIdFilter != 0 {
		where = append(where, fmt.Sprintf("t.step_id = $%d", len(args)+1))
		args = append(args, *req.StepIdFilter)
	}
	// Workflow filter (via step join)
	if req.WorkflowIdFilter != nil && *req.WorkflowIdFilter != 0 {
		where = append(where, fmt.Sprintf("s.workflow_id = $%d", len(args)+1))
		args = append(args, *req.WorkflowIdFilter)
	}
	// Command filter (substring, case-insensitive)
	if req.CommandFilter != nil && strings.TrimSpace(*req.CommandFilter) != "" {
		where = append(where, fmt.Sprintf("t.command ILIKE '%%' || $%d || '%%'", len(args)+1))
		args = append(args, strings.TrimSpace(*req.CommandFilter))
	}
	// Hidden flag: by default hide hidden tasks unless explicitly requested
	showHidden := req.ShowHidden != nil && *req.ShowHidden
	if !showHidden {
		where = append(where, "t.hidden = FALSE")
	}

	// When compact_command is requested, clip the command in SQL so the
	// trim happens at the DB boundary instead of shipping the full text
	// across the wire just to truncate it client-side. Default max is 200
	// chars, comfortably more than the CLI's display cap of 80 so a future
	// display tweak doesn't need a server change.
	commandExpr := "t.command"
	if req.CompactCommand != nil && *req.CompactCommand {
		max := int32(200)
		if req.CompactCommandMax != nil && *req.CompactCommandMax > 0 {
			max = *req.CompactCommandMax
		}
		commandExpr = fmt.Sprintf(
			"CASE WHEN length(t.command) > %d THEN left(t.command, %d) || '…' ELSE t.command END",
			max, max)
	}

	// Base query (join step to expose workflow_id)
	query := `
        SELECT
            t.task_id, t.task_name, ` + commandExpr + `, t.container, t.container_options, t.status,
            t.worker_id, t.step_id, t.previous_task_id, t.retry_count, t.hidden,
            s.workflow_id, t.weight, t.shell, t.input, t.resource, t.output, t.retry,
			EXTRACT(EPOCH FROM t.run_started_at)::bigint AS run_started_epoch,
			t.publish,
			t.download_duration, t.run_duration, t.upload_duration,
			t.quality_score, t.quality_vars::text,
			t.min_cpu, t.min_mem, t.min_disk, t.min_gpu, t.gpu_all,
			t.cpu_curve, t.mem_curve, t.disk_curve,
			t.min_mem_shared, t.min_disk_shared,
			t.mem_shared_curve, t.disk_shared_curve,
			t.peak_mem_mb,
			t.produced_files, t.produced_bytes, t.uploaded_files,
			t.failure_class,
			EXTRACT(EPOCH FROM t.created_at)::bigint AS created_epoch,
			EXTRACT(EPOCH FROM t.modified_at)::bigint AS modified_epoch
        FROM task t
        LEFT JOIN step s ON s.step_id = t.step_id
    `
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY t.task_id DESC"

	// Pagination
	// We support both with/without limit but always allow offset
	if req.Limit != nil && *req.Limit > 0 {
		query += fmt.Sprintf(" LIMIT $%d", len(args)+1)
		args = append(args, *req.Limit)
		// OFFSET always present (defaults to 0)
		off := int32(0)
		if req.Offset != nil {
			off = *req.Offset
		}
		query += fmt.Sprintf(" OFFSET $%d", len(args)+1)
		args = append(args, off)
	} else {
		// No limit: still allow offset for consistency
		off := int32(0)
		if req.Offset != nil {
			off = *req.Offset
		}
		query += fmt.Sprintf(" OFFSET $%d", len(args)+1)
		args = append(args, off)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query tasks: %w", err)
	}
	defer rows.Close()

	var tasks []*pb.Task
	for rows.Next() {
		var (
			task                                                              pb.Task
			taskName, shellNull, outputNull, publishNull                      sql.NullString
			inputNull, resourceNull                                           pq.StringArray
			workerIDNull, stepIDNull, prevTaskID, wfIDNull, retryNull         sql.NullInt32
			runStartTimeNull                                                  sql.NullInt64
			downloadDur, runDur, uploadDur                                    sql.NullInt32
			qualityScore                                                      sql.NullFloat64
			qualityVars                                                       sql.NullString
			minCpu, minMem, minDisk                                           sql.NullFloat64
			minGpu                                                            sql.NullInt32
			gpuAll                                                            bool
			cpuCurve, memCurve, diskCurve                                     pq.Float64Array
			minMemShared, minDiskShared                                       sql.NullFloat64
			memSharedCurve, diskSharedCurve                                   pq.Float64Array
			peakMemMB                                                         sql.NullInt32
			producedFiles, uploadedFiles                                      sql.NullInt32
			producedBytes                                                     sql.NullInt64
			failureClass                                                      sql.NullString
			retryCount                                                        int32
			hidden                                                            bool
			createdEpoch, modifiedEpoch                                       sql.NullInt64
		)

		if err := rows.Scan(
			&task.TaskId,
			&taskName,
			&task.Command,
			&task.Container,
			&task.ContainerOptions,
			&task.Status,
			&workerIDNull,
			&stepIDNull,
			&prevTaskID,
			&retryCount,
			&hidden,
			&wfIDNull,
			&task.Weight,
			&shellNull,
			&inputNull,
			&resourceNull,
			&outputNull,
			&retryNull,
			&runStartTimeNull,
			&publishNull,
			&downloadDur,
			&runDur,
			&uploadDur,
			&qualityScore,
			&qualityVars,
			&minCpu,
			&minMem,
			&minDisk,
			&minGpu,
			&gpuAll,
			&cpuCurve,
			&memCurve,
			&diskCurve,
			&minMemShared,
			&minDiskShared,
			&memSharedCurve,
			&diskSharedCurve,
			&peakMemMB,
			&producedFiles,
			&producedBytes,
			&uploadedFiles,
			&failureClass,
			&createdEpoch,
			&modifiedEpoch,
		); err != nil {
			log.Printf("⚠️ failed to scan task row: %v", err)
			continue
		}

		task.TaskName = utils.NullStringToPtr(taskName)
		task.Shell = utils.NullStringToPtr(shellNull)
		task.Input = utils.StringArrayToSlice(inputNull)
		task.Resource = utils.StringArrayToSlice(resourceNull)
		task.Output = utils.NullStringToPtr(outputNull)
		task.Publish = utils.NullStringToPtr(publishNull)
		task.WorkerId = utils.NullInt32ToPtr(workerIDNull)
		task.StepId = utils.NullInt32ToPtr(stepIDNull)
		task.PreviousTaskId = utils.NullInt32ToPtr(prevTaskID)
		task.WorkflowId = utils.NullInt32ToPtr(wfIDNull)
		task.Retry = utils.NullInt32ToPtr(retryNull)
		task.RetryCount = retryCount
		task.Hidden = hidden
		task.RunStartTime = utils.NullInt64ToPtr(runStartTimeNull)
		if createdEpoch.Valid {
			task.CreatedAt = createdEpoch.Int64
		}
		if modifiedEpoch.Valid {
			task.ModifiedAt = modifiedEpoch.Int64
		}
		task.DownloadDuration = utils.NullInt32ToPtr(downloadDur)
		task.RunDuration = utils.NullInt32ToPtr(runDur)
		task.UploadDuration = utils.NullInt32ToPtr(uploadDur)
		if qualityScore.Valid {
			task.QualityScore = &qualityScore.Float64
		}
		task.QualityVars = utils.NullStringToPtr(qualityVars)
		// Per-task fit floors (proto Task.min_cpu/min_mem/min_disk are
		// float32 — sql.NullFloat64 narrows on read so a NULL column
		// surfaces as nil, not 0).
		if minCpu.Valid {
			v := float32(minCpu.Float64)
			task.MinCpu = &v
		}
		if minMem.Valid {
			v := float32(minMem.Float64)
			task.MinMem = &v
		}
		if minDisk.Valid {
			v := float32(minDisk.Float64)
			task.MinDisk = &v
		}
		if minGpu.Valid {
			v := minGpu.Int32
			task.MinGpu = &v
		}
		if gpuAll {
			task.GpuAll = &gpuAll
		}
		task.CpuCurve = curveFromPG(cpuCurve)
		task.MemCurve = curveFromPG(memCurve)
		task.DiskCurve = curveFromPG(diskCurve)
		if minMemShared.Valid {
			v := float32(minMemShared.Float64)
			task.MinMemShared = &v
		}
		if minDiskShared.Valid {
			v := float32(minDiskShared.Float64)
			task.MinDiskShared = &v
		}
		task.MemSharedCurve = curveFromPG(memSharedCurve)
		task.DiskSharedCurve = curveFromPG(diskSharedCurve)
		if peakMemMB.Valid && peakMemMB.Int32 > 0 {
			v := peakMemMB.Int32
			task.PeakMemMb = &v
		}
		if producedFiles.Valid {
			task.ProducedFiles = &producedFiles.Int32
		}
		if producedBytes.Valid {
			task.ProducedBytes = &producedBytes.Int64
		}
		if uploadedFiles.Valid {
			task.UploadedFiles = &uploadedFiles.Int32
		}
		if failureClass.Valid {
			task.FailureClass = &failureClass.String
		}

		tasks = append(tasks, &task)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error reading tasks: %w", err)
	}

	return &pb.TaskList{Tasks: tasks}, nil
}

func (s *taskQueueServer) GetTaskStatusCounts(ctx context.Context, req *pb.TaskStatusCountsRequest) (*pb.TaskStatusCountsResponse, error) {
	showHidden := req.ShowHidden != nil && *req.ShowHidden

	// Hidden-task policy (matches stepstats / yesterday's fix): when
	// showHidden=true, only F-hidden rows are surfaced — those are
	// historical failed attempts the operator wants to see ("3 failed
	// retries before it finally succeeded"). Hidden rows in any other
	// status are pre-retry ghosts; their successor carries the current
	// truth, so counting them on top would double-count and drift the
	// worker-page C/D/O/R/U/V/S counters upward. With showHidden=false
	// we drop hidden everywhere as before.
	hiddenClause := ""
	if !showHidden {
		hiddenClause = " WHERE hidden = FALSE"
	} else {
		hiddenClause = " WHERE (NOT hidden OR status = 'F')"
	}
	globalQuery := `SELECT status, COUNT(*)::int FROM task` + hiddenClause + ` GROUP BY status`
	rows, err := s.db.QueryContext(ctx, globalQuery)
	if err != nil {
		return nil, fmt.Errorf("failed to query global task status counts: %w", err)
	}
	defer rows.Close()

	var globalCounts []*pb.StatusCountEntry
	totalCount := int32(0)
	for rows.Next() {
		var status string
		var count int32
		if err := rows.Scan(&status, &count); err != nil {
			return nil, fmt.Errorf("failed to scan global count row: %w", err)
		}
		globalCounts = append(globalCounts, &pb.StatusCountEntry{
			Status: status,
			Count:  count,
		})
		totalCount += count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error reading global counts: %w", err)
	}

	// Per-worker counts: same hidden policy as global, plus per-worker
	// "ack" timestamps for F and S so the operator can dismiss
	// historical task tallies on a single worker without losing the
	// underlying rows. ResetWorkerCounters bumps failures_cleared_at /
	// successes_cleared_at; this query treats those as the count lower
	// bound for the matching status only.
	perWorkerQuery := `
		SELECT t.status, t.worker_id, COUNT(*)::int
		FROM task t
		JOIN worker w ON w.worker_id = t.worker_id
		WHERE t.worker_id IS NOT NULL
	`
	if !showHidden {
		perWorkerQuery += ` AND t.hidden = FALSE`
	} else {
		perWorkerQuery += ` AND (NOT t.hidden OR t.status = 'F')`
	}
	perWorkerQuery += `
		  AND (
		      (t.status = 'F' AND (w.failures_cleared_at IS NULL OR t.modified_at > w.failures_cleared_at))
		   OR (t.status = 'S' AND (w.successes_cleared_at IS NULL OR t.modified_at > w.successes_cleared_at))
		   OR (t.status NOT IN ('F', 'S'))
		  )
		GROUP BY t.status, t.worker_id`
	rows2, err := s.db.QueryContext(ctx, perWorkerQuery)
	if err != nil {
		return nil, fmt.Errorf("failed to query per-worker task status counts: %w", err)
	}
	defer rows2.Close()

	var perWorkerCounts []*pb.StatusCountEntry
	for rows2.Next() {
		var status string
		var count, workerID int32
		if err := rows2.Scan(&status, &workerID, &count); err != nil {
			return nil, fmt.Errorf("failed to scan per-worker count row: %w", err)
		}
		perWorkerCounts = append(perWorkerCounts, &pb.StatusCountEntry{
			Status:   status,
			Count:    count,
			WorkerId: &workerID,
		})
	}
	if err := rows2.Err(); err != nil {
		return nil, fmt.Errorf("error reading per-worker counts: %w", err)
	}

	return &pb.TaskStatusCountsResponse{
		GlobalCounts:   globalCounts,
		PerWorkerCounts: perWorkerCounts,
		TotalCount:     totalCount,
	}, nil
}

func (s *taskQueueServer) PingAndTakeNewTasks(ctx context.Context, req *pb.PingAndGetNewTasksRequest) (*pb.TaskListAndOther, error) {
	// Register the ping IMMEDIATELY at RPC entry — not at the end. The
	// worker has already made contact by getting here; the rest of this
	// function is bookkeeping the server does on the worker's behalf.
	//
	// When the server is under load (heavy step-stats churn, big-list
	// queries on wide workflows, a CPU-pinned worker generating slow
	// gRPC pings), the tail-registered version could take 10+ minutes
	// to reach the WorkerPinged call, at which point the watchdog had
	// already flipped the worker to O and reclaimOfflineWorkerTasks had
	// reset its running task to P — producing exactly the symptom we
	// saw with backup3: worker alive, pinging every 5s, but server
	// stuck reporting it offline for hours.
	s.watchdog.WorkerPinged(req.WorkerId)

	var (
		tasks            []*pb.Task
		concurrency      int32
		upgradeReqNull   sql.NullString
		input            pq.StringArray
		resource         pq.StringArray
		shell            sql.NullString
		taskUpdateList   = make(map[int32]*pb.TaskUpdate)
		activeTaskIDs    []int32
		// Pushed back to the client every ping. The worker compares to
		// its local cap; if they differ it resizes (semaphore + per-task
		// $CPU/$MEM). NullFloat32 doesn't exist — use sql.NullFloat64
		// and downcast.
		flavorCPU sql.NullInt32
		flavorMem sql.NullFloat64
	)

	// 1️⃣ Fetch concurrency + any pending operator-triggered upgrade
	//    request + the worker's current flavor cpu/mem (which IS the
	//    cap, since registerSpecs reports the capped value).
	err := s.db.QueryRow(`
		SELECT w.concurrency, w.upgrade_requested, f.cpu, f.mem
		FROM worker w
		LEFT JOIN flavor f ON f.flavor_id = w.flavor_id
		WHERE w.worker_id = $1 AND w.deleted_at IS NULL
	`, req.WorkerId).Scan(&concurrency, &upgradeReqNull, &flavorCPU, &flavorMem)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("worker ID %d not found", req.WorkerId)
		}
		return nil, fmt.Errorf("failed to fetch worker concurrency for worker %d: %w", req.WorkerId, err)
	}

	// 2️⃣ Fetch tasks (assigned and running), now include weight column.
	// Exclude hidden rows: retryTaskInternal hides the old row without
	// clearing its status/worker_id, so a hidden 'A' task would keep being
	// returned on every ping, trapping the client in a no-sleep loop.
	rows, err := s.db.Query(`
		SELECT t.task_id, t.command, t.shell, t.container, t.container_options,
			t.input, t.resource, t.output, t.retry, t.is_final, t.uses_cache,
			t.download_timeout, t.running_timeout, t.upload_timeout,
			t.status, t.weight, t.publish, t.scitq_auth, t.numa, t.step_id, t.publish_mode,
			t.min_gpu,
			-- Step-level definitive-failure policy carried on the Task so
			-- the worker can classify a failure without an extra round-
			-- trip. NULL arrays / strings land as empty on the proto
			-- side, which the client treats as "no policy, every failure
			-- is retryable".
			COALESCE(s.definitive_exit_codes, '{}'::int[]) AS definitive_exit_codes,
			s.definitive_pattern
		FROM task t
		LEFT JOIN step s ON s.step_id = t.step_id
		WHERE t.worker_id = $1
		  AND NOT t.hidden
		  -- 'O' (on-hold: downloaded-ahead via prefetch, waiting for an
		  -- execution slot) MUST be included. The worker's local active set
		  -- is {A,C,D,O,R}; omitting 'O' here means an on-hold task is absent
		  -- from both res.Tasks and res.ActiveTasks, so the worker's orphan
		  -- detector (which kills anything it holds that the server doesn't
		  -- report) spuriously kills it after the 3s debounce — racing the
		  -- task's own completion and stranding it (observed: tasks pinned in
		  -- 'U' with output already in object storage).
		  AND t.status IN ('A', 'C', 'D', 'O', 'R', 'U', 'V')
	`, req.WorkerId)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch assigned/running tasks: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var task pb.Task
		var status string
		var weight sql.NullFloat64
		var scitqAuth bool
		var numa sql.NullInt32
		var stepID sql.NullInt32

		var publishNull, publishModeNull sql.NullString
		// min_gpu reaches the client because the docker-run wrapper
		// needs it to decide `--gpus all` + SCITQ_GPU env injection
		// (client/client.go:445). min_cpu/min_mem/min_disk are NOT
		// included here — the worker doesn't act on them locally; the
		// fit predicate is enforced server-side at assignment time, so
		// shipping them would only bloat the ping response. Spec:
		// addition_from_nextflow.md A (the GPU dimension extends the
		// per-task resource floors to a fourth axis).
		var minGpu sql.NullInt32
		var definitiveExitCodes pq.Int32Array
		var definitivePattern sql.NullString
		if err := rows.Scan(&task.TaskId, &task.Command, &shell, &task.Container, &task.ContainerOptions,
			&input, &resource, &task.Output, &task.Retry, &task.IsFinal, &task.UsesCache,
			&task.DownloadTimeout, &task.RunningTimeout, &task.UploadTimeout, &status, &weight, &publishNull, &scitqAuth, &numa, &stepID, &publishModeNull,
			&minGpu, &definitiveExitCodes, &definitivePattern); err != nil {
			log.Printf("⚠️ Task decode error: %v", err)
			continue
		}
		if minGpu.Valid && minGpu.Int32 > 0 {
			v := minGpu.Int32
			task.MinGpu = &v
		}
		// Step's definitive-failure policy — nil / empty = "every failure
		// is retryable", matching the pre-feature default.
		if len(definitiveExitCodes) > 0 {
			task.DefinitiveExitCodes = make([]int32, len(definitiveExitCodes))
			copy(task.DefinitiveExitCodes, definitiveExitCodes)
		}
		if definitivePattern.Valid && definitivePattern.String != "" {
			task.DefinitivePattern = &definitivePattern.String
		}
		task.PublishMode = utils.NullStringToPtr(publishModeNull)
		if scitqAuth {
			task.ScitqAuth = proto.Bool(true)
			task.TaskToken = proto.String(taskToken(s.cfg.Scitq.JwtSecret, task.TaskId))
		}
		if numa.Valid {
			task.Numa = &numa.Int32
		}
		if stepID.Valid {
			task.StepId = &stepID.Int32
		}
		task.Input = []string(input)
		task.Resource = []string(resource)
		if shell.Valid {
			task.Shell = proto.String(shell.String)
		}
		task.Publish = utils.NullStringToPtr(publishNull)
		if weight.Valid {
			task.Weight = &weight.Float64
			taskUpdateList[task.TaskId] = &pb.TaskUpdate{Weight: weight.Float64}
		}

		if status == "A" {
			// Only send full task if assignable
			tasks = append(tasks, &task)
		} else {
			// Just track active running task IDs
			activeTaskIDs = append(activeTaskIDs, task.TaskId)
		}
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating through tasks: %w", err)
	}

	// Reconcile against the worker's self-reported tracked tasks. A task the
	// server believes is active on this worker but that the worker no longer
	// lists has been lost — typically the worker finished and cleaned up but
	// its terminal status update never landed (leaving the task pinned in U).
	// We deliberately ask the worker rather than time tasks out: a large
	// output can legitimately upload for a long time, so elapsed time is not a
	// safe signal, but the worker's own "I'm not tracking this" is.
	//
	// Gated on ReportsKnownTasks so old clients (which never set it) are never
	// reconciled — otherwise their silence would read as "all tasks lost".
	// Debounced via lostTaskSeen to tolerate the assign→worker-store race
	// (a just-assigned task isn't in the worker's set for a ping or two).
	if req.ReportsKnownTasks {
		const lostTaskGrace = 60 * time.Second
		known := make(map[int32]struct{}, len(req.KnownTaskIds))
		for _, tid := range req.KnownTaskIds {
			known[tid] = struct{}{}
		}
		serverActive := make([]int32, 0, len(tasks)+len(activeTaskIDs))
		for _, t := range tasks {
			serverActive = append(serverActive, t.TaskId)
		}
		serverActive = append(serverActive, activeTaskIDs...)

		now := time.Now()
		for _, tid := range serverActive {
			if _, ok := known[tid]; ok {
				s.lostTaskSeen.Delete(tid) // worker still has it — clear any pending mark
				continue
			}
			first, seen := s.lostTaskSeen.LoadOrStore(tid, now)
			if !seen {
				continue // first observation — give the worker a chance to catch up
			}
			if now.Sub(first.(time.Time)) < lostTaskGrace {
				continue // still within grace window
			}
			// Persistently lost: fail it (FreeRetry) so it re-runs. For
			// skip_if_exists steps the retry no-ops if the output is already
			// published. Done in a goroutine so the ping isn't blocked.
			s.lostTaskSeen.Delete(tid)
			lostID := tid
			lostWorker := req.WorkerId
			go func() {
				log.Printf("🩹 Reconcile: task %d server-active but worker %d no longer tracks it — failing for retry", lostID, lostWorker)
				if _, err := s.UpdateTaskStatus(context.Background(), &pb.TaskStatusUpdate{
					TaskId:    lostID,
					NewStatus: "F",
					FreeRetry: proto.Bool(true),
				}); err != nil {
					log.Printf("⚠️ Reconcile: failed to fail lost task %d: %v", lostID, err)
				}
			}()
		}
	}

	// No longer need to clean up in-memory weightMemory here
	// (WorkerPinged was moved to the start of this RPC — see the top
	// of PingAndTakeNewTasks for rationale.)

	if req.Stats != nil {
		s.workerStats.Store(req.WorkerId, req.Stats)
		ws.EmitWS("worker", req.WorkerId, "stats", struct {
			WorkerId int32           `json:"workerId"`
			Stats    *pb.WorkerStats `json:"stats"`
		}{
			WorkerId: req.WorkerId,
			Stats:    req.Stats,
		})
		// Persist one row per ping to the history table when the feature
		// is enabled. Fire-and-forget so ping latency isn't affected by
		// the extra INSERT. See worker_stats_history.go.
		if s.cfg.Scitq.WorkerStatsRetentionHours > 0 {
			s.persistWorkerStatsSample(req.WorkerId, req.Stats)
		}
	} else {
		log.Printf("⚠️ Worker %d did not send stats", req.WorkerId)
	}

	// Collect pending signals for this worker and clear them atomically
	var signals []*pb.TaskSignal
	signalRows, err := s.db.Query(`
		WITH pending AS (
			SELECT task_id, signal, signal_grace FROM task
			WHERE worker_id = $1 AND signal IS NOT NULL AND status IN ('R','D','O','C')
		),
		cleared AS (
			UPDATE task SET signal = NULL, signal_grace = NULL
			FROM pending p WHERE task.task_id = p.task_id
		)
		SELECT task_id, signal, signal_grace FROM pending
	`, req.WorkerId)
	if err != nil {
		log.Printf("⚠️ Failed to query signals for worker %d: %v", req.WorkerId, err)
	} else {
		defer signalRows.Close()
		for signalRows.Next() {
			var tid int32
			var sig string
			var grace sql.NullInt32
			if err := signalRows.Scan(&tid, &sig, &grace); err != nil {
				log.Printf("⚠️ Failed to scan signal row: %v", err)
			} else {
				ts := &pb.TaskSignal{TaskId: tid, Signal: sig}
				if grace.Valid {
					ts.GracePeriod = &grace.Int32
				}
				signals = append(signals, ts)
				log.Printf("🔪 Sending %s signal for task %d to worker %d", sig, tid, req.WorkerId)
			}
		}
	}

	resp := &pb.TaskListAndOther{
		Tasks:                    tasks,
		ActiveTasks:              activeTaskIDs,
		Concurrency:              concurrency,
		Updates:                  &pb.TaskUpdateList{Updates: taskUpdateList},
		Signals:                  signals,
		UpgradeRequested:         upgradeReqNull.String,
		ServerUpgradeInProgress:  s.gating.Load(),
	}
	if flavorCPU.Valid {
		resp.MaxCpu = &flavorCPU.Int32
	}
	if flavorMem.Valid {
		m := float32(flavorMem.Float64)
		resp.MaxMem = &m
	}
	return resp, nil
}

func (s *taskQueueServer) ListWorkers(ctx context.Context, req *pb.ListWorkersRequest) (*pb.WorkersList, error) {
	var workers []*pb.Worker
	var rows *sql.Rows
	var err error

	tx, err := s.db.Begin()
	if err != nil {
		log.Printf("⚠️ Failed to start transaction: %v", err)
		return nil, fmt.Errorf("failed to start transaction: %w", err)
	}
	defer tx.Rollback()

	query := `
		SELECT
			w.worker_id,
			worker_name,
			concurrency,
			prefetch,
			w.status,
			COALESCE(w.ipv4::text, '') AS ipv4,
			COALESCE(w.ipv6::text, '') AS ipv6,
			COALESCE(r.region_name, '') AS region_name,
			COALESCE(p.provider_name || '.' || p.config_name, '') AS provider,
			COALESCE(f.flavor_name, '') AS flavor,
			f.cpu, f.mem, f.disk, f.gpu_count,
			w.step_id,
			s.step_name,
			w.is_permanent,
			w.recyclable_scope,
			wf.workflow_id,
			wf.workflow_name,
			w.version,
			w.commit_sha,
			w.build_arch,
			w.upgrade_requested,
			-- Failures since this worker's most recent success (or since
			-- the last operator reset via ResetWorkerCounters, whichever is
			-- newer). Counts hidden retry-parents (they retain worker_id),
			-- so a worker that crashes every task it takes shows this
			-- climbing with no successes.
			(SELECT count(*) FROM task ft
			 WHERE ft.worker_id = w.worker_id AND ft.status = 'F'
			   AND ft.modified_at > GREATEST(
			       COALESCE(
			           (SELECT max(st.modified_at) FROM task st
			            WHERE st.worker_id = w.worker_id AND st.status = 'S'),
			           '-infinity'::timestamptz),
			       COALESCE(w.failures_cleared_at, '-infinity'::timestamptz)
			   )
			) AS recent_failures,
			-- Unread warning-level events. Drives the UI's warn badge
			-- (⚠) alongside recent_failures; cleared by acking the
			-- events via ResetWorkerCounters(clear_warnings=true).
			(SELECT count(*) FROM worker_event we
			 WHERE we.worker_id = w.worker_id
			   AND we.level = 'W'
			   AND we.acknowledged_at IS NULL
			) AS pending_warnings,
			w.swap_proportion,
			w.extra_storage_gb, w.extra_storage_type, w.extra_storage_volume_id
		FROM worker w
		LEFT JOIN region r ON r.region_id = w.region_id
		LEFT JOIN provider p ON r.provider_id = p.provider_id
		LEFT JOIN flavor f ON f.flavor_id = w.flavor_id
		LEFT JOIN step s ON s.step_id = w.step_id
		LEFT JOIN workflow wf ON wf.workflow_id = s.workflow_id
		`

	if req.WorkflowId != nil {
		query += `
			WHERE w.deleted_at IS NULL AND w.step_id IN (
				SELECT step_id FROM step WHERE workflow_id = $1
			)
			ORDER BY worker_id
			`
		rows, err = tx.Query(query, *req.WorkflowId)
	} else {
		query += `WHERE w.deleted_at IS NULL ORDER BY worker_id`
		rows, err = tx.Query(query)
	}

	if err != nil {
		log.Printf("⚠️ Failed to list workers: %v", err)
		return nil, fmt.Errorf("failed to list workers: %w", err)
	}
	defer rows.Close()

	// Snapshot the server's own commit once outside the row loop —
	// every worker row's upgrade_status is computed against it.
	serverCommit := s.serverCommit()
	for rows.Next() {
		var worker pb.Worker
		var stepId, workflowId sql.NullInt32
		var flavorCpu, flavorGpuCount sql.NullInt32
		var flavorMem, flavorDisk sql.NullFloat64
		var stepName, workflowName sql.NullString
		var workerVersion, workerCommit, workerArch, upgradeReq sql.NullString
		var recentFailures, pendingWarnings int32
		var swapProportion sql.NullFloat64
		var extraStorageGB sql.NullInt32
		var extraStorageType, extraStorageVolumeID sql.NullString

		err := rows.Scan(&worker.WorkerId, &worker.Name, &worker.Concurrency, &worker.Prefetch, &worker.Status,
			&worker.Ipv4, &worker.Ipv6, &worker.Region, &worker.Provider, &worker.Flavor,
			&flavorCpu, &flavorMem, &flavorDisk, &flavorGpuCount,
			&stepId, &stepName,
			&worker.IsPermanent, &worker.RecyclableScope, &workflowId, &workflowName,
			&workerVersion, &workerCommit, &workerArch, &upgradeReq, &recentFailures, &pendingWarnings,
			&swapProportion,
			&extraStorageGB, &extraStorageType, &extraStorageVolumeID)
		if err != nil {
			log.Printf("⚠️ Failed to scan worker: %v", err)
			continue
		}
		if flavorCpu.Valid {
			worker.FlavorCpu = &flavorCpu.Int32
		}
		if flavorMem.Valid {
			v := float32(flavorMem.Float64)
			worker.FlavorMem = &v
		}
		if flavorDisk.Valid {
			v := float32(flavorDisk.Float64)
			worker.FlavorDisk = &v
		}
		if flavorGpuCount.Valid {
			worker.FlavorGpuCount = &flavorGpuCount.Int32
		}
		if swapProportion.Valid {
			v := float32(swapProportion.Float64)
			worker.SwapProportion = &v
		}
		if extraStorageGB.Valid {
			worker.ExtraStorageGb = &extraStorageGB.Int32
		}
		if extraStorageType.Valid {
			worker.ExtraStorageType = &extraStorageType.String
		}
		if extraStorageVolumeID.Valid {
			worker.ExtraStorageVolumeId = &extraStorageVolumeID.String
		}
		if stepId.Valid {
			worker.StepId = &stepId.Int32
		}
		if stepName.Valid {
			worker.StepName = &stepName.String
		}
		if workflowId.Valid {
			worker.WorkflowId = &workflowId.Int32
		}
		if workflowName.Valid {
			worker.WorkflowName = &workflowName.String
		}
		if workerVersion.Valid {
			worker.Version = &workerVersion.String
		}
		if workerCommit.Valid {
			worker.Commit = &workerCommit.String
		}
		if workerArch.Valid {
			worker.BuildArch = &workerArch.String
		}
		// Derived: live comparison against server's own commit.
		// See specs/worker_autoupgrade.md.
		status := WorkerUpgradeStatus(workerArch.String, workerCommit.String, serverCommit)
		worker.UpgradeStatus = &status
		if upgradeReq.Valid {
			worker.UpgradeRequested = &upgradeReq.String
		}
		worker.RecentFailures = &recentFailures
		worker.PendingWarnings = &pendingWarnings

		workers = append(workers, &worker)
	}

	if err := rows.Err(); err != nil {
		log.Printf("⚠️ Error iterating workers: %v", err)
		return nil, fmt.Errorf("error iterating workers: %w", err)
	}

	if err := tx.Commit(); err != nil {
		log.Printf("⚠️ Failed to commit worker listing: %v", err)
		return nil, fmt.Errorf("failed to commit worker listing: %w", err)
	}

	return &pb.WorkersList{Workers: workers}, nil
}

func (s *taskQueueServer) ListFlavors(ctx context.Context, req *pb.ListFlavorsRequest) (*pb.FlavorsList, error) {
	var flavors []*pb.Flavor

	conditions, err := protofilter.ParseProtofilter(req.Filter)
	if err != nil {
		log.Printf("⚠️ Failed to parse filter: %v", err)
		return nil, fmt.Errorf("failed to parse filter: %w", err)
	}

	baseQuery := `
	SELECT 
		f.flavor_id,
		f.provider_id,
		f.flavor_name,
		p.provider_name||'.'||p.config_name as provider,
		f.cpu,
		f.mem,
		f.disk,
		COALESCE(f.bandwidth, 0),
		COALESCE(f.gpu, ''),
		COALESCE(f.gpumem, 0),
		COALESCE(f.has_gpu, false),
		f.gpu_count,
		COALESCE(f.has_quick_disks, false),
		r.region_id,
		r.region_name,
		COALESCE(fr.eviction, 0),
		COALESCE(fr.cost, 0)
	FROM flavor f
	JOIN flavor_region fr ON f.flavor_id = fr.flavor_id
	JOIN region r ON fr.region_id = r.region_id
	JOIN provider p ON p.provider_id = f.provider_id`

	if len(conditions) > 0 {
		baseQuery += "\nWHERE " + strings.Join(conditions, " AND ")
	}
	baseQuery += "\nORDER BY fr.cost"
	if req.Limit > 0 {
		baseQuery += fmt.Sprintf(" LIMIT %d", req.Limit)
	}

	//log.Printf("Final query: %s", baseQuery)

	tx, err := s.db.Begin()
	if err != nil {
		log.Printf("⚠️ Failed to start transaction: %v", err)
		return nil, fmt.Errorf("failed to start transaction: %w", err)
	}
	defer tx.Rollback()

	rows, err := tx.Query(baseQuery)
	if err != nil {
		log.Printf("⚠️ Failed to list flavors: %v", err)
		return nil, fmt.Errorf("failed to list flavors: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var flavor pb.Flavor
		err := rows.Scan(
			&flavor.FlavorId,
			&flavor.ProviderId,
			&flavor.FlavorName,
			&flavor.Provider,
			&flavor.Cpu,
			&flavor.Mem,
			&flavor.Disk,
			&flavor.Bandwidth,
			&flavor.Gpu,
			&flavor.Gpumem,
			&flavor.HasGpu,
			&flavor.GpuCount,
			&flavor.HasQuickDisks,
			&flavor.RegionId,
			&flavor.Region,
			&flavor.Eviction,
			&flavor.Cost,
		)
		if err != nil {
			log.Printf("⚠️ Failed to scan flavor: %v", err)
			continue
		}
		flavors = append(flavors, &flavor)
	}

	if err := rows.Err(); err != nil {
		log.Printf("⚠️ Error iterating flavors: %v", err)
		return nil, fmt.Errorf("error iterating flavors: %w", err)
	}

	if err := tx.Commit(); err != nil {
		log.Printf("⚠️ Failed to commit flavor listing: %v", err)
		return nil, fmt.Errorf("failed to commit flavor listing: %w", err)
	}

	return &pb.FlavorsList{Flavors: flavors}, nil
}

// generateJWT issues a session token. jti makes each one unique: two logins
// of a user within the same second would otherwise produce the same token,
// and so share one session.
func generateJWT(userID int32, username, secret string) (string, error) {
	claims := jwt.MapClaims{
		"user_id":  userID,
		"username": username,
		"exp":      time.Now().Add(365 * 24 * time.Hour).Unix(),
		"jti":      generateRandomPassword(22),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString([]byte(secret))
}

func CheckPassword(plaintext, hashed string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hashed), []byte(plaintext)) == nil
}

func (s *taskQueueServer) Login(ctx context.Context, req *pb.LoginRequest) (*pb.LoginResponse, error) {
	// Example: Basic username/password validation (replace this with proper DB lookup and hashing)
	var userId int32
	var hashedPassword string

	log.Printf("Login attempt for user %s", req.Username)
	err := s.db.QueryRow(`SELECT user_id, password FROM scitq_user WHERE username = $1`, req.Username).Scan(&userId, &hashedPassword)
	if err != nil {
		return nil, status.Errorf(codes.Unauthenticated, "invalid credentials")
	}

	if !CheckPassword(req.Password, hashedPassword) {
		return nil, status.Errorf(codes.Unauthenticated, "invalid credentials")
	}

	// Generate token
	tokenStr, err := generateJWT(userId, req.Username, s.cfg.Scitq.JwtSecret)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate token")
	}

	// Store token in the database
	log.Printf("Storing token for user %d", userId)
	_, err = s.db.Exec(`INSERT INTO scitq_user_session (user_id, session_id, expires_at) VALUES ($1, $2, now()+'365 days')`, userId, tokenStr)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to store token: %v", err)
	}

	return &pb.LoginResponse{Token: tokenStr}, nil
}

func (s *taskQueueServer) GetCertificate(ctx context.Context, _ *emptypb.Empty) (*pb.Certificate, error) {
	if s.sslCertificatePEM == "" {
		return nil, status.Error(codes.NotFound, "server certificate not available")
	}
	return &pb.Certificate{Pem: s.sslCertificatePEM}, nil
}

// NewLogin returns an HTTP handler function to process login requests.
func NewLogin(s *taskQueueServer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var loginRequest pb.LoginRequest

		// Decode the JSON login request body
		if err := json.NewDecoder(r.Body).Decode(&loginRequest); err != nil {
			http.Error(w, "Invalid request body", http.StatusBadRequest)
			return
		}

		// Call the login method on the server with the request context and login details
		loginResponse, err := s.Login(r.Context(), &loginRequest)
		if err != nil {
			http.Error(w, "Authentication failed", http.StatusUnauthorized)
			return
		}

		// Extract the JWT token string from the login response
		tokenStr := loginResponse.GetToken()

		// Set a secure HTTP-only cookie with the session token
		http.SetCookie(w, &http.Cookie{
			Name:     "session_token",
			Value:    tokenStr,
			HttpOnly: true,
			Secure:   true, // Set to true in production with HTTPS
			SameSite: http.SameSiteNoneMode,
			// 30 days. The server-side session (scitq_user_session,
			// 365-day expires_at) and the JWT exp both outlast this, so the
			// cookie is the effective re-login interval. Revocation does NOT
			// rely on this lifetime: every request re-checks the DB session
			// (auth.go), and DeleteUser drops the user's sessions, so a
			// disabled/removed account is rejected on its next call.
			MaxAge: 3600 * 24 * 30,
		})

		w.WriteHeader(http.StatusOK)
	}
}

// fetchCookie returns an HTTP handler to retrieve the session token cookie.
func fetchCookie() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Retrieve the session_token cookie
		cookie, err := r.Cookie("session_token")
		if err != nil {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		// Respond with the raw token value in JSON format
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{
			"token": cookie.Value,
		})
	}
}

// Logout invalidates the user session by deleting it from the database.
func (s *taskQueueServer) Logout(ctx context.Context, req *pb.Token) (*pb.Ack, error) {
	// Delete the session corresponding to the provided token
	_, err := s.db.Exec("DELETE FROM scitq_user_session WHERE session_id = $1", req.Token)
	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to delete session with token %s: %w", req.Token, err)
	}

	return &pb.Ack{Success: true}, nil
}

// LogoutHandler clears the session_token cookie to log out the user.
func LogoutHandler(w http.ResponseWriter, r *http.Request) {
	// Overwrite the cookie with expired max age to remove it from client
	http.SetCookie(w, &http.Cookie{
		Name:     "session_token",
		Value:    "",
		Path:     "/", // Must match original cookie path
		HttpOnly: true,
		Secure:   false, // Set to true with HTTPS
		MaxAge:   -1,    // Immediate deletion
		SameSite: http.SameSiteLaxMode,
	})

	w.WriteHeader(http.StatusOK)
}

// httpEditAndRetryTask is an HTTP endpoint for the UI to edit a task's command and retry it.
// POST /api/task/edit-retry with JSON body {"task_id": 123, "command": "new command"}
func (s *taskQueueServer) httpEditAndRetryTask(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Auth from cookie
	cookie, err := r.Cookie("session_token")
	if err != nil {
		http.Error(w, "Not authenticated", http.StatusUnauthorized)
		return
	}
	user, err := lookupSession(s.db, cookie.Value)
	if err != nil {
		http.Error(w, "Invalid session", http.StatusUnauthorized)
		return
	}
	ctx := context.WithValue(r.Context(), userContextKey, user)

	var req struct {
		TaskID  int32  `json:"task_id"`
		Command string `json:"command"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	resp, err := s.EditAndRetryTask(ctx, &pb.EditAndRetryTaskRequest{
		TaskId:  req.TaskID,
		Command: req.Command,
	})
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"old_task_id": req.TaskID,
		"new_task_id": resp.TaskId,
	})
}

// parseJWT verifies and parses the JWT token string using the given secret key.
func parseJWT(tokenStr string, secretKey string) (jwt.MapClaims, error) {
	// Parse the JWT token with validation of the signing method
	token, err := jwt.Parse(tokenStr, func(token *jwt.Token) (interface{}, error) {
		// Ensure the signing method is HMAC-SHA256
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return []byte(secretKey), nil
	})

	// Return error if token parsing fails
	if err != nil {
		log.Printf("Failed to parse token: %v", err)
		return nil, err
	}

	// Assert claims type and token validity
	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok || !token.Valid {
		log.Printf("Invalid token")
		return nil, fmt.Errorf("invalid token")
	}

	return claims, nil
}

// CreateUser creates a new user in the system, requires admin privileges.
func (s *taskQueueServer) CreateUser(ctx context.Context, req *pb.CreateUserRequest) (*pb.UserId, error) {
	user := GetUserFromContext(ctx)

	if user != nil {
		log.Printf("User '%s' (ID: %d) admin status: %v", user.Username, user.UserID, user.IsAdmin)
	} else {
		log.Println("No user found in context")
	}

	if !IsAdmin(ctx) {
		return nil, status.Error(codes.PermissionDenied, "admin privileges required")
	}

	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		return nil, status.Error(codes.Internal, "failed to hash password")
	}

	var userID int32
	err = s.db.QueryRow(
		`INSERT INTO scitq_user (username, password, email, is_admin)
		 VALUES ($1, $2, $3, $4) RETURNING user_id`,
		req.Username, hashedPassword, req.Email, req.IsAdmin,
	).Scan(&userID)

	if err != nil {
		if strings.Contains(err.Error(), "unique constraint") {
			return nil, status.Error(codes.AlreadyExists, "username already exists")
		}
		return nil, status.Error(codes.Internal, "failed to create user")
	}

	ws.EmitWS("user", userID, "created", struct {
		UserId   int32   `json:"userId"`
		Username *string `json:"username,omitempty"`
		Email    *string `json:"email,omitempty"`
		IsAdmin  *bool   `json:"isAdmin,omitempty"`
	}{
		UserId:   userID,
		Username: &req.Username,
		Email:    &req.Email,
		IsAdmin:  &req.IsAdmin,
	})
	return &pb.UserId{UserId: userID}, nil
}

// ListUsers returns a list of all users in the system.
func (s *taskQueueServer) ListUsers(ctx context.Context, _ *emptypb.Empty) (*pb.UsersList, error) {
	rows, err := s.db.Query("SELECT user_id, username, email, is_admin FROM scitq_user")
	if err != nil {
		return nil, fmt.Errorf("failed to query users: %w", err)
	}
	defer rows.Close()

	var users []*pb.User
	for rows.Next() {
		var user pb.User
		if err := rows.Scan(&user.UserId, &user.Username, &user.Email, &user.IsAdmin); err != nil {
			return nil, fmt.Errorf("failed to scan user: %w", err)
		}
		users = append(users, &user)
	}

	return &pb.UsersList{Users: users}, nil
}

// DeleteUser deletes a user and all their associated sessions from the system.
// Requires admin privileges.
func (s *taskQueueServer) DeleteUser(ctx context.Context, req *pb.UserId) (*pb.Ack, error) {
	// Check if the caller has admin privileges
	if !IsAdmin(ctx) {
		return nil, status.Error(codes.PermissionDenied, "admin privileges required")
	}

	// Delete all sessions linked to the specified user ID
	_, err := s.db.Exec("DELETE FROM scitq_user_session WHERE user_id = $1", req.UserId)
	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to delete sessions for user %d: %w", req.UserId, err)
	}

	// Delete the user record from the database
	_, err = s.db.Exec("DELETE FROM scitq_user WHERE user_id = $1", req.UserId)
	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to delete user %d: %w", req.UserId, err)
	}

	ws.EmitWS("user", req.UserId, "deleted", struct {
		UserId int32 `json:"userId"`
	}{UserId: req.UserId})

	// Return success acknowledgement
	return &pb.Ack{Success: true}, nil
}

func joinWithComma(fields []string) string {
	result := ""
	for i, field := range fields {
		if i > 0 {
			result += ", "
		}
		result += field
	}
	return result
}

func (s *taskQueueServer) UpdateUser(ctx context.Context, req *pb.User) (*pb.Ack, error) {
	if !IsAdmin(ctx) {
		return nil, status.Error(codes.PermissionDenied, "admin privileges required")
	}

	query := "UPDATE scitq_user SET"
	args := []interface{}{}
	set := []string{}
	index := 1

	if req.Username != nil {
		set = append(set, fmt.Sprintf("username=$%d", index))
		args = append(args, *req.Username)
		index++
	}
	if req.Email != nil {
		set = append(set, fmt.Sprintf("email=$%d", index))
		args = append(args, *req.Email)
		index++
	}
	if req.IsAdmin != nil {
		set = append(set, fmt.Sprintf("is_admin=$%d", index))
		args = append(args, *req.IsAdmin)
		index++
	}

	if len(set) == 0 {
		return &pb.Ack{Success: false}, status.Error(codes.InvalidArgument, "no fields to update")
	}

	query += " " + fmt.Sprintf("%s WHERE user_id=$%d",
		joinWithComma(set), index)
	args = append(args, req.UserId)

	_, err := s.db.Exec(query, args...)
	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to update user %d: %w", req.UserId, err)
	}

	ws.EmitWS("user", req.UserId, "updated", struct {
		UserId   int32   `json:"userId"`
		Username *string `json:"username,omitempty"`
		Email    *string `json:"email,omitempty"`
		IsAdmin  *bool   `json:"isAdmin,omitempty"`
	}{
		UserId:   req.UserId,
		Username: req.Username,
		Email:    req.Email,
		IsAdmin:  req.IsAdmin,
	})
	return &pb.Ack{Success: true}, nil
}

func (s *taskQueueServer) ChangePassword(ctx context.Context, req *pb.ChangePasswordRequest) (*pb.Ack, error) {
	var currentHash string
	err := s.db.QueryRow("SELECT password FROM scitq_user WHERE username=$1", req.Username).Scan(&currentHash)
	if err != nil || !CheckPassword(req.OldPassword, currentHash) {
		return &pb.Ack{Success: false}, fmt.Errorf("incorrect credentials")
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to hash new password: %w", err)
	}

	// The caller's own session (if it sent one) survives; every other
	// session of the user is revoked.
	_, err = s.db.Exec(`WITH u AS (UPDATE scitq_user SET password=$1 WHERE username=$2 RETURNING user_id)
		DELETE FROM scitq_user_session WHERE user_id=(SELECT user_id FROM u) AND session_id<>$3`,
		hash, req.Username, extractTokenFromContext(ctx))
	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to update password: %w", err)
	}

	return &pb.Ack{Success: true}, nil
}

func (s *taskQueueServer) AdminResetPassword(ctx context.Context, req *pb.AdminResetPasswordRequest) (*pb.Ack, error) {
	if !IsAdmin(ctx) {
		return nil, status.Error(codes.PermissionDenied, "admin privileges required")
	}
	if req.UserId == 0 || req.NewPassword == "" {
		return nil, status.Error(codes.InvalidArgument, "user_id and new_password are required")
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to hash password: %w", err)
	}

	res, err := s.db.Exec("UPDATE scitq_user SET password=$1 WHERE user_id=$2", hash, req.UserId)
	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to reset password: %w", err)
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		return nil, status.Error(codes.NotFound, "user not found")
	}
	if _, err := s.db.Exec("DELETE FROM scitq_user_session WHERE user_id=$1", req.UserId); err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to revoke sessions: %w", err)
	}

	return &pb.Ack{Success: true}, nil
}

func (s *taskQueueServer) ListRecruiters(ctx context.Context, req *pb.RecruiterFilter) (*pb.RecruiterList, error) {
	query := `SELECT step_id, rank, protofilter,
		worker_concurrency, worker_prefetch, maximum_workers, rounds, timeout,
		cpu_per_task, memory_per_task, disk_per_task, gpu_per_task,
		image, gpu_image,
		prefetch_percent, concurrency_min, concurrency_max,
		memory_shared_per_task, disk_shared_per_task,
		prefetch_percent_ceil,
		swap_proportion,
		extra_storage_gb, extra_storage_type
		FROM recruiter`

	args := []interface{}{}
	if req.StepId != nil {
		query += " WHERE step_id = $1"
		args = append(args, *req.StepId)
	}
	query += " ORDER BY step_id, rank"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query recruiters: %w", err)
	}
	defer rows.Close()

	var recruiters []*pb.Recruiter
	for rows.Next() {
		var recruiter pb.Recruiter
		if err := rows.Scan(
			&recruiter.StepId, &recruiter.Rank, &recruiter.Protofilter,
			&recruiter.Concurrency, &recruiter.Prefetch, &recruiter.MaxWorkers, &recruiter.Rounds, &recruiter.Timeout,
			&recruiter.CpuPerTask, &recruiter.MemoryPerTask, &recruiter.DiskPerTask, &recruiter.GpuPerTask,
			&recruiter.Image, &recruiter.GpuImage,
			&recruiter.PrefetchPercent, &recruiter.ConcurrencyMin, &recruiter.ConcurrencyMax,
			&recruiter.MemorySharedPerTask, &recruiter.DiskSharedPerTask,
			&recruiter.PrefetchPercentCeil,
			&recruiter.SwapProportion,
			&recruiter.ExtraStorageGb,
			&recruiter.ExtraStorageType,
		); err != nil {
			return nil, fmt.Errorf("failed to scan recruiter: %w", err)
		}
		recruiters = append(recruiters, &recruiter)
	}

	return &pb.RecruiterList{Recruiters: recruiters}, nil
}

func (s *taskQueueServer) CreateRecruiter(ctx context.Context, req *pb.Recruiter) (*pb.Ack, error) {
	if err := s.refuseIfGating("CreateRecruiter"); err != nil {
		return nil, err
	}
	// --- Validation ---
	if req.Protofilter != "" {
		if _, err := protofilter.ParseProtofilter(req.Protofilter); err != nil {
			return &pb.Ack{Success: false}, fmt.Errorf("invalid protofilter: %w", err)
		}
	}
	if req.Concurrency == nil && req.CpuPerTask == nil && req.MemoryPerTask == nil && req.DiskPerTask == nil && req.GpuPerTask == nil {
		return &pb.Ack{Success: false}, fmt.Errorf("either worker_concurrency or at least one of cpu_per_task/memory_per_task/disk_per_task/gpu_per_task must be set")
	}
	if req.Prefetch == nil && req.PrefetchPercent == nil {
		return &pb.Ack{Success: false}, fmt.Errorf("either worker_prefetch or prefetch_percent must be set")
	}
	if req.Rounds <= 0 {
		return &pb.Ack{Success: false}, fmt.Errorf("rounds (number of rounds of execution desired to achieve the current load) must be strictly positive")
	}
	// rounds is a property of the step: all its recruiters share one value
	// (docs/reference/recruitment.md).
	var otherRank, otherRounds int32
	switch err := s.db.QueryRowContext(ctx,
		`SELECT rank, rounds FROM recruiter WHERE step_id = $1 AND rank <> $2 AND rounds <> $3 ORDER BY rank LIMIT 1`,
		req.StepId, req.Rank, req.Rounds).Scan(&otherRank, &otherRounds); err {
	case nil:
		return &pb.Ack{Success: false}, status.Errorf(codes.InvalidArgument,
			"step %d already recruits with rounds=%d (rank %d), and all recruiters of a step share one rounds value: "+
				"create this recruiter with rounds=%d, or change the step's rounds with an update (it applies to all its recruiters)",
			req.StepId, otherRounds, otherRank, otherRounds)
	case sql.ErrNoRows:
	default:
		return &pb.Ack{Success: false}, fmt.Errorf("failed to check the step's rounds: %w", err)
	}

	var err error
	// Insert with embedded subqueries for provider_id and region_id
	// prefetch_percent_ceil is a NOT NULL BOOL with a DEFAULT FALSE, so
	// we can just deref the pointer with GetPrefetchPercentCeil (returns
	// false when unset). Older clients that don't send the field still
	// keep the pre-feature floor behaviour.
	prefetchCeil := req.GetPrefetchPercentCeil()
	if req.MaxWorkers == nil {
		_, err = s.db.ExecContext(ctx, `
			INSERT INTO recruiter (
				step_id, rank, protofilter,
				worker_concurrency, worker_prefetch, rounds, timeout,
				cpu_per_task, memory_per_task, disk_per_task, gpu_per_task,
				image, gpu_image,
				prefetch_percent, concurrency_min, concurrency_max,
				memory_shared_per_task, disk_shared_per_task,
				prefetch_percent_ceil,
				swap_proportion,
				extra_storage_gb, extra_storage_type
			) VALUES (
				$1, $2, $3,
				$4, $5, $6, $7,
				$8, $9, $10, $11,
				$12, $13,
				$14, $15, $16,
				$17, $18,
				$19,
				$20,
				$21, $22
			)
		`,
			req.StepId, req.Rank, req.Protofilter,
			req.Concurrency, req.Prefetch, req.Rounds, req.Timeout,
			req.CpuPerTask, req.MemoryPerTask, req.DiskPerTask, req.GpuPerTask,
			req.Image, req.GpuImage,
			req.PrefetchPercent, req.ConcurrencyMin, req.ConcurrencyMax,
			req.MemorySharedPerTask, req.DiskSharedPerTask,
			prefetchCeil,
			req.SwapProportion,
			req.ExtraStorageGb, req.ExtraStorageType,
		)
	} else {
		_, err = s.db.ExecContext(ctx, `
			INSERT INTO recruiter (
				step_id, rank, protofilter,
				worker_concurrency, worker_prefetch, maximum_workers, rounds, timeout,
				cpu_per_task, memory_per_task, disk_per_task, gpu_per_task,
				image, gpu_image,
				prefetch_percent, concurrency_min, concurrency_max,
				memory_shared_per_task, disk_shared_per_task,
				prefetch_percent_ceil,
				swap_proportion,
				extra_storage_gb, extra_storage_type
			) VALUES (
				$1, $2, $3,
				$4, $5, $6, $7, $8,
				$9, $10, $11, $12,
				$13, $14,
				$15, $16, $17,
				$18, $19,
				$20,
				$21,
				$22, $23
			)
		`,
			req.StepId, req.Rank, req.Protofilter,
			req.Concurrency, req.Prefetch, *req.MaxWorkers, req.Rounds, req.Timeout,
			req.CpuPerTask, req.MemoryPerTask, req.DiskPerTask, req.GpuPerTask,
			req.Image, req.GpuImage,
			req.PrefetchPercent, req.ConcurrencyMin, req.ConcurrencyMax,
			req.MemorySharedPerTask, req.DiskSharedPerTask,
			prefetchCeil,
			req.SwapProportion,
			req.ExtraStorageGb, req.ExtraStorageType,
		)
	}

	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to insert recruiter: %w", err)
	}

	// Auto-bump workflow maximum_workers if the recruiter's max exceeds it
	if req.MaxWorkers != nil {
		var wfID sql.NullInt32
		var wfMax sql.NullInt32
		err := s.db.QueryRowContext(ctx,
			`SELECT w.workflow_id, w.maximum_workers
			 FROM step s JOIN workflow w ON s.workflow_id = w.workflow_id
			 WHERE s.step_id = $1`, req.StepId).Scan(&wfID, &wfMax)
		if err == nil && wfID.Valid && wfMax.Valid && *req.MaxWorkers > wfMax.Int32 {
			s.db.ExecContext(ctx,
				`UPDATE workflow SET maximum_workers = $1 WHERE workflow_id = $2`,
				*req.MaxWorkers, wfID.Int32)
			log.Printf("📈 Auto-bumped workflow %d maximum_workers from %d to %d (recruiter create on step %d)",
				wfID.Int32, wfMax.Int32, *req.MaxWorkers, req.StepId)
			// Without this WS event the UI's workflow.maximumWorkers
			// stays at the pre-bump value until a manual refresh — the
			// silent UPDATE was invisible to subscribers. See
			// WorkflowPage.handleMessage 'max_workers' action.
			ws.EmitWS("workflow", wfID.Int32, "max_workers", struct {
				WorkflowId     int32 `json:"workflowId"`
				MaximumWorkers int32 `json:"maximumWorkers"`
			}{WorkflowId: wfID.Int32, MaximumWorkers: *req.MaxWorkers})
		}
	}

	s.audit(ctx, "recruiter.create", "step", req.StepId, requestDetails(req))
	return &pb.Ack{Success: true}, nil
}

func (s *taskQueueServer) DeleteRecruiter(ctx context.Context, req *pb.RecruiterId) (*pb.Ack, error) {
	if err := s.refuseIfGating("DeleteRecruiter"); err != nil {
		return &pb.Ack{Success: false}, err
	}
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM recruiter
		WHERE step_id = $1 AND rank = $2
	`, req.StepId, req.Rank)

	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to delete recruiter: %w", err)
	}

	s.audit(ctx, "recruiter.delete", "step", req.StepId, requestDetails(req))
	return &pb.Ack{Success: true}, nil
}

func (s *taskQueueServer) UpdateRecruiter(ctx context.Context, req *pb.RecruiterUpdate) (*pb.Ack, error) {
	if err := s.refuseIfGating("UpdateRecruiter"); err != nil {
		return nil, err
	}
	// begin transaction
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to start transaction: %w", err)
	}
	defer tx.Rollback()
	if req.Rounds != nil && *req.Rounds <= 0 {
		return &pb.Ack{Success: false}, fmt.Errorf("rounds (number of rounds of execution desired to achieve the current load) must be strictly positive")
	}
	if req.Protofilter != nil && *req.Protofilter != "" {
		if _, err := protofilter.ParseProtofilter(*req.Protofilter); err != nil {
			return &pb.Ack{Success: false}, fmt.Errorf("invalid protofilter: %w", err)
		}
	}

	clauses := []string{}
	args := []any{}

	if req.Protofilter != nil {
		clauses = append(clauses, fmt.Sprintf("protofilter = $%d", len(args)+1))
		args = append(args, *req.Protofilter)
	}
	if req.Concurrency != nil {
		clauses = append(clauses, fmt.Sprintf("worker_concurrency = $%d", len(args)+1))
		args = append(args, *req.Concurrency)
	}
	if req.Prefetch != nil {
		clauses = append(clauses, fmt.Sprintf("worker_prefetch = $%d", len(args)+1))
		args = append(args, *req.Prefetch)
	}
	if req.MaxWorkers != nil {
		clauses = append(clauses, fmt.Sprintf("maximum_workers = $%d", len(args)+1))
		args = append(args, *req.MaxWorkers)
	}
	if req.Rounds != nil {
		clauses = append(clauses, fmt.Sprintf("rounds = $%d", len(args)+1))
		args = append(args, *req.Rounds)
	}
	if req.Timeout != nil {
		clauses = append(clauses, fmt.Sprintf("timeout = $%d", len(args)+1))
		args = append(args, *req.Timeout)
	}
	if req.CpuPerTask != nil {
		clauses = append(clauses, fmt.Sprintf("cpu_per_task = $%d", len(args)+1))
		args = append(args, *req.CpuPerTask)
	}
	if req.MemoryPerTask != nil {
		clauses = append(clauses, fmt.Sprintf("memory_per_task = $%d", len(args)+1))
		args = append(args, *req.MemoryPerTask)
	}
	if req.DiskPerTask != nil {
		clauses = append(clauses, fmt.Sprintf("disk_per_task = $%d", len(args)+1))
		args = append(args, *req.DiskPerTask)
	}
	if req.GpuPerTask != nil {
		clauses = append(clauses, fmt.Sprintf("gpu_per_task = $%d", len(args)+1))
		args = append(args, *req.GpuPerTask)
	}
	if req.Image != nil {
		clauses = append(clauses, fmt.Sprintf("image = $%d", len(args)+1))
		args = append(args, *req.Image)
	}
	if req.GpuImage != nil {
		clauses = append(clauses, fmt.Sprintf("gpu_image = $%d", len(args)+1))
		args = append(args, *req.GpuImage)
	}
	if req.PrefetchPercent != nil {
		clauses = append(clauses, fmt.Sprintf("prefetch_percent = $%d", len(args)+1))
		args = append(args, *req.PrefetchPercent)
	}
	if req.ConcurrencyMin != nil {
		clauses = append(clauses, fmt.Sprintf("concurrency_min = $%d", len(args)+1))
		args = append(args, *req.ConcurrencyMin)
	}
	if req.ConcurrencyMax != nil {
		clauses = append(clauses, fmt.Sprintf("concurrency_max = $%d", len(args)+1))
		args = append(args, *req.ConcurrencyMax)
	}
	if req.MemorySharedPerTask != nil {
		clauses = append(clauses, fmt.Sprintf("memory_shared_per_task = $%d", len(args)+1))
		args = append(args, *req.MemorySharedPerTask)
	}
	if req.DiskSharedPerTask != nil {
		clauses = append(clauses, fmt.Sprintf("disk_shared_per_task = $%d", len(args)+1))
		args = append(args, *req.DiskSharedPerTask)
	}
	if req.PrefetchPercentCeil != nil {
		clauses = append(clauses, fmt.Sprintf("prefetch_percent_ceil = $%d", len(args)+1))
		args = append(args, *req.PrefetchPercentCeil)
	}
	if req.SwapProportion != nil {
		clauses = append(clauses, fmt.Sprintf("swap_proportion = $%d", len(args)+1))
		args = append(args, *req.SwapProportion)
	}
	if req.ExtraStorageGb != nil {
		clauses = append(clauses, fmt.Sprintf("extra_storage_gb = $%d", len(args)+1))
		args = append(args, *req.ExtraStorageGb)
	}
	if req.ExtraStorageType != nil {
		clauses = append(clauses, fmt.Sprintf("extra_storage_type = $%d", len(args)+1))
		args = append(args, *req.ExtraStorageType)
	}

	if len(clauses) == 0 {
		return &pb.Ack{Success: false}, fmt.Errorf("no fields to update")
	}

	// single statement: update + validate; ensure we always get a row back for status
	q := fmt.Sprintf(`
        WITH updated AS (
            UPDATE recruiter
            SET %s
            WHERE step_id = $%d AND rank = $%d
            RETURNING worker_concurrency, worker_prefetch,
                      cpu_per_task, memory_per_task, disk_per_task, gpu_per_task,
                      prefetch_percent
        ),
        verdict AS (
            SELECT CASE
                WHEN (worker_concurrency IS NULL
                      AND cpu_per_task IS NULL
                      AND memory_per_task IS NULL
                      AND disk_per_task IS NULL
                      AND gpu_per_task IS NULL)
                     THEN 'missing_concurrency'
                WHEN (worker_prefetch IS NULL
                      AND prefetch_percent IS NULL)
                     THEN 'missing_prefetch'
                ELSE 'ok'
            END AS status
            FROM updated
        )
        SELECT COALESCE((SELECT status FROM verdict), 'not_found') AS status;
    `, strings.Join(clauses, ", "), len(args)+1, len(args)+2)

	args = append(args, req.StepId, req.Rank)

	var status string
	if err := tx.QueryRowContext(ctx, q, args...).Scan(&status); err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to update recruiter: %w", err)
	}

	switch status {
	case "ok":
		// rounds is a property of the step: apply it to all its recruiters
		// (docs/reference/recruitment.md).
		if req.Rounds != nil {
			if _, err := tx.ExecContext(ctx,
				`UPDATE recruiter SET rounds = $1 WHERE step_id = $2 AND rank <> $3`,
				*req.Rounds, req.StepId, req.Rank); err != nil {
				return &pb.Ack{Success: false}, fmt.Errorf("failed to apply rounds to the step's other recruiters: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return &pb.Ack{Success: false}, fmt.Errorf("failed to commit recruiter update: %w", err)
		}
		// Auto-bump workflow maximum_workers if the recruiter's new max exceeds it
		if req.MaxWorkers != nil {
			var wfID sql.NullInt32
			var wfMax sql.NullInt32
			err := s.db.QueryRowContext(ctx,
				`SELECT w.workflow_id, w.maximum_workers
				 FROM step s JOIN workflow w ON s.workflow_id = w.workflow_id
				 WHERE s.step_id = $1`, req.StepId).Scan(&wfID, &wfMax)
			if err == nil && wfID.Valid && wfMax.Valid && *req.MaxWorkers > wfMax.Int32 {
				s.db.ExecContext(ctx,
					`UPDATE workflow SET maximum_workers = $1 WHERE workflow_id = $2`,
					*req.MaxWorkers, wfID.Int32)
				log.Printf("📈 Auto-bumped workflow %d maximum_workers from %d to %d (recruiter update on step %d)",
					wfID.Int32, wfMax.Int32, *req.MaxWorkers, req.StepId)
				// Notify UI subscribers — see CreateRecruiter for the
				// same rationale.
				ws.EmitWS("workflow", wfID.Int32, "max_workers", struct {
					WorkflowId     int32 `json:"workflowId"`
					MaximumWorkers int32 `json:"maximumWorkers"`
				}{WorkflowId: wfID.Int32, MaximumWorkers: *req.MaxWorkers})
			}
		}
		s.audit(ctx, "recruiter.update", "step", req.StepId, requestDetails(req))
		return &pb.Ack{Success: true}, nil
	case "missing_concurrency":
		// tx will rollback by defer
		return &pb.Ack{Success: false}, fmt.Errorf("update would leave neither worker_concurrency nor per-task requirements set")
	case "missing_prefetch":
		// tx will rollback by defer
		return &pb.Ack{Success: false}, fmt.Errorf("update would leave neither worker_prefetch nor prefetch_percent set")
	case "not_found":
		// tx will rollback by defer
		return &pb.Ack{Success: false}, fmt.Errorf("recruiter not found for step_id=%d rank=%d", req.StepId, req.Rank)
	default:
		// tx will rollback by defer
		return &pb.Ack{Success: false}, fmt.Errorf("unexpected recruiter update status: %s", status)
	}
}

func (s *taskQueueServer) ListWorkflows(ctx context.Context, req *pb.WorkflowFilter) (*pb.WorkflowList, error) {
	// Join to template_run + workflow_template + scitq_user so every row
	// carries its launch provenance (template name/version for RunTemplate-
	// launched workflows, script_name for local-Python ad-hoc runs) and so
	// we can filter by username in a single SQL pass — no separate
	// scitq_user lookup. LEFT JOINs throughout: older workflows created
	// before the template_run link existed stay visible with NULLs.
	//
	// User filter joins via w.created_by (populated on every workflow
	// insert in CreateWorkflow). The older path of joining via
	// template_run.run_by silently dropped workflows that weren't
	// launched through a template — see migration 000036.
	// LATERAL on template_run: a single workflow can have multiple
	// template_run rows (re-runs, chained runs, ad-hoc re-submits). A
	// plain LEFT JOIN multiplies the result row count by the number of
	// template_runs, producing duplicate workflow_id entries in the
	// final list. The LATERAL with LIMIT 1 pins each workflow to exactly
	// one provenance row (the most recent template_run by id). Without
	// this, the UI's keyed-each block sees duplicate keys and throws.
	query := `
        SELECT w.workflow_id, w.workflow_name, w.status, w.run_strategy, w.maximum_workers, w.live,
               tr.template_run_id, wt.name, wt.version,
               tr.script_name, tr.script_sha256,
               w.parent_workflow_id,
               -- R-status workers attached to any step of this workflow.
               -- The UI distinguishes "idle (no eligible worker)" from
               -- "running" via this — a workflow can be R with pending
               -- tasks but no worker on its steps, in which case the
               -- assignment loop can't make progress until a recruiter
               -- spawns one or an operator attaches one.
               (SELECT count(*) FROM worker wkr
                JOIN step st ON st.step_id = wkr.step_id
                WHERE st.workflow_id = w.workflow_id
                  AND wkr.status = 'R'
                  AND wkr.deleted_at IS NULL) AS eligible_worker_count
        FROM workflow w
        LEFT JOIN LATERAL (
            SELECT template_run_id, workflow_template_id, script_name, script_sha256
            FROM template_run
            WHERE workflow_id = w.workflow_id
            ORDER BY template_run_id DESC
            LIMIT 1
        ) tr ON TRUE
        LEFT JOIN workflow_template wt ON wt.workflow_template_id = tr.workflow_template_id
        LEFT JOIN scitq_user u ON u.user_id = w.created_by
    `
	var args []interface{}

	// WHERE clauses are accumulated and joined below; pagination params are
	// appended after WHERE/ORDER BY using the running $N count.
	where := []string{}
	if req.NameLike != nil {
		// Wrap with % wildcards on the server so callers send a plain
		// substring (e.g. "biomscope") without having to know about SQL
		// LIKE syntax. Idempotent: %biomscope% becomes %%biomscope%% which
		// ILIKE evaluates the same way.
		args = append(args, "%"+*req.NameLike+"%")
		where = append(where, fmt.Sprintf("w.workflow_name ILIKE $%d", len(args)))
	}
	if req.UsernameFilter != nil && *req.UsernameFilter != "" {
		// Resolve "@me" to the authenticated caller; anything else is a
		// literal username. The username→user_id resolution is folded
		// into the main query via the scitq_user join — no separate
		// lookup. Unknown usernames produce zero rows (intentional;
		// callers can validate against ListUsers if they need a hard
		// error).
		username := *req.UsernameFilter
		if username == "@me" {
			caller := GetUserFromContext(ctx)
			if caller == nil {
				return nil, fmt.Errorf("username_filter '@me' requires an authenticated session")
			}
			username = caller.Username
		}
		args = append(args, username)
		where = append(where, fmt.Sprintf("u.username = $%d", len(args)))
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY w.workflow_id DESC"

	// Add LIMIT clause if provided
	if req.Limit != nil {
		limit := int(*req.Limit)
		if limit < 1 {
			limit = 1 // Ensure at least 1 result
		}
		args = append(args, limit)
		query += fmt.Sprintf(" LIMIT $%d", len(args))
	}

	// Add OFFSET clause if provided
	if req.Offset != nil {
		offset := int(*req.Offset)
		if offset < 0 {
			offset = 0 // No negative offset
		}
		args = append(args, offset)
		query += fmt.Sprintf(" OFFSET $%d", len(args))
	}

	// Execute the query with context
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query workflows: %w", err)
	}
	defer rows.Close()

	// Process query results
	var workflows []*pb.Workflow
	for rows.Next() {
		var wf pb.Workflow
		var templateRunID, parentWorkflowID sql.NullInt32
		var templateName, templateVersion, scriptName, scriptSha sql.NullString
		if err := rows.Scan(&wf.WorkflowId, &wf.Name, &wf.Status, &wf.RunStrategy, &wf.MaximumWorkers, &wf.Live,
			&templateRunID, &templateName, &templateVersion, &scriptName, &scriptSha, &parentWorkflowID,
			&wf.EligibleWorkerCount); err != nil {
			return nil, fmt.Errorf("failed to scan workflow: %w", err)
		}
		if templateRunID.Valid {
			wf.TemplateRunId = proto.Int32(templateRunID.Int32)
		}
		if templateName.Valid {
			wf.TemplateName = proto.String(templateName.String)
		}
		if templateVersion.Valid {
			wf.TemplateVersion = proto.String(templateVersion.String)
		}
		if scriptName.Valid {
			wf.ScriptName = proto.String(scriptName.String)
		}
		if scriptSha.Valid {
			wf.ScriptSha256 = proto.String(scriptSha.String)
		}
		if parentWorkflowID.Valid {
			wf.ParentWorkflowId = proto.Int32(parentWorkflowID.Int32)
		}
		// Populate progress from in-memory step stats aggregator (no DB hit)
		s.stats.mu.Lock()
		c := workflowCounters(s.stats.data[wf.WorkflowId])
		s.stats.mu.Unlock()
		wf.TotalTasks, wf.SucceededTasks, wf.FailedTasks = c.TotalTasks, c.SucceededTasks, c.FailedTasks
		wf.RunningTasks, wf.RetryingTasks = c.RunningTasks, c.RetryingTasks

		workflows = append(workflows, &wf)
	}

	// Check for errors during iteration
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating workflows: %w", err)
	}

	return &pb.WorkflowList{Workflows: workflows}, nil
}

func (s *taskQueueServer) CreateWorkflow(ctx context.Context, req *pb.WorkflowRequest) (*pb.WorkflowId, error) {
	if req.Name == "" {
		return nil, fmt.Errorf("workflow name is required")
	}

	if req.RunStrategy == nil || *req.RunStrategy == "" {
		defaultRunStrategy := "B"
		req.RunStrategy = &defaultRunStrategy
	}

	statusVal := "P"
	if req.Status != nil && strings.TrimSpace(*req.Status) != "" {
		normalized, err := normalizeWorkflowStatus(*req.Status)
		if err != nil {
			return nil, err
		}
		statusVal = normalized
	}

	liveVal := req.Live != nil && *req.Live

	// Capture creator from the authenticated context. Unauthenticated
	// (e.g. internal-only) creates leave this NULL — the column is
	// nullable for backward compatibility with pre-migration rows.
	var createdBy *int32
	var createdByUsername *string
	if u := GetUserFromContext(ctx); u != nil {
		uid := int32(u.UserID)
		createdBy = &uid
		uname := u.Username
		createdByUsername = &uname
	}

	var workflowID int32
	var err error
	if req.MaximumWorkers == nil {
		err = s.db.QueryRow(`
			INSERT INTO workflow (workflow_name, run_strategy, status, live, created_by)
			VALUES ($1, $2, $3, $4, $5)
			RETURNING workflow_id
		`, req.Name, req.RunStrategy, statusVal, liveVal, createdBy).Scan(&workflowID)
	} else {
		err = s.db.QueryRow(`
		INSERT INTO workflow (workflow_name, run_strategy, maximum_workers, status, live, created_by)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING workflow_id
	`, req.Name, req.RunStrategy, *req.MaximumWorkers, statusVal, liveVal, createdBy).Scan(&workflowID)
	}

	if err != nil {
		return nil, fmt.Errorf("failed to insert workflow: %w", err)
	}

	ws.EmitWS("workflow", workflowID, "created", struct {
		WorkflowId        int32   `json:"workflowId"`
		Name              *string `json:"name,omitempty"`
		Status            *string `json:"status,omitempty"`
		CreatedByUsername *string `json:"createdByUsername,omitempty"`
	}{
		WorkflowId:        workflowID,
		Name:              &req.Name,
		Status:            &statusVal,
		CreatedByUsername: createdByUsername,
	})
	return &pb.WorkflowId{WorkflowId: workflowID}, nil
}

func normalizeWorkflowStatus(value string) (string, error) {
	normalized := strings.ToUpper(strings.TrimSpace(value))
	if len(normalized) != 1 {
		return "", fmt.Errorf("invalid workflow status: %q", value)
	}
	switch normalized {
	case "P", "R", "S", "F", "Z", "D":
		return normalized, nil
	default:
		return "", fmt.Errorf("invalid workflow status: %q", value)
	}
}

func (s *taskQueueServer) UpdateWorkflowStatus(ctx context.Context, req *pb.WorkflowStatusUpdate) (*pb.Ack, error) {
	if GetUserFromContext(ctx) == nil {
		return nil, status.Error(codes.PermissionDenied, "user authentication required")
	}
	if req.WorkflowId == 0 {
		return nil, status.Error(codes.InvalidArgument, "workflow_id is required")
	}

	// status is optional: empty string means "don't change status".
	var statusVal string
	if req.Status != "" {
		s2, err := normalizeWorkflowStatus(req.Status)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		statusVal = s2
	}

	if statusVal == "" && req.MaximumWorkers == nil {
		return nil, status.Error(codes.InvalidArgument, "nothing to update: provide status and/or maximum_workers")
	}

	var (
		setClauses []string
		args       []any
	)
	if statusVal != "" {
		args = append(args, statusVal)
		setClauses = append(setClauses, fmt.Sprintf("status = $%d", len(args)))
	}
	if req.MaximumWorkers != nil {
		args = append(args, *req.MaximumWorkers)
		setClauses = append(setClauses, fmt.Sprintf("maximum_workers = $%d", len(args)))
	}
	args = append(args, req.WorkflowId)
	query := fmt.Sprintf(`UPDATE workflow SET %s WHERE workflow_id = $%d`, strings.Join(setClauses, ", "), len(args))
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to update workflow: %w", err)
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		return nil, status.Error(codes.NotFound, "workflow not found")
	}

	if statusVal != "" {
		ws.EmitWS("workflow", req.WorkflowId, "status", struct {
			WorkflowId int32  `json:"workflowId"`
			Status     string `json:"status"`
		}{
			WorkflowId: req.WorkflowId,
			Status:     statusVal,
		})

		if statusVal == "R" {
			s.triggerAssign()
		}
	}
	s.audit(ctx, "workflow.update", "workflow", req.WorkflowId, requestDetails(req))
	return &pb.Ack{Success: true}, nil
}

func (s *taskQueueServer) DebugAssignTask(ctx context.Context, req *pb.DebugAssignRequest) (*pb.Ack, error) {
	if GetUserFromContext(ctx) == nil {
		return nil, status.Error(codes.PermissionDenied, "user authentication required")
	}
	if req.WorkflowId == 0 || req.TaskId == 0 {
		return nil, status.Error(codes.InvalidArgument, "workflow_id and task_id are required")
	}

	var wfStatus string
	err := s.db.QueryRowContext(ctx, `SELECT status FROM workflow WHERE workflow_id = $1`, req.WorkflowId).Scan(&wfStatus)
	if err == sql.ErrNoRows {
		return nil, status.Error(codes.NotFound, "workflow not found")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to load workflow status: %w", err)
	}
	if wfStatus != "D" {
		return nil, status.Error(codes.FailedPrecondition, "workflow must be in Debug mode")
	}

	var taskWorkflowID sql.NullInt32
	var taskStatus string
	var stepID sql.NullInt32
	err = s.db.QueryRowContext(ctx, `
		SELECT s.workflow_id, t.status, t.step_id
		FROM task t
		LEFT JOIN step s ON s.step_id = t.step_id
		WHERE t.task_id = $1
	`, req.TaskId).Scan(&taskWorkflowID, &taskStatus, &stepID)
	if err == sql.ErrNoRows {
		return nil, status.Error(codes.NotFound, "task not found")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to load task: %w", err)
	}
	if !taskWorkflowID.Valid || taskWorkflowID.Int32 != req.WorkflowId {
		return nil, status.Error(codes.InvalidArgument, "task does not belong to workflow")
	}
	if taskStatus != "P" {
		return nil, status.Error(codes.FailedPrecondition, "task must be Pending")
	}

	var depsSatisfied bool
	err = s.db.QueryRowContext(ctx, `
		SELECT NOT EXISTS (
			SELECT 1
			FROM task_dependencies d
			JOIN task t ON d.prerequisite_task_id = t.task_id
			WHERE d.dependent_task_id = $1
			  AND NOT (t.status = 'S' OR (t.status = 'F' AND d.accept_failure AND (t.retry = 0 OR t.failure_class = 'upstream')))
		)
	`, req.TaskId).Scan(&depsSatisfied)
	if err != nil {
		return nil, fmt.Errorf("failed to check task dependencies: %w", err)
	}
	if !depsSatisfied {
		return nil, status.Error(codes.FailedPrecondition, "task dependencies not satisfied")
	}

	_, _, err = s.assignSingleTask(req.TaskId)
	if err != nil {
		if strings.Contains(err.Error(), "no compatible worker") {
			return nil, status.Error(codes.ResourceExhausted, err.Error())
		}
		return nil, err
	}
	return &pb.Ack{Success: true}, nil
}

func (s *taskQueueServer) DebugRecruitStep(ctx context.Context, req *pb.DebugRecruitRequest) (*pb.Ack, error) {
	if GetUserFromContext(ctx) == nil {
		return nil, status.Error(codes.PermissionDenied, "user authentication required")
	}
	if req.WorkflowId == 0 || req.StepId == 0 {
		return nil, status.Error(codes.InvalidArgument, "workflow_id and step_id are required")
	}

	var wfStatus string
	err := s.db.QueryRowContext(ctx, `SELECT status FROM workflow WHERE workflow_id = $1`, req.WorkflowId).Scan(&wfStatus)
	if err == sql.ErrNoRows {
		return nil, status.Error(codes.NotFound, "workflow not found")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to load workflow status: %w", err)
	}
	if wfStatus != "D" {
		return nil, status.Error(codes.FailedPrecondition, "workflow must be in Debug mode")
	}

	var stepWorkflowID int32
	err = s.db.QueryRowContext(ctx, `SELECT workflow_id FROM step WHERE step_id = $1`, req.StepId).Scan(&stepWorkflowID)
	if err == sql.ErrNoRows {
		return nil, status.Error(codes.NotFound, "step not found")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to load step: %w", err)
	}
	if stepWorkflowID != req.WorkflowId {
		return nil, status.Error(codes.InvalidArgument, "step does not belong to workflow")
	}

	if err := recruitment.DebugRecruitStep(ctx, s.db, &s.qm, s, req.StepId, s.cfg.Scitq.SwapProportion); err != nil {
		return nil, fmt.Errorf("failed to run debug recruitment: %w", err)
	}
	return &pb.Ack{Success: true}, nil
}

func (s *taskQueueServer) DebugRetryTask(ctx context.Context, req *pb.RetryTaskRequest) (*pb.TaskResponse, error) {
	return s.retryTaskInternal(ctx, req, "D", true, retryOverrides{})
}

func (s *taskQueueServer) ListDependentPendingTasks(ctx context.Context, req *pb.TaskId) (*pb.TaskIds, error) {
	var taskIDs []int32
	rows, err := s.db.QueryContext(ctx, `
		SELECT t.task_id
		FROM task_dependencies d
		JOIN task t ON d.dependent_task_id = t.task_id
		WHERE d.prerequisite_task_id = $1
		  AND t.status = 'P'
		ORDER BY t.task_id ASC
	`, req.TaskId)
	if err != nil {
		return nil, fmt.Errorf("failed to query dependent tasks: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id int32
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("failed to scan dependent task: %w", err)
		}
		taskIDs = append(taskIDs, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read dependent tasks: %w", err)
	}

	return &pb.TaskIds{TaskIds: taskIDs}, nil
}

// emitDeletedTasksForWorkflow emits a WebSocket "task.deleted" event for every task belonging to a workflow.
func (s *taskQueueServer) emitDeletedTasksForWorkflow(workflowID int32) {
	rows, err := s.db.Query(
		`SELECT t.task_id, t.worker_id, t.status FROM step s JOIN task t ON t.step_id=s.step_id WHERE s.workflow_id=$1`, workflowID)
	if err != nil {
		log.Printf("⚠️ Failed to fetch tasks for workflow %d for deletion event: %v", workflowID, err)
		return
	}
	defer rows.Close()

	for rows.Next() {
		var taskID int32
		var workerID sql.NullInt32
		var status string
		if err := rows.Scan(&taskID, &workerID, &status); err != nil {
			log.Printf("⚠️ Failed to scan task id for workflow %d: %v", workflowID, err)
			continue
		}

		ws.EmitWS("task", taskID, "deleted", struct {
			TaskId   int32  `json:"taskId"`
			WorkerId int32  `json:"workerId,omitempty"`
			Status   string `json:"status"`
		}{
			TaskId: taskID,
			WorkerId: func() int32 {
				if workerID.Valid {
					return workerID.Int32
				}
				return 0
			}(),
			Status: status,
		})
	}
}

func (s *taskQueueServer) DeleteWorkflow(ctx context.Context, req *pb.WorkflowId) (*pb.Ack, error) {
	s.emitDeletedTasksForWorkflow(req.WorkflowId)

	// Signal all running tasks of this workflow with SIGKILL *before* the
	// cascade delete removes the rows. Workers that poll while the signal
	// is queued will see signal='K' in PingAndTakeNewTasks and run their
	// normal signal handler (clean docker kill + status update).
	//
	// We record `signalAt` and then wait below for every involved worker
	// to ping AFTER that moment — i.e. each worker has been told about
	// the SIGKILL — before we cascade-delete. Without this wait the
	// cascade vacates the task rows in the same DB roundtrip and a
	// worker that polls 50ms later sees nothing to signal; the tasks
	// keep running until orphan-detect kicks in (which, on long-running
	// workers with empty journals, has been unreliable in practice).
	signalAt := time.Now()
	var signalledWorkers []int32
	if res, err := s.db.ExecContext(ctx,
		`UPDATE task SET signal = 'K'
		   WHERE step_id IN (SELECT step_id FROM step WHERE workflow_id = $1)
		     AND status IN ('A','C','D','O','R','U','V')`,
		req.WorkflowId); err == nil {
		if n, _ := res.RowsAffected(); n > 0 {
			log.Printf("🔪 DeleteWorkflow %d: queued SIGKILL on %d running task(s) before cascade delete",
				req.WorkflowId, n)
		}
		// Collect the workers that had at least one signalled task.
		// These are the ones whose ack we need to wait for.
		rows, err := s.db.QueryContext(ctx,
			`SELECT DISTINCT worker_id FROM task
			  WHERE step_id IN (SELECT step_id FROM step WHERE workflow_id = $1)
			    AND signal = 'K' AND worker_id IS NOT NULL`,
			req.WorkflowId)
		if err == nil {
			for rows.Next() {
				var wid int32
				if rows.Scan(&wid) == nil {
					signalledWorkers = append(signalledWorkers, wid)
				}
			}
			rows.Close()
		}
	} else {
		// Non-fatal: the orphan-kill on each worker still cleans up.
		log.Printf("⚠️ DeleteWorkflow %d: pre-delete signal queue failed (%v); relying on client orphan-kill",
			req.WorkflowId, err)
	}

	// Wait until each involved worker has pinged since signalAt — that's
	// our proof the SIGKILL was actually delivered in a PingAndTakeNewTasks
	// response and the worker had a chance to act on it. Hard cap at 15s
	// so an unreachable worker doesn't wedge the delete indefinitely:
	// past that, fall through and let orphan-detect handle it when the
	// worker eventually reconnects.
	if len(signalledWorkers) > 0 {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			var notReady int
			err := s.db.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM worker
				  WHERE worker_id = ANY($1::int[])
				    AND deleted_at IS NULL
				    AND (last_ping IS NULL OR last_ping < $2)`,
				pq.Array(signalledWorkers), signalAt,
			).Scan(&notReady)
			if err != nil {
				log.Printf("⚠️ DeleteWorkflow %d: ping-ack query failed (%v); proceeding to delete", req.WorkflowId, err)
				break
			}
			if notReady == 0 {
				log.Printf("✅ DeleteWorkflow %d: all %d involved worker(s) acknowledged signal — cascading delete",
					req.WorkflowId, len(signalledWorkers))
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		if time.Now().After(deadline) {
			log.Printf("⚠️ DeleteWorkflow %d: timed out waiting for worker ping-ack (15s); proceeding to delete — orphan-detect will catch any stragglers",
				req.WorkflowId)
		}
	}

	// Free workers: promote workflow-scoped workers to global. We catch
	// two flavors of "involved with this workflow":
	//   (a) currently sitting on one of this workflow's steps
	//       (worker.step_id IN workflow's steps)
	//   (b) had at least one task on this workflow, even if the worker
	//       is currently between assignments (step_id NULL). This is
	//       the case that previously slipped through and left bioit /
	//       bioit3 stuck at recyclable_scope='W' after the parent
	//       workflow was deleted.
	// Either is sufficient: workflow-scoped workers exist *because of*
	// this workflow, so deleting it releases them by definition.
	if _, err := s.db.Exec(
		`UPDATE worker SET recyclable_scope='G'
		   WHERE recyclable_scope='W'
		     AND deleted_at IS NULL
		     AND (
		       step_id IN (SELECT step_id FROM step WHERE workflow_id=$1)
		       OR worker_id IN (
		         SELECT DISTINCT t.worker_id FROM task t
		           JOIN step s ON s.step_id = t.step_id
		           WHERE s.workflow_id=$1 AND t.worker_id IS NOT NULL
		       )
		     )`,
		req.WorkflowId,
	); err != nil {
		log.Printf("⚠️ DeleteWorkflow %d: promote-to-G failed: %v", req.WorkflowId, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to delete workflow: %w", err)
	}
	defer tx.Rollback()
	taskIDs, err := deleteStepTasks(ctx, tx, "workflow_id = $1", req.WorkflowId)
	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to delete workflow tasks: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM workflow WHERE workflow_id = $1`, req.WorkflowId); err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to delete workflow: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to delete workflow: %w", err)
	}
	go s.removeTaskLogs(taskIDs)

	s.stats.RemoveWorkflow(req.WorkflowId)

	// Emit deletion events for workflow and associated step-stats (use workflowId as the WS id)
	//ws.EmitWS("step-stats", req.WorkflowId, "workflow_deleted", struct {
	//	WorkflowId int32 `json:"workflowId"`
	//}{WorkflowId: req.WorkflowId})

	ws.EmitWS("workflow", req.WorkflowId, "deleted", struct {
		WorkflowId int32 `json:"workflowId"`
	}{WorkflowId: req.WorkflowId})
	s.audit(ctx, "workflow.delete", "workflow", req.WorkflowId, nil)
	return &pb.Ack{Success: true}, nil
}

func (s *taskQueueServer) ListSteps(ctx context.Context, req *pb.StepFilter) (*pb.StepList, error) {
	query := `
		SELECT step_id, workflow_name, step_name 
		FROM step s 
		JOIN workflow w ON w.workflow_id = s.workflow_id 
		WHERE s.workflow_id = $1
	`
	args := []interface{}{req.WorkflowId}
	paramCount := 1

	if req.Limit != nil {
		limit := int(*req.Limit)
		if limit < 1 {
			limit = 1
		}
		args = append(args, limit)
		paramCount++
		query += fmt.Sprintf(" LIMIT $%d", paramCount)
	}

	if req.Offset != nil {
		offset := int(*req.Offset)
		if offset < 0 {
			offset = 0
		}
		args = append(args, offset)
		paramCount++
		query += fmt.Sprintf(" OFFSET $%d", paramCount)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query steps: %w", err)
	}
	defer rows.Close()

	var steps []*pb.Step
	for rows.Next() {
		var st pb.Step
		if err := rows.Scan(&st.StepId, &st.WorkflowName, &st.Name); err != nil {
			return nil, fmt.Errorf("failed to scan step: %w", err)
		}
		steps = append(steps, &st)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating steps: %w", err)
	}

	return &pb.StepList{Steps: steps}, nil
}

func (s *taskQueueServer) CreateStep(ctx context.Context, req *pb.StepRequest) (*pb.StepId, error) {
	if req.Name == "" {
		return nil, fmt.Errorf("step name is required")
	}

	var stepID int32
	var workflowID int32
	var err error

	// quality_definition is optional JSON
	var qualityDef interface{} = nil
	if req.QualityDefinition != nil {
		qualityDef = *req.QualityDefinition
	}

	// output_lifetime: "workflow" -> 'W', "" / unset -> NULL. Anything
	// else is a client bug — reject it explicitly rather than silently
	// dropping it, otherwise a typo like "worflow" would look like
	// "cleanup didn't run" from the operator side.
	var outputLifetime interface{} = nil
	if req.OutputLifetime != nil && *req.OutputLifetime != "" {
		switch *req.OutputLifetime {
		case "workflow":
			outputLifetime = "W"
		default:
			return nil, status.Errorf(codes.InvalidArgument,
				"unknown output_lifetime %q (accepted: \"\", \"workflow\")",
				*req.OutputLifetime)
		}
	}

	// Definitive-failure policy: list of exit codes and/or a stderr
	// regex that the worker consults to classify a failure as
	// "won't be fixed by retrying". Both nullable; empty / unset
	// preserves the pre-feature behaviour (every failure retryable).
	var definitiveCodes interface{} = nil
	if len(req.DefinitiveExitCodes) > 0 {
		definitiveCodes = pq.Array(req.DefinitiveExitCodes)
	}
	var definitivePattern interface{} = nil
	if req.DefinitivePattern != nil && *req.DefinitivePattern != "" {
		// Compile check so a bad regex surfaces at step create instead
		// of silently failing on every task's failure classification.
		if _, reErr := regexp.Compile(*req.DefinitivePattern); reErr != nil {
			return nil, status.Errorf(codes.InvalidArgument,
				"invalid definitive_pattern regex %q: %v", *req.DefinitivePattern, reErr)
		}
		definitivePattern = *req.DefinitivePattern
	}

	if req.WorkflowId != nil && *req.WorkflowId != 0 {
		err = s.db.QueryRow(`
			INSERT INTO step (step_name, workflow_id, quality_definition, output_lifetime, definitive_exit_codes, definitive_pattern)
			VALUES ($1, $2, $3::jsonb, $4, $5, $6)
			RETURNING step_id, workflow_id
		`, req.Name, *req.WorkflowId, qualityDef, outputLifetime, definitiveCodes, definitivePattern).Scan(&stepID, &workflowID)
	} else if req.WorkflowName != nil {
		err = s.db.QueryRow(`
			WITH wf AS (
				SELECT w.workflow_id FROM workflow w WHERE w.workflow_name = $1
			)
			INSERT INTO step (step_name, workflow_id, quality_definition, output_lifetime, definitive_exit_codes, definitive_pattern)
			SELECT $2, wf.workflow_id, $3::jsonb, $4, $5, $6 FROM wf
			RETURNING step_id, workflow_id
		`, *req.WorkflowName, req.Name, qualityDef, outputLifetime, definitiveCodes, definitivePattern).Scan(&stepID, &workflowID)
	} else {
		return nil, fmt.Errorf("either workflow_id or workflow_name must be provided")
	}

	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("workflow not found")
	} else if err != nil {
		return nil, fmt.Errorf("failed to insert step: %w", err)
	}

	ws.EmitWS("step", workflowID, "created", struct {
		StepId       int32   `json:"stepId"`
		Name         *string `json:"name,omitempty"`
		WorkflowId   int32   `json:"workflowId"`
		WorkflowName *string `json:"workflowName,omitempty"`
	}{
		StepId:       stepID,
		Name:         &req.Name,
		WorkflowId:   workflowID,
		WorkflowName: req.WorkflowName,
	})

	// Update aggregator & emit initial step-stats snapshot
	if workflowID > 0 {
		s.stats.EnsureStep(workflowID, stepID)
		// Emit a minimal step-stats creation notice; UI initializes zeroes locally
		//ws.EmitWS("step-stats", workflowID, "created", struct {
		//	WorkflowId int32  `json:"workflowId"`
		//	StepId     int32  `json:"stepId"`
		//	StepName   string `json:"stepName,omitempty"`
		//}{
		//	WorkflowId: workflowID,
		//	StepId:     stepID,
		//	StepName:   req.Name,
		//})
	}

	return &pb.StepId{StepId: stepID}, nil
}

// DeleteTask removes a single task row. The schema's
// task_dependencies → task ON DELETE CASCADE (000001_init_schema.up.sql)
// drops the dependency edges on both sides automatically — nothing else
// needs to be touched.
//
// If the task is currently on a worker (status A/C/D/O/R/U/V), we queue
// a SIGKILL via the standard signal channel and wait — up to 15s — for
// the worker to ping AFTER signalAt before we DELETE the row. Without
// that wait, the cascade vacates the row in the same DB roundtrip and
// the worker that polls a moment later sees nothing to signal; the
// container keeps running until orphan-detect kicks in. The pattern
// mirrors DeleteWorkflow's pre-delete signal/wait flow.
func (s *taskQueueServer) DeleteTask(ctx context.Context, req *pb.TaskId) (*pb.Ack, error) {
	if GetUserFromContext(ctx) == nil {
		return nil, status.Error(codes.PermissionDenied, "user authentication required")
	}
	if req.TaskId == 0 {
		return nil, status.Error(codes.InvalidArgument, "task_id is required")
	}

	var taskStatus string
	var workerID sql.NullInt32
	err := s.db.QueryRowContext(ctx,
		`SELECT status, worker_id FROM task WHERE task_id = $1`,
		req.TaskId).Scan(&taskStatus, &workerID)
	if err == sql.ErrNoRows {
		return nil, status.Error(codes.NotFound, "task not found")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to look up task %d: %w", req.TaskId, err)
	}

	isActive := false
	switch taskStatus {
	case "A", "C", "D", "O", "R", "U", "V":
		isActive = true
	}

	if isActive && workerID.Valid {
		signalAt := time.Now()
		if _, err := s.db.ExecContext(ctx,
			`UPDATE task SET signal = 'K', signal_grace = NULL
			   WHERE task_id = $1 AND status IN ('A','C','D','O','R','U','V')`,
			req.TaskId); err != nil {
			log.Printf("⚠️ DeleteTask %d: pre-delete signal queue failed (%v); proceeding — orphan-detect will catch a leaked container",
				req.TaskId, err)
		} else {
			log.Printf("🔪 DeleteTask %d: queued SIGKILL on worker %d before delete", req.TaskId, workerID.Int32)
		}

		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			var notReady int
			err := s.db.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM worker
				  WHERE worker_id = $1
				    AND deleted_at IS NULL
				    AND (last_ping IS NULL OR last_ping < $2)`,
				workerID.Int32, signalAt,
			).Scan(&notReady)
			if err != nil {
				log.Printf("⚠️ DeleteTask %d: ping-ack query failed (%v); proceeding to delete", req.TaskId, err)
				break
			}
			if notReady == 0 {
				log.Printf("✅ DeleteTask %d: worker %d acknowledged signal — deleting", req.TaskId, workerID.Int32)
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		if time.Now().After(deadline) {
			log.Printf("⚠️ DeleteTask %d: timed out waiting for worker %d ping-ack (15s); deleting anyway — orphan-detect will catch a leaked container",
				req.TaskId, workerID.Int32)
		}
	}

	// Its dependents that failed because of it may run once it is gone.
	dependents, err := dependentsOf(ctx, s.db, req.TaskId)
	if err != nil {
		return nil, fmt.Errorf("failed to list dependents of task %d: %w", req.TaskId, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to delete task %d: %w", req.TaskId, err)
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM task WHERE task_id = $1`, req.TaskId)
	if err != nil {
		return nil, fmt.Errorf("failed to delete task %d: %w", req.TaskId, err)
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		return nil, status.Error(codes.NotFound, "task not found")
	}
	reopened, err := reopenUpstream(ctx, tx, dependents)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to delete task %d: %w", req.TaskId, err)
	}
	s.afterReopen(ctx, req.TaskId, reopened)
	s.removeTaskLogs([]int32{req.TaskId})

	payload := struct {
		TaskId   int32  `json:"taskId"`
		WorkerId int32  `json:"workerId,omitempty"`
		Status   string `json:"status"`
	}{
		TaskId: req.TaskId,
		Status: taskStatus,
	}
	if workerID.Valid {
		payload.WorkerId = workerID.Int32
	}
	ws.EmitWS("task", req.TaskId, "deleted", payload)

	// Nudge the assignment loop. The cascade on task_dependencies
	// (FK ON DELETE CASCADE — see 000001_init_schema.up.sql) drops every
	// edge that referenced this task as a prerequisite. Downstream tasks
	// in W may now have all their remaining edges satisfied; without
	// this trigger, promoteWaitingTasks won't re-evaluate them until
	// the next unrelated assignment cycle and a fan-in task can sit in
	// W forever (compile task 1010703 case: operator deleted 3 failed
	// hermes prereqs and the compile stayed stuck because nothing
	// re-checked its dependency state). triggerAssign also covers the
	// rarer "delete unblocked recruitment" angle.
	s.triggerAssign()

	s.audit(ctx, "task.delete", "task", req.TaskId, nil)
	return &pb.Ack{Success: true}, nil
}

func (s *taskQueueServer) DeleteStep(ctx context.Context, req *pb.StepId) (*pb.Ack, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to delete step: %w", err)
	}
	defer tx.Rollback()
	taskIDs, err := deleteStepTasks(ctx, tx, "step_id = $1", req.StepId)
	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to delete step tasks: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM step WHERE step_id = $1`, req.StepId); err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to delete step: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to delete step: %w", err)
	}
	go s.removeTaskLogs(taskIDs)

	workflowId := s.stats.RemoveStep(req.StepId)

	ws.EmitWS("step", workflowId, "deleted", struct {
		StepId int32 `json:"stepId"`
	}{StepId: req.StepId})
	return &pb.Ack{Success: true}, nil
}

func (s *taskQueueServer) GetWorkerStats(ctx context.Context, req *pb.GetWorkerStatsRequest) (*pb.GetWorkerStatsResponse, error) {
	resp := &pb.GetWorkerStatsResponse{
		WorkerStats: make(map[int32]*pb.WorkerStats),
	}

	for _, workerID := range req.WorkerIds {
		if v, ok := s.workerStats.Load(workerID); ok {
			if stats, ok := v.(*pb.WorkerStats); ok {
				resp.WorkerStats[workerID] = stats
			}
		}
	}

	return resp, nil
}

func (s *taskQueueServer) FetchList(ctx context.Context, req *pb.FetchListRequest) (*pb.FetchListResponse, error) {
	files, err := fetch.List(s.rcloneRemotes, req.Uri)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "fetch list for %s failed: %v", req.Uri, err)
	}

	return &pb.FetchListResponse{Files: files}, nil
}

// ReservePublishSuffix picks the `{unique_suffix}` of a workflow and reserves
// the folders it resolves to, in one step, so two workflows submitted before
// either publishes cannot pick the same folder. Candidates are "", "-1", …
// "-10"; the first one whose every <prefix><suffix>/ folder is free wins.
func (s *taskQueueServer) ReservePublishSuffix(ctx context.Context, req *pb.PublishSuffixRequest) (*pb.PublishSuffixResponse, error) {
	if len(req.Prefixes) == 0 {
		return nil, status.Error(codes.InvalidArgument, "no publish prefix given")
	}
	prefixes := slices.Compact(slices.Sorted(slices.Values(req.Prefixes)))
	for n := 0; n <= maxPublishSuffix; n++ {
		suffix := ""
		if n > 0 {
			suffix = fmt.Sprintf("-%d", n)
		}
		folders := make([]string, len(prefixes))
		for i, p := range prefixes {
			folders[i] = p + suffix + "/"
		}
		ok, err := s.reservePublishFolders(ctx, req.WorkflowId, folders)
		if err != nil {
			return nil, err
		}
		if ok {
			return &pb.PublishSuffixResponse{Suffix: suffix}, nil
		}
	}
	return nil, status.Errorf(codes.FailedPrecondition,
		"cannot resolve {unique_suffix}: the folders for '', '-1', … '-%d' are all in use under %v; "+
			"clean the parent folder or publish to a fresh root", maxPublishSuffix, prefixes)
}

const maxPublishSuffix = 10

// reservePublishFolders reserves folders for the workflow when all of them are
// free: no other workflow holds them and none directly holds a file. Folders
// the workflow already holds stay its own (a re-submission keeps its suffix).
func (s *taskQueueServer) reservePublishFolders(ctx context.Context, workflowID int32, folders []string) (bool, error) {
	var owned, taken int
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FILTER (WHERE workflow_id = $2), COUNT(*) FILTER (WHERE workflow_id <> $2)
		  FROM publish_reservation WHERE uri = ANY($1)`,
		pq.Array(folders), workflowID).Scan(&owned, &taken); err != nil {
		return false, status.Errorf(codes.Internal, "read publish reservations: %v", err)
	}
	if taken > 0 {
		return false, nil
	}
	if owned == len(folders) {
		return true, nil
	}
	for _, f := range folders {
		has, err := fetch.HasFiles(s.rcloneRemotes, f)
		if err != nil {
			return false, status.Errorf(codes.Unavailable, "list %s to check it is free: %v", f, err)
		}
		if has {
			return false, nil
		}
	}

	// The primary key settles a race with a concurrent reservation: the loser
	// inserts fewer rows than it asked for and rolls back.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, status.Errorf(codes.Internal, "begin: %v", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO publish_reservation (uri, workflow_id)
		SELECT unnest($1::text[]), $2
		ON CONFLICT (uri) DO NOTHING`,
		pq.Array(folders), workflowID); err != nil {
		return false, status.Errorf(codes.Internal, "reserve publish folders: %v", err)
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM publish_reservation WHERE uri = ANY($1) AND workflow_id = $2`,
		pq.Array(folders), workflowID).Scan(&owned); err != nil {
		return false, status.Errorf(codes.Internal, "read publish reservations: %v", err)
	}
	if owned != len(folders) {
		return false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, status.Errorf(codes.Internal, "commit publish reservation: %v", err)
	}
	return true, nil
}

func (s *taskQueueServer) FetchInfo(ctx context.Context, req *pb.FetchListRequest) (*pb.FetchInfoResponse, error) {
	cloudObject, err := fetch.Info(s.rcloneRemotes, req.Uri)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "fetch info for %s failed: %v", req.Uri, err)
	}

	return &pb.FetchInfoResponse{
		Uri:         cloudObject.Remote(),
		Filename:    filepath.Base(cloudObject.Remote()),
		Description: cloudObject.String(),
		Size:        cloudObject.Size(),
		IsFile:      fetch.IsFile(cloudObject),
		IsDir:       fetch.IsDir(cloudObject),
	}, nil
}

func (s *taskQueueServer) GetWorkspaceRoot(ctx context.Context, req *taskqueuepb.WorkspaceRootRequest) (*taskqueuepb.WorkspaceRootResponse, error) {
	providerName := req.GetProvider()
	region := req.GetRegion()

	provider, ok := s.providerConfig[providerName]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "unknown provider: %q", providerName)
	}

	root, ok := provider.GetWorkspaceRoot(region)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "no workspace root for region %q in provider %q", region, providerName)
	}

	return &taskqueuepb.WorkspaceRootResponse{
		RootUri: root,
	}, nil
}

func (s *taskQueueServer) GetResourceRoot(ctx context.Context, req *taskqueuepb.WorkspaceRootRequest) (*taskqueuepb.WorkspaceRootResponse, error) {
	providerName := req.GetProvider()
	region := req.GetRegion()

	provider, ok := s.providerConfig[providerName]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "unknown provider: %q", providerName)
	}

	root, ok := provider.GetResourceRoot(region)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "no resource root for region %q in provider %q", region, providerName)
	}

	return &taskqueuepb.WorkspaceRootResponse{
		RootUri: root,
	}, nil
}

func (s *taskQueueServer) RegisterSpecifications(ctx context.Context, req *taskqueuepb.ResourceSpec) (*taskqueuepb.Ack, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return &taskqueuepb.Ack{Success: false}, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()

	// Step 1: get the worker
	var currentFlavorId sql.NullInt64
	var currentRegionId sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT flavor_id,region_id FROM worker WHERE worker_id = $1 AND deleted_at IS NULL`, req.WorkerId).Scan(&currentFlavorId, &currentRegionId)
	if err == sql.ErrNoRows {
		return &taskqueuepb.Ack{Success: false}, fmt.Errorf("worker %s not found", req.WorkerId)
	} else if err != nil {
		return &taskqueuepb.Ack{Success: false}, fmt.Errorf("failed to fetch worker: %w", err)
	}

	// Step 2: get the local provider_id
	var providerId int32
	err = tx.QueryRowContext(ctx, `SELECT provider_id FROM provider WHERE provider_name = 'local' AND config_name = 'local'`).Scan(&providerId)
	if err != nil {
		return &taskqueuepb.Ack{Success: false}, fmt.Errorf("failed to get local provider: %w", err)
	}

	// Step 3: if no flavor, create one and attach to worker
	if !currentFlavorId.Valid {
		var newFlavorId int32
		err = tx.QueryRowContext(ctx, `
			INSERT INTO flavor (provider_id, flavor_name, cpu, mem, disk, gpu_count, has_gpu)
			VALUES ($1, (SELECT worker_name FROM worker WHERE worker_id=$2), $3, $4, $5, COALESCE($6::int, 0), COALESCE($6::int, 0) > 0)
			RETURNING flavor_id
		`, providerId, req.WorkerId, req.Cpu, req.Mem, req.Disk, nullInt32(req.GpuCount)).Scan(&newFlavorId)
		if err != nil {
			return &taskqueuepb.Ack{Success: false}, fmt.Errorf("failed to create flavor: %w", err)
		}

		// Fetch region_id for 'local' region of local provider
		var localRegionId int32
		err = tx.QueryRowContext(ctx, `
			SELECT region_id FROM region WHERE region_name = 'local' AND provider_id = $1
		`, providerId).Scan(&localRegionId)
		if err != nil {
			log.Printf("failed to get local region_id: %v", err)
			return &taskqueuepb.Ack{Success: false}, fmt.Errorf("failed to get local region_id: %w", err)
		}

		// Now insert flavor_region with known region_id
		_, err = tx.ExecContext(ctx, `
			INSERT INTO flavor_region (flavor_id, region_id, cost)
			VALUES ($1, $2, 0.0)
			ON CONFLICT DO NOTHING
		`, newFlavorId, localRegionId)
		if err != nil {
			return &taskqueuepb.Ack{Success: false}, fmt.Errorf("failed to create flavor region: %w", err)
		}

		// Now add the new region to the worker
		if !currentRegionId.Valid {
			_, err = tx.ExecContext(ctx, `
			UPDATE worker SET region_id=$1,recyclable_scope='G' WHERE worker_id=$2
		`, localRegionId, req.WorkerId)
			if err != nil {
				return &taskqueuepb.Ack{Success: false}, fmt.Errorf("failed to associate worker with flavor region: %w", err)
			}
		} else {
			log.Printf("No changing region since region is already set to %d", currentRegionId.Int64)
		}

		_, err = tx.ExecContext(ctx, `
			UPDATE worker SET flavor_id = $1 WHERE worker_id = $2
		`, newFlavorId, req.WorkerId)
		if err != nil {
			return &taskqueuepb.Ack{Success: false}, fmt.Errorf("failed to update worker flavor: %w", err)
		}

		log.Printf("✅ Assigned new local flavor %d to worker %s", newFlavorId, req.WorkerId)
	} else {
		// Step 4: a local flavor is the host itself, it follows what the
		// host reports. A worker on a provider flavor keeps the catalog's.
		res, err := tx.ExecContext(ctx, `
			UPDATE flavor SET cpu = $1, mem = $2, disk = $3,
			       gpu_count = COALESCE($4::int, gpu_count), has_gpu = COALESCE($4::int, gpu_count) > 0
			WHERE flavor_id = $5 AND provider_id = $6
			  AND (cpu, mem, disk, gpu_count) IS DISTINCT FROM ($1, $2, $3, COALESCE($4::int, gpu_count))
		`, req.Cpu, req.Mem, req.Disk, nullInt32(req.GpuCount), currentFlavorId.Int64, providerId)
		if err != nil {
			return &taskqueuepb.Ack{Success: false}, fmt.Errorf("failed to update local flavor: %w", err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			log.Printf("🔄 Updated local flavor %d for worker %s", currentFlavorId.Int64, req.WorkerId)
		}
	}

	if err := tx.Commit(); err != nil {
		return &taskqueuepb.Ack{Success: false}, fmt.Errorf("failed to commit transaction: %w", err)
	}

	return &taskqueuepb.Ack{Success: true}, nil
}

func (s *taskQueueServer) ListProviders(ctx context.Context, _ *emptypb.Empty) (*pb.ProviderList, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT provider_id, provider_name, config_name
		FROM provider
		ORDER BY provider_id
	`)
	if err != nil {
		log.Printf("⚠️ Failed to list providers: %v", err)
		return nil, status.Errorf(codes.Internal, "failed to list providers: %v", err)
	}
	defer rows.Close()

	var providers []*pb.Provider

	for rows.Next() {
		var p pb.Provider
		if err := rows.Scan(&p.ProviderId, &p.ProviderName, &p.ConfigName); err != nil {
			log.Printf("⚠️ Failed to scan provider: %v", err)
			return nil, status.Errorf(codes.Internal, "failed to scan provider row: %v", err)
		}
		providers = append(providers, &p)
	}

	if err := rows.Err(); err != nil {
		log.Printf("⚠️ Row iteration error: %v", err)
		return nil, status.Errorf(codes.Internal, "row iteration error: %v", err)
	}

	return &pb.ProviderList{Providers: providers}, nil
}

func (s *taskQueueServer) ListRegions(ctx context.Context, _ *emptypb.Empty) (*pb.RegionList, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT region_id, provider_id, region_name, is_default
		FROM region
		ORDER BY region_id
	`)
	if err != nil {
		log.Printf("⚠️ Failed to list regions: %v", err)
		return nil, status.Errorf(codes.Internal, "failed to list regions: %v", err)
	}
	defer rows.Close()

	var regions []*pb.Region

	for rows.Next() {
		var r pb.Region
		if err := rows.Scan(&r.RegionId, &r.ProviderId, &r.RegionName, &r.IsDefault); err != nil {
			log.Printf("⚠️ Failed to scan region: %v", err)
			return nil, status.Errorf(codes.Internal, "failed to scan region row: %v", err)
		}
		regions = append(regions, &r)
	}

	if err := rows.Err(); err != nil {
		log.Printf("⚠️ Row iteration error: %v", err)
		return nil, status.Errorf(codes.Internal, "row iteration error: %v", err)
	}

	return &pb.RegionList{Regions: regions}, nil
}

func nullInt32(v *int32) interface{} {
	if v == nil {
		return nil
	}
	return *v
}

func nullString(v *string) interface{} {
	if v == nil {
		return nil
	}
	return *v
}

func nullBool(v *bool) interface{} {
	if v == nil {
		return false
	}
	return *v
}

func (s *taskQueueServer) CreateFlavor(ctx context.Context, req *pb.FlavorCreateRequest) (*pb.FlavorId, error) {
	// --- 1️⃣ Check admin privilege ---
	user := GetUserFromContext(ctx)
	if user == nil || !user.IsAdmin {
		return nil, status.Error(codes.PermissionDenied, "admin privileges required")
	}

	// --- 2️⃣ Basic validation ---
	if req.ProviderName == "" || req.ConfigName == "" || req.FlavorName == "" {
		return nil, status.Error(codes.InvalidArgument, "provider_name, config_name, and flavor_name are required")
	}
	if len(req.RegionNames) == 0 {
		return nil, status.Error(codes.InvalidArgument, "at least one region is required")
	}
	if len(req.Costs) > 0 && len(req.Costs) != len(req.RegionNames) {
		return nil, status.Error(codes.InvalidArgument, "costs length must match region_names length")
	}
	if len(req.Evictions) > 0 && len(req.Evictions) != len(req.RegionNames) {
		return nil, status.Error(codes.InvalidArgument, "evictions length must match region_names length")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to start transaction: %v", err)
	}
	defer tx.Rollback()

	// --- 3️⃣ Resolve provider_id ---
	var providerID int32
	err = tx.QueryRowContext(ctx, `
		SELECT provider_id FROM provider
		WHERE provider_name=$1 AND config_name=$2
	`, req.ProviderName, req.ConfigName).Scan(&providerID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Errorf(codes.NotFound, "provider %s/%s not found", req.ProviderName, req.ConfigName)
		}
		return nil, status.Errorf(codes.Internal, "failed to resolve provider: %v", err)
	}

	// --- 4️⃣ Insert flavor ---
	var flavorID int32
	err = tx.QueryRowContext(ctx, `
		INSERT INTO flavor (provider_id, flavor_name, cpu, mem, disk, bandwidth, gpu, gpumem, has_gpu, has_quick_disks)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		RETURNING flavor_id
	`,
		providerID,
		req.FlavorName,
		req.Cpu,
		req.Memory,
		req.Disk,
		nullInt32(req.Bandwidth),
		nullString(req.Gpu),
		nullInt32(req.Gpumem),
		nullBool(req.HasGpu),
		nullBool(req.HasQuickDisks),
	).Scan(&flavorID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to insert flavor: %v", err)
	}

	// --- 5️⃣ Link flavor to regions & create metrics ---
	for i, regionName := range req.RegionNames {
		var regionID int32
		err = tx.QueryRowContext(ctx, `
			SELECT region_id FROM region
			WHERE provider_id=$1 AND region_name=$2
		`, providerID, regionName).Scan(&regionID)
		if err != nil {
			return nil, status.Errorf(codes.NotFound, "region %s not found for provider", regionName)
		}

		var cost, eviction float64
		if len(req.Costs) > i {
			cost = float64(req.Costs[i])
		}
		if len(req.Evictions) > i {
			eviction = float64(req.Evictions[i])
		}

		_, err = tx.ExecContext(ctx, `
			INSERT INTO flavor_region (flavor_id, region_id, eviction, cost)
			VALUES ($1,$2,$3,$4)
		`, flavorID, regionID, eviction, cost)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to insert flavor_region for %s: %v", regionName, err)
		}
	}

	// --- 6️⃣ Commit transaction ---
	if err := tx.Commit(); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to commit: %v", err)
	}

	log.Printf("✅ Created new flavor '%s' for provider %s/%s with %d region(s)",
		req.FlavorName, req.ProviderName, req.ConfigName, len(req.RegionNames))

	return &pb.FlavorId{FlavorId: flavorID}, nil
}

// SetFlavorAvailability flips `flavor_region.available` for an
// operator-specified flavor in a provider/region (or all regions of
// that provider). Existing workers are untouched. Admin-gated. See
// docs/install.md for usage.
func (s *taskQueueServer) SetFlavorAvailability(ctx context.Context, req *pb.FlavorAvailability) (*pb.FlavorAvailabilityReply, error) {
	if !IsAdmin(ctx) {
		return nil, status.Error(codes.PermissionDenied, "admin privileges required")
	}
	if req.FlavorName == "" {
		return nil, status.Error(codes.InvalidArgument, "flavor_name is required")
	}
	if req.Provider == "" {
		return nil, status.Error(codes.InvalidArgument, "provider is required (form: <providerName>.<configName>, e.g. azure.primary)")
	}
	parts := strings.SplitN(req.Provider, ".", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, status.Errorf(codes.InvalidArgument, "provider must be of the form <providerName>.<configName> (got %q)", req.Provider)
	}
	providerName, configName := parts[0], parts[1]

	// Single update; Postgres rowcount tells us how many region bindings
	// flipped, which the operator can use to verify scope.
	var res sql.Result
	var err error
	if req.Region != nil && *req.Region != "" {
		res, err = s.db.ExecContext(ctx, `
			UPDATE flavor_region SET available = $1
			WHERE flavor_id IN (
				SELECT f.flavor_id FROM flavor f
				JOIN provider p ON f.provider_id = p.provider_id
				WHERE f.flavor_name = $2 AND p.provider_name = $3 AND p.config_name = $4
			)
			AND region_id IN (
				SELECT r.region_id FROM region r
				JOIN provider p ON r.provider_id = p.provider_id
				WHERE r.region_name = $5 AND p.provider_name = $3 AND p.config_name = $4
			)
		`, req.Available, req.FlavorName, providerName, configName, *req.Region)
	} else {
		res, err = s.db.ExecContext(ctx, `
			UPDATE flavor_region SET available = $1
			WHERE flavor_id IN (
				SELECT f.flavor_id FROM flavor f
				JOIN provider p ON f.provider_id = p.provider_id
				WHERE f.flavor_name = $2 AND p.provider_name = $3 AND p.config_name = $4
			)
		`, req.Available, req.FlavorName, providerName, configName)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "update flavor_region.available: %v", err)
	}
	n, _ := res.RowsAffected()
	scope := "all regions"
	if req.Region != nil && *req.Region != "" {
		scope = "region " + *req.Region
	}
	verb := "enabled"
	if !req.Available {
		verb = "disabled"
	}
	log.Printf("🔧 Flavor '%s' %s in %s (%s): %d row(s)", req.FlavorName, verb, req.Provider, scope, n)
	return &pb.FlavorAvailabilityReply{AffectedRows: int32(n)}, nil
}

func applyMigrations(db *sql.DB) error {
	driver, err := postgres.WithInstance(db, &postgres.Config{})
	if err != nil {
		return err
	}

	var m *migrate.Migrate
	var migrate_err error
	sourceDriver, err := iofs.New(embeddedMigrations, "migrations")
	if err != nil {
		return fmt.Errorf("failed to create embedded migration source: %w", err)
	}
	m, migrate_err = migrate.NewWithInstance("iofs", sourceDriver, "postgres", driver)

	if migrate_err != nil {
		return migrate_err
	}

	err = m.Up() // Apply all migrations
	if err != nil && err != migrate.ErrNoChange {
		return err
	}

	log.Println("✅ Database migrated successfully!")
	return nil
}

func LoadEmbeddedCertificates() (tls.Certificate, string, error) {

	var serverCert tls.Certificate
	// Read server certificate & key from embedded files
	serverCertPEM, err := embeddedCertificates.ReadFile("certificates/server.pem")
	if err != nil {
		return serverCert, "", fmt.Errorf("failed to read embedded server.pem: %w", err)
	}

	serverKeyPEM, err := embeddedCertificates.ReadFile("certificates/server.key")
	if err != nil {
		return serverCert, string(serverCertPEM), fmt.Errorf("failed to read embedded server.key: %w", err)
	}

	// Load the certificate
	serverCert, err = tls.X509KeyPair(serverCertPEM, serverKeyPEM)

	return serverCert, string(serverCertPEM), err
}

func Serve(cfg config.Config, ctx context.Context, cancel context.CancelFunc) error {
	// ✅ 1. Validate configuration
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}

	// ✅ 2. Connect to the database
	db, err := sql.Open("pgx", cfg.Scitq.DBURL)
	if err != nil {
		return fmt.Errorf("failed to initialize database: %w", err)
	}
	defer db.Close()

	// Apply any database migrations needed at startup
	if err := applyMigrations(db); err != nil {
		return fmt.Errorf("migration error: %v", err)
	}

	// Bootstrap Python DSL asynchronously (can take 30+ seconds on fresh install)
	pythonReady := make(chan struct{})
	go func() {
		log.Printf("🔧 Bootstrapping Python DSL environment at %s...", cfg.Scitq.ScriptVenv)
		if err := python.Bootstrap(cfg.Scitq.ScriptVenv); err != nil {
			log.Printf("❌ Python bootstrap failed: %v", err)
		} else {
			log.Printf("✅ Python DSL environment ready")
		}
		close(pythonReady)
	}()

	// Create the main server instance
	s := newTaskQueueServer(cfg, db, cfg.Scitq.LogRoot, ctx, cancel)
	s.pythonReady = pythonReady

	// Configure database connection pool settings for concurrency
	db.SetMaxOpenConns(cfg.Scitq.MaxDBConcurrency * 2)
	db.SetMaxIdleConns(cfg.Scitq.MaxDBConcurrency)
	db.SetConnMaxLifetime(30 * time.Minute)
	db.SetConnMaxIdleTime(10 * time.Minute) // prevents very old idle conns

	// 🕵️‍♂️ Periodically log database connection stats every 10 seconds
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			stats := db.Stats()
			log.Printf("🔎 DB connections - Open: %d, InUse: %d, Idle: %d, WaitCount: %d, WaitDuration: %s",
				stats.OpenConnections,
				stats.InUse,
				stats.Idle,
				stats.WaitCount,
				stats.WaitDuration,
			)
		}
	}()

	log.Println("✅ Server started successfully!")
	checkAdminUser(db, &cfg) // Ensure there is at least one admin user

	var creds credentials.TransportCredentials

	// Load TLS certificates - embedded or from configured files
	if cfg.Scitq.CertificateKey == "" || cfg.Scitq.CertificatePem == "" {
		log.Printf("🔐 Using embedded TLS certificates")
		serverCert, certPEMString, err := LoadEmbeddedCertificates()
		if err != nil {
			return fmt.Errorf("failed to load embedded TLS credentials: %v", err)
		}
		creds = credentials.NewServerTLSFromCert(&serverCert)
		s.sslCertificatePEM = certPEMString
	} else {
		certPEMData, err := os.ReadFile(cfg.Scitq.CertificatePem)
		if err != nil {
			log.Fatalf("failed to read certificate file: %v", err)
		}
		s.sslCertificatePEM = string(certPEMData)
		creds, err = credentials.NewServerTLSFromFile(cfg.Scitq.CertificatePem, cfg.Scitq.CertificateKey)
		if err != nil {
			return fmt.Errorf("failed to load TLS credentials: %v", err)
		}
	}

	// 🔐 6. TLS + static files via HttpServer
	// We always build the static handler; the certificate is only used if HTTPS is enabled.
	serverCert, _, staticHandler, err := HttpServer(cfg)
	if err != nil {
		return fmt.Errorf("TLS/static server error: %v", err)
	}

	// Create gRPC server with TLS and authentication interceptor
	grpcServer := grpc.NewServer(
		grpc.Creds(creds),
		grpc.UnaryInterceptor(authUnaryInterceptor(cfg.Scitq.WorkerToken, cfg.Scitq.JwtSecret, db)),
		grpc.StreamInterceptor(authStreamInterceptor(cfg.Scitq.WorkerToken, cfg.Scitq.JwtSecret, db)),
		grpc.MaxConcurrentStreams(uint32(cfg.Scitq.MaxDBConcurrency)),
		grpc.MaxRecvMsgSize(50<<20), // 50 MiB
		grpc.MaxSendMsgSize(50<<20), // 50 MiB
	)

	// 🚦 8. Start gRPC + job manager
	// Phase III: install the SIGUSR1 graceful-drain handler before the
	// gRPC server starts taking traffic, so the very first signal a
	// running server can ever receive is handled correctly.
	s.installGracefulGate()
	go func() {
		defer s.Shutdown()

		s.qm = *recruitment.NewQuotaManager(&cfg)
		if err := s.qm.ReconcileFromDB(s.db); err != nil {
			log.Printf("⚠️ QuotaManager reconcile from DB failed: %v (starting with empty usage)", err)
		}
		recruitment.StartRecruiterLoop(s.ctx, s.db, &s.qm, s, cfg.Scitq.RecruitmentInterval, cfg.Scitq.SwapProportion)

		if err := s.checkProviders(); err != nil {
			log.Fatalf("failed to check providers: %v", err)
		}

		// Phase 1: move any legacy DB-embedded module content out to
		// disk. The `module` table now stores metadata only; the
		// canonical bytes live at
		// `{ModulesRoot}/<path>/<version>.yaml`. One-shot and idempotent.
		s.migrateModuleContentToDisk(s.ctx)

		// Phase 2: legacy private modules from pre-library releases
		// (`{script_root}/modules/*.yaml`) are migrated into the library
		// on first-boot and written to the canonical ModulesRoot tree.
		// Idempotent.
		s.importLegacyOnDiskModules()

		// Phase 3: recover any metadata rows missing for files already
		// on disk (DB-loss recovery path — regenerates the index from
		// the filesystem, which is authoritative).
		s.reindexModulesDirectory(s.ctx)

		// Phase 4: auto-upgrade bundled modules from the scitq2_modules
		// package so a fresh install has bundled content available without
		// requiring an explicit `scitq module upgrade --apply`. Runs in a
		// goroutine because it needs the Python venv to be ready; quiet on
		// no-op restarts. Opt-out via scitq.autoupgrade_modules: false;
		// selective opt-out via scitq.autoupgrade_exclude.
		go func() {
			if s.pythonReady != nil {
				<-s.pythonReady
			}
			s.autoUpgradeBundledModules(s.ctx)
		}()

		s.startJobQueue()
		s.startFlavorStatsJobs()
		s.startOrphanCleanup()
		s.startStuckDeleteCleanup()
		s.startOrphanVolumeCleanup()
		pb.RegisterTaskQueueServer(grpcServer, s)

		lis, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.Scitq.Port))
		if err != nil {
			log.Fatalf("failed to listen: %v", err)
		}

		// Stop gRPC cleanly when the server context is canceled.
		go func() {
			<-s.ctx.Done()
			log.Println("🛑 context canceled: stopping gRPC server...")
			// Allow in-flight RPCs to finish.
			grpcServer.GracefulStop()
			// Close the listener to unblock Serve immediately.
			_ = lis.Close()
		}()

		s.triggerAssign()
		log.Printf("🚀 gRPC server listening on port %d...", cfg.Scitq.Port)

		if err := grpcServer.Serve(lis); err != nil {
			log.Fatalf("failed to serve: %v", err)
		}
	}()

	// 🌐 9. gRPC-Web wrapper (optional)
	var grpcWebServer *grpcweb.WrappedGrpcServer
	if !cfg.Scitq.DisableGRPCWeb {
		grpcWebServer = grpcweb.WrapServer(grpcServer, grpcweb.WithOriginFunc(func(origin string) bool {
			log.Printf("🌐 CORS check: origin = %s", origin)
			return origin == fmt.Sprintf("https://%s:5173", cfg.Scitq.ServerFQDN)
		}))
	} else {
		log.Printf("🌙 gRPC-Web disabled by config (scitq.disable_grpc_web=true)")
	}

	// 📦 10. HTTP/REST mux
	mux := http.NewServeMux()
	mux.HandleFunc("/login", NewLogin(s))
	mux.Handle("/fetchCookie", fetchCookie())
	mux.HandleFunc("/logout", LogoutHandler)
	mux.HandleFunc("/ws", s.requireSession(ws.Handler))
	mux.Handle("/mcp", newMCPHandler(s))
	mux.HandleFunc("/api/task/edit-retry", s.httpEditAndRetryTask)

	// Prometheus scrape endpoint. Kept on the same HTTP server as
	// everything else — one port to configure. Rely on network policy
	// (or a reverse proxy) upstream if /metrics needs auth-gating; the
	// endpoint carries no secrets, just aggregate state.
	mux.Handle("/metrics", metrics.Handler())

	// 🧲 Static files and binary client
	mux.Handle("/scitq-client", staticHandler)
	mux.Handle("/scitq-client.sha256", staticHandler)
	mux.Handle("/scitq-cli", staticHandler)
	mux.Handle("/scitq-cli.sha256", staticHandler)
	mux.Handle("/", staticHandler)

	// 🔄 11. Final handler with gRPC-Web + fallback
	finalHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("📩 %s %s from %s", r.Method, r.URL.Path, r.RemoteAddr)
		if grpcWebServer != nil && (grpcWebServer.IsGrpcWebRequest(r) || grpcWebServer.IsAcceptableGrpcCorsRequest(r)) {
			grpcWebServer.ServeHTTP(w, r)
		} else {
			mux.ServeHTTP(w, r)
		}
	})

	// 🔄 CORS middleware wrapper
	corsMiddleware := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Access-Control-Allow-Origin", fmt.Sprintf("https://%s:5173", cfg.Scitq.ServerFQDN))
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, x-grpc-web, x-user-agent, grpc-timeout")

			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusOK)
				return
			}
			next.ServeHTTP(w, r)
		})
	}

	// 🌍 13. Unified HTTPS server (optional)
	httpsPort := cfg.Scitq.HTTPSPort
	if httpsPort == 0 {
		httpsPort = 443
	}

	if !cfg.Scitq.DisableHTTPS {
		httpsServer := &http.Server{
			Addr:      fmt.Sprintf(":%d", httpsPort),
			Handler:   corsMiddleware(finalHandler),
			TLSConfig: &tls.Config{Certificates: []tls.Certificate{serverCert}},
		}

		log.Printf("🌍 Unified HTTPS server listening on :%d", httpsPort)
		if err := httpsServer.ListenAndServeTLS("", ""); err != nil {
			log.Fatalf("HTTPS server failed: %v", err)
		}
	} else {
		log.Printf("🌙 HTTPS disabled — starting plain HTTP for MCP and API endpoints")
		// HTTP port: explicit override via cfg.Scitq.HTTPPort if set,
		// else derive from Port+1 (production deployments rely on this).
		// The override exists so integration tests can reserve two
		// independent free ports — the +1 derivation otherwise races
		// with parallel tests choosing consecutive port numbers and
		// occasionally produces "bind: address already in use".
		httpPort := cfg.Scitq.HTTPPort
		if httpPort == 0 {
			httpPort = cfg.Scitq.Port + 1
		}
		// Bind the listener synchronously. Otherwise the previous
		// ListenAndServe-in-a-goroutine pattern races: integration tests
		// probe gRPC readiness and may issue HTTP requests before the
		// goroutine has bound the port, getting ECONNREFUSED on a
		// loaded CI runner (TestClientSha256Endpoint flake).
		//
		// The integration harness picks the port with a "listen on :0 →
		// close → tell the server to reuse that number" dance. Between
		// close and the server's Listen below, a parallel test can grab
		// the same port. Retry briefly on EADDRINUSE so one collision
		// doesn't log.Fatalf and tank the whole test binary.
		var listener net.Listener
		var err error
		for attempt := 1; ; attempt++ {
			listener, err = net.Listen("tcp", fmt.Sprintf(":%d", httpPort))
			if err == nil {
				break
			}
			if attempt >= 5 || !strings.Contains(err.Error(), "address already in use") {
				return fmt.Errorf("HTTP listen on :%d: %w", httpPort, err)
			}
			time.Sleep(200 * time.Millisecond)
		}
		httpServer := &http.Server{
			Handler: corsMiddleware(finalHandler),
		}
		log.Printf("🌐 HTTP server listening on :%d (MCP at /mcp)", httpPort)
		go func() {
			if err := httpServer.Serve(listener); err != nil && err != http.ErrServerClosed {
				log.Printf("⚠️ HTTP server error: %v", err)
			}
		}()
		<-ctx.Done()
		httpServer.Close()
		log.Println("🛑 Serve() context cancelled, shutting down")
		return ctx.Err()
	}

	return nil
}

// getJobByID retrieves job details from the database.
func (s *taskQueueServer) getJobByID(jobID int32) (Job, bool) {
	var j Job
	var action string
	err := s.db.QueryRow(`
        SELECT j.job_id, j.worker_id, p.provider_id, r.region_name, w.worker_name, j.action, j.retry
        FROM job j 
		LEFT JOIN region r ON r.region_id=j.region_id
		LEFT JOIN provider p ON p.provider_id=r.provider_id
		LEFT JOIN worker w ON w.worker_id=j.worker_id
        WHERE job_id = $1
    `, jobID).Scan(&j.JobID, &j.WorkerID, &j.ProviderID, &j.Region, &j.WorkerName, &action, &j.Retry)
	if len(action) > 0 {
		j.Action = rune(action[0])
	}
	if err != nil {
		if err != sql.ErrNoRows {
			log.Printf("⚠️ getJobByID failed for %d: %v", jobID, err)
		}
		return Job{}, false
	}
	return j, true
}
