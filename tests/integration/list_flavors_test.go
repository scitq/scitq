package integration_test

import (
	"context"
	"testing"

	cli "github.com/scitq/scitq/cli"
	pb "github.com/scitq/scitq/gen/taskqueuepb"
	lib "github.com/scitq/scitq/lib"
	"github.com/scitq/scitq/server/config"
	"github.com/stretchr/testify/require"
)

// TestListFlavors_LimitAndExactLookup: limit 0 returns every flavor/region
// row, so a catalog whose cheap rows outnumber any cap still lists its
// expensive flavors; the exact flavor/region/provider filter is how the UI
// resolves the flavor it deploys.
func TestListFlavors_LimitAndExactLookup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	override := &config.Config{}
	override.Providers.Fake = map[string]*config.FakeProviderConfig{
		"lf": {DefaultRegion: "r1", Regions: []string{"r1", "r2"}, AutoLaunch: false},
	}
	serverAddr, _, adminUser, adminPassword, cleanup := startServerForTest(t, override)
	defer cleanup()

	var c cli.CLI
	c.Attr.Server = serverAddr
	out, err := runCLICommand(c, []string{"login", "--user", adminUser, "--password", adminPassword})
	require.NoError(t, err)
	qc, err := lib.CreateClient(serverAddr, extractToken(out))
	require.NoError(t, err)
	defer qc.Close()

	for _, f := range []struct {
		name string
		cost float32
	}{{"cheap-a", 0.1}, {"cheap-b", 0.2}, {"pricey", 0.75}} {
		_, err := qc.Client.CreateFlavor(ctx, &pb.FlavorCreateRequest{
			ProviderName: "fake", ConfigName: "lf", FlavorName: f.name,
			RegionNames: []string{"r1", "r2"}, Evictions: []float32{0, 0}, Costs: []float32{f.cost, f.cost},
			Cpu: 8, Memory: 32, Disk: 100,
		})
		require.NoError(t, err)
	}

	names := func(limit int32) []string {
		r, err := qc.Client.ListFlavors(ctx, &pb.ListFlavorsRequest{Limit: limit, Filter: "provider=fake.lf"})
		require.NoError(t, err)
		var out []string
		for _, f := range r.Flavors {
			out = append(out, f.FlavorName)
		}
		return out
	}
	require.Len(t, names(4), 4)
	require.NotContains(t, names(4), "pricey")
	require.Len(t, names(0), 6)
	require.Contains(t, names(0), "pricey")

	r, err := qc.Client.ListFlavors(ctx, &pb.ListFlavorsRequest{Limit: 1, Filter: "flavor=pricey:region=r2:provider=fake.lf"})
	require.NoError(t, err)
	require.Len(t, r.Flavors, 1)
	require.Equal(t, "pricey", r.Flavors[0].FlavorName)
	require.Equal(t, "r2", r.Flavors[0].Region)
}
