package integration_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	cli "github.com/scitq/scitq/cli"
	pb "github.com/scitq/scitq/gen/taskqueuepb"
	lib "github.com/scitq/scitq/lib"
	"github.com/stretchr/testify/require"
)

// TestReuseRedirect_CompileAfterReuseHit replays the order of alpha2 workflow
// 5973: a sample's reuse hit fires before the compile exists, the compile is
// submitted while a new sample still has to run, and that new sample is the
// last prerequisite to finish (UpdateTaskStatus promotes the compile). The
// compile must read the reused sample from the earlier run's folder and the
// new sample from this run's. The new sample, S10, has a name that extends
// the reused S1, so a prefix match on "…/S1" would wrongly capture it.
//
// Then a retry of the reuse hit must write to this run's folder, and the
// compile's inputs must follow it there.
func TestReuseRedirect_CompileAfterReuseHit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	serverAddr, workerToken, adminUser, adminPassword, cleanup := startServerForTest(t, nil)
	defer cleanup()

	var c cli.CLI
	c.Attr.Server = serverAddr
	out, err := runCLICommand(c, []string{"login", "--user", adminUser, "--password", adminPassword})
	require.NoError(t, err)
	qclient, err := lib.CreateClient(serverAddr, extractToken(out))
	require.NoError(t, err)
	defer qclient.Close()
	qc := qclient.Client

	db, err := sql.Open("postgres", dbURLForAddr(t, serverAddr))
	require.NoError(t, err)
	defer db.Close()

	cleanupClient, _ := startClientForTest(t, serverAddr, "reuse-redirect-worker", workerToken, 1)
	defer cleanupClient()

	// The earlier run's output of S1, present on disk so that a failing
	// dependent does not take it for a stale reuse.
	base := t.TempDir()
	oldDir := base + "/old/"
	runDir := base + "/run/"
	require.NoError(t, os.MkdirAll(filepath.Join(oldDir, "S1"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(oldDir, "S1", "a.tsv"), []byte("x\n"), 0o644))

	key := computeReuseKey("echo S1", "", "bare", nil, []string{"file:///raw/S1.fq"})
	_, err = db.Exec(`INSERT INTO task_reuse (reuse_key, output_path, task_id) VALUES ($1, $2, 0)`, key, oldDir+"S1/")
	require.NoError(t, err)

	s1, err := qc.SubmitTask(ctx, &pb.TaskRequest{
		Command: "echo S1", Container: "bare", Status: "P",
		Output: strPtr(runDir + "S1/"), ReuseKey: strPtr(key), ConsumeReuse: boolPtr(true),
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return getTask(t, ctx, qc, s1.TaskId).Status == "S"
	}, 15*time.Second, 200*time.Millisecond, "S1 should be a reuse hit")
	require.Equal(t, oldDir+"S1/", getTask(t, ctx, qc, s1.TaskId).GetOutput())

	// S10 waits (no prerequisite) until released below, so the compile is
	// submitted while one of its prerequisites is not done.
	s10, err := qc.SubmitTask(ctx, &pb.TaskRequest{
		Command: "true", Container: "bare", Status: "W", Output: strPtr(runDir + "S10/"),
	})
	require.NoError(t, err)

	compile, err := qc.SubmitTask(ctx, &pb.TaskRequest{
		Command: "false", Container: "bare",
		Input:      []string{runDir + "S1/a.tsv", runDir + "S10/b.tsv"},
		Output:     strPtr(runDir + "compile/"),
		Dependency: []int32{s1.TaskId, s10.TaskId},
	})
	require.NoError(t, err)
	require.Equal(t, "W", getTask(t, ctx, qc, compile.TaskId).Status)

	_, err = qc.ForceRunTask(ctx, &pb.ForceRunTaskRequest{TaskId: s10.TaskId})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return getTask(t, ctx, qc, compile.TaskId).Status != "W"
	}, 30*time.Second, 200*time.Millisecond, "compile should be promoted once S10 succeeds")
	require.Equal(t, []string{oldDir + "S1/a.tsv", runDir + "S10/b.tsv"},
		getTask(t, ctx, qc, compile.TaskId).Input,
		"reused S1 read from the earlier run, new S10 from this run")

	// The compile fails (command false, no retry): a retry of S1 writes to
	// this run's folder, and the compile's inputs follow.
	require.Eventually(t, func() bool {
		return getTask(t, ctx, qc, compile.TaskId).Status == "F"
	}, 30*time.Second, 200*time.Millisecond)
	retried, err := qc.RetryTask(ctx, &pb.RetryTaskRequest{TaskId: s1.TaskId})
	require.NoError(t, err)
	require.Equal(t, runDir+"S1/", getTask(t, ctx, qc, retried.TaskId).GetOutput(),
		"a retried reuse hit writes to its own run's folder")
	require.Equal(t, []string{runDir + "S1/a.tsv", runDir + "S10/b.tsv"},
		getTask(t, ctx, qc, compile.TaskId).Input)
}

