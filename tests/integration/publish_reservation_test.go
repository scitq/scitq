package integration_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"

	cli "github.com/scitq/scitq/cli"
	pb "github.com/scitq/scitq/gen/taskqueuepb"
	lib "github.com/scitq/scitq/lib"
	"github.com/stretchr/testify/require"
)

// TestReservePublishSuffix covers the `{unique_suffix}` reservation: a folder
// is taken by another workflow's reservation (before anything is published)
// or by files directly in it, never by sub-folders; a reservation goes with
// its workflow; concurrent submissions get distinct suffixes.
func TestReservePublishSuffix(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	serverAddr, _, adminUser, adminPassword, cleanup := startServerForTest(t, nil)
	defer cleanup()

	var c cli.CLI
	c.Attr.Server = serverAddr
	out, err := runCLICommand(c, []string{"login", "--user", adminUser, "--password", adminPassword})
	require.NoError(t, err)
	qclient, err := lib.CreateClient(serverAddr, extractToken(out))
	require.NoError(t, err)
	defer qclient.Close()
	qc := qclient.Client

	n := 0
	newWorkflow := func() int32 {
		n++
		r, err := qc.CreateWorkflow(ctx, &pb.WorkflowRequest{Name: fmt.Sprintf("reserve-%d", n)})
		require.NoError(t, err)
		return r.WorkflowId
	}
	reserve := func(wf int32, prefixes ...string) string {
		r, err := qc.ReservePublishSuffix(ctx, &pb.PublishSuffixRequest{WorkflowId: wf, Prefixes: prefixes})
		require.NoError(t, err)
		return r.Suffix
	}

	root := t.TempDir()
	x := filepath.Join(root, "x")

	// A free folder resolves to "" and stays the workflow's on a re-submission.
	wf1 := newWorkflow()
	require.Equal(t, "", reserve(wf1, x))
	require.Equal(t, "", reserve(wf1, x))

	// The race: nothing is published yet, the reservation alone moves the
	// second workflow on.
	wf2 := newWorkflow()
	require.Equal(t, "-1", reserve(wf2, x))

	// A file directly in a folder takes it.
	require.NoError(t, os.MkdirAll(x+"-2", 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(x+"-2", "species.tsv"), []byte("x"), 0o644))
	wf3 := newWorkflow()
	require.Equal(t, "-3", reserve(wf3, x))

	// A sub-folder does not: an IGC2 run publishes into the folder that holds
	// a Jaguar run's jaguar/.
	y := filepath.Join(root, "y")
	require.NoError(t, os.MkdirAll(filepath.Join(y, "jaguar"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(y, "jaguar", "species.tsv"), []byte("x"), 0o644))
	require.Equal(t, "", reserve(newWorkflow(), y))

	// Every prefix must be free under the same suffix.
	z1, z2 := filepath.Join(root, "z1"), filepath.Join(root, "z2")
	require.Equal(t, "", reserve(newWorkflow(), z2))
	require.Equal(t, "-1", reserve(newWorkflow(), z1, z2))

	// Deleting a workflow releases its folders.
	_, err = qc.DeleteWorkflow(ctx, &pb.WorkflowId{WorkflowId: wf1})
	require.NoError(t, err)
	require.Equal(t, "", reserve(newWorkflow(), x))

	// Concurrent submissions on one prefix get distinct suffixes.
	c1 := filepath.Join(root, "c")
	const concurrent = 6
	wfs := make([]int32, concurrent)
	for i := range wfs {
		wfs[i] = newWorkflow()
	}
	suffixes := make([]string, concurrent)
	var wg sync.WaitGroup
	for i := range wfs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, err := qc.ReservePublishSuffix(ctx, &pb.PublishSuffixRequest{WorkflowId: wfs[i], Prefixes: []string{c1}})
			require.NoError(t, err)
			suffixes[i] = r.Suffix
		}(i)
	}
	wg.Wait()
	sort.Strings(suffixes)
	require.Equal(t, []string{"", "-1", "-2", "-3", "-4", "-5"}, suffixes)

	// Eleven taken candidates fail loudly.
	full := filepath.Join(root, "full")
	for i := 0; i <= 10; i++ {
		reserve(newWorkflow(), full)
	}
	_, err = qc.ReservePublishSuffix(ctx, &pb.PublishSuffixRequest{WorkflowId: newWorkflow(), Prefixes: []string{full}})
	require.ErrorContains(t, err, "cannot resolve {unique_suffix}")
}
