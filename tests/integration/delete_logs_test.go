package integration_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	cli "github.com/scitq/scitq/cli"
	pb "github.com/scitq/scitq/gen/taskqueuepb"
	lib "github.com/scitq/scitq/lib"
	"github.com/stretchr/testify/require"
)

// TestDeleteRemovesTaskLogs: deleting a task, a step or a workflow removes
// the stdout/stderr files of every task deleted with it, and only those.
func TestDeleteRemovesTaskLogs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	serverAddr, _, adminUser, adminPassword, cleanup := startServerForTest(t, nil)
	defer cleanup()

	// startServerForTest keeps its log root in its own t.TempDir(), a
	// sibling of ours.
	roots, err := filepath.Glob(filepath.Join(filepath.Dir(t.TempDir()), "*", "logs"))
	require.NoError(t, err)
	require.Len(t, roots, 1)
	logRoot := roots[0]

	var c cli.CLI
	c.Attr.Server = serverAddr
	out, err := runCLICommand(c, []string{"login", "--user", adminUser, "--password", adminPassword})
	require.NoError(t, err)
	qclient, err := lib.CreateClient(serverAddr, extractToken(out))
	require.NoError(t, err)
	defer qclient.Close()
	qc := qclient.Client

	wfName := fmt.Sprintf("delete-logs-%d", time.Now().UnixNano())
	wf, err := qc.CreateWorkflow(ctx, &pb.WorkflowRequest{Name: wfName})
	require.NoError(t, err)
	newStep := func(name string) int32 {
		st, err := qc.CreateStep(ctx, &pb.StepRequest{WorkflowName: &wfName, Name: name})
		require.NoError(t, err)
		return st.StepId
	}
	stepA, stepB := newStep("a"), newStep("b")

	logs := func(id int32) []string {
		dir := filepath.Join(logRoot, fmt.Sprint(id/1000))
		return []string{
			filepath.Join(dir, fmt.Sprintf("%d_stdout.log", id)),
			filepath.Join(dir, fmt.Sprintf("%d_stderr.log", id)),
		}
	}
	newTask := func(step int32) int32 {
		sub, err := qc.SubmitTask(ctx, &pb.TaskRequest{Command: "true", Container: "bare", Status: "W", StepId: &step})
		require.NoError(t, err)
		for _, p := range logs(sub.TaskId) {
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
			require.NoError(t, os.WriteFile(p, []byte("log\n"), 0o644))
		}
		return sub.TaskId
	}
	gone := func(id int32) bool {
		for _, p := range logs(id) {
			if _, err := os.Stat(p); !os.IsNotExist(err) {
				return false
			}
		}
		return true
	}
	present := func(id int32) bool {
		for _, p := range logs(id) {
			if _, err := os.Stat(p); err != nil {
				return false
			}
		}
		return true
	}
	a1, a2 := newTask(stepA), newTask(stepA)
	b1, b2 := newTask(stepB), newTask(stepB)
	// A task of another workflow, whose logs must survive.
	other := fmt.Sprintf("%s-other", wfName)
	_, err = qc.CreateWorkflow(ctx, &pb.WorkflowRequest{Name: other})
	require.NoError(t, err)
	st, err := qc.CreateStep(ctx, &pb.StepRequest{WorkflowName: &other, Name: "x"})
	require.NoError(t, err)
	keep := newTask(st.StepId)

	_, err = qc.DeleteTask(ctx, &pb.TaskId{TaskId: b1})
	require.NoError(t, err)
	require.True(t, gone(b1), "DeleteTask removes the task's logs")
	require.True(t, present(b2))

	_, err = qc.DeleteStep(ctx, &pb.StepId{StepId: stepA})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return gone(a1) && gone(a2) }, 5*time.Second, 100*time.Millisecond,
		"DeleteStep removes the logs of the step's tasks")
	require.True(t, present(b2))

	_, err = qc.DeleteWorkflow(ctx, &pb.WorkflowId{WorkflowId: wf.WorkflowId})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return gone(b2) }, 5*time.Second, 100*time.Millisecond,
		"DeleteWorkflow removes the logs of the workflow's tasks")
	require.True(t, present(keep), "logs of other workflows stay")
}