// TestReusePerStorage: one result cached on two storages keeps both entries,
// and each run reuses the copy on its own workspace storage. A later success
// on one storage no longer evicts the entry of the other.
func TestReusePerStorage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	serverAddr, workerToken, adminUser, adminPassword, cleanup := startServerForTest(t, nil)
	defer cleanup()

	var c cli.CLI
	c.Attr.Server = serverAddr
	out, err := runCLICommand(c, []string{"login", "--user", adminUser, "--password", adminPassword})
	require.NoError(t, err)
	qclient, err := lib.CreateClient(serverAddr, extractToken(out))
	require.NoError(t, err)
	defer qclient.Close()
	qc := qclient.Client

	db, err := sql.Open("postgres", dbURLForAddr(t, serverAddr))
	require.NoError(t, err)
	defer db.Close()

	cleanupClient, _ := startClientForTest(t, serverAddr, "reuse-storage-worker", workerToken, 1)
	defer cleanupClient()

	key := computeReuseKey("echo fastp", "", "bare", nil, []string{"file:///raw/S1.fq"})
	const azureCopy = "azswed://rnd/workspace/old/fastp.S1/"
	_, err = db.Exec(`INSERT INTO task_reuse (reuse_key, output_path, task_id) VALUES ($1, $2, 0)`, key, azureCopy)
	require.NoError(t, err)

	// A run on local storage computes the result and caches it there.
	localCopy := t.TempDir() + "/fastp.S1/"
	producer, err := qc.SubmitTask(ctx, &pb.TaskRequest{
		Command: "echo fastp", Container: "bare", Status: "P",
		Output: strPtr(localCopy), ReuseKey: strPtr(key),
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return getTask(t, ctx, qc, producer.TaskId).Status == "S"
	}, 30*time.Second, 500*time.Millisecond)
	var n int
	require.Eventually(t, func() bool {
		require.NoError(t, db.QueryRow(`SELECT count(*) FROM task_reuse WHERE reuse_key = $1`, key).Scan(&n))
		return n == 2
	}, 10*time.Second, 200*time.Millisecond, "both storages keep their entry")

	consume := func(output string) string {
		task, err := qc.SubmitTask(ctx, &pb.TaskRequest{
			Command: "echo fastp", Container: "bare", Status: "P",
			Output: strPtr(output), ReuseKey: strPtr(key), ConsumeReuse: boolPtr(true),
		})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			return getTask(t, ctx, qc, task.TaskId).Status == "S"
		}, 15*time.Second, 200*time.Millisecond)
		return getTask(t, ctx, qc, task.TaskId).GetOutput()
	}
	require.Equal(t, azureCopy, consume("azswed://rnd/workspace/new/fastp.S1/"))
	require.Equal(t, localCopy, consume(t.TempDir()+"/fastp.S1/"))
}
