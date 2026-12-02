package integration_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	pb "github.com/scitq/scitq/gen/taskqueuepb"
	srv "github.com/scitq/scitq/server"
	"github.com/scitq/scitq/server/config"
	"github.com/stretchr/testify/require"
)

// TestJobLogAndLogPruning: a worker creation job logs its attempt and its
// outcome; PruneLogs deletes worker events and finished jobs older than the
// retention and keeps recent ones and running jobs.
func TestJobLogAndLogPruning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	override := &config.Config{}
	override.Providers.Fake = map[string]*config.FakeProviderConfig{
		"joblog": {DefaultRegion: "r1", Regions: []string{"r1"},
			Quotas: map[string]config.Quota{"r1": {MaxCPU: 32}}, AutoLaunch: false},
	}
	serverAddr, _, adminUser, adminPassword, cleanup := startServerForTest(t, override)
	defer cleanup()
	qc := openAdminGRPC(t, serverAddr, adminUser, adminPassword)
	defer qc.Close()
	db, err := sql.Open("postgres", dbURLForAddr(t, serverAddr))
	require.NoError(t, err)
	defer db.Close()

	wid := seedWorker(t, ctx, qc, db, "joblog", "joblog-flavor")

	var jobID int32
	var jobLog string
	require.NoError(t, db.QueryRow(`SELECT job_id, log FROM job WHERE worker_id=$1 AND action='C'`, wid).Scan(&jobID, &jobLog))
	lines := strings.Split(jobLog, "\n")
	require.Len(t, lines, 2, jobLog)
	require.Contains(t, lines[0], "attempt started: create")
	require.Contains(t, lines[1], "succeeded")

	// The UpdateJob RPC appends to the same log.
	note := "operator note"
	_, err = qc.Client.UpdateJob(ctx, &pb.JobUpdate{JobId: jobID, AppendLog: &note})
	require.NoError(t, err)
	require.NoError(t, db.QueryRow(`SELECT log FROM job WHERE job_id=$1`, jobID).Scan(&jobLog))
	require.True(t, strings.HasSuffix(jobLog, " operator note"), jobLog)

	// Age everything, then add a recent event and an old running job.
	_, err = db.Exec(`UPDATE job SET modified_at = NOW() - interval '40 days'`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO worker_event (worker_id, level, event_class, message, created_at)
		VALUES ($1, 'I', 'lifecycle', 'old', NOW() - interval '40 days'),
		       ($1, 'I', 'lifecycle', 'recent', NOW())`, wid)
	require.NoError(t, err)
	var runningJob int32
	require.NoError(t, db.QueryRow(`INSERT INTO job (worker_id, action, status, modified_at)
		VALUES ($1, 'D', 'R', NOW() - interval '40 days') RETURNING job_id`, wid).Scan(&runningJob))

	_, _, err = srv.PruneLogs(db, 0)
	require.NoError(t, err)
	var n int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM job WHERE job_id = $1`, jobID).Scan(&n))
	require.Equal(t, 1, n, "0 keeps everything")

	_, _, err = srv.PruneLogs(db, 30)
	require.NoError(t, err)
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM job WHERE job_id = $1`, jobID).Scan(&n))
	require.Equal(t, 0, n, "an old finished job goes")
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM job WHERE job_id = $1`, runningJob).Scan(&n))
	require.Equal(t, 1, n, "a running job stays")
	var msgs []string
	rows, err := db.Query(`SELECT message FROM worker_event WHERE worker_id = $1 AND created_at < NOW() - interval '30 days'`, wid)
	require.NoError(t, err)
	for rows.Next() {
		var m string
		require.NoError(t, rows.Scan(&m))
		msgs = append(msgs, m)
	}
	require.Empty(t, msgs, "old events go")
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM worker_event WHERE worker_id = $1 AND message = 'recent'`, wid).Scan(&n))
	require.Equal(t, 1, n)
}
