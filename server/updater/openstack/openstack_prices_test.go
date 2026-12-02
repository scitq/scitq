package openstack

import (
	"os"
	"testing"

	"github.com/PuerkitoBio/goquery"
	"github.com/scitq/scitq/server/updater"
	"github.com/stretchr/testify/require"
)

// The fixture holds three instance tables of the OVH pricing page as of
// 2026-12 (GPU, b-series, i1 with a "Disques NVMe" column). Manual deploys
// pick the NVIDIA image from gpu_count, so a GPU flavor must come out with
// its count, not only has_gpu.
func TestApplyOVHPrices(t *testing.T) {
	f, err := os.Open("testdata/ovh_prices_2026-12.html")
	require.NoError(t, err)
	defer f.Close()
	doc, err := goquery.NewDocumentFromReader(f)
	require.NoError(t, err)

	names := []string{"l4-90", "a10-180", "b300-1920", "t2-le-180", "b3-8", "i1-45", "not-on-page"}
	flavors := map[string]*updater.Flavor{}
	var metrics []*updater.FlavorMetrics
	for _, n := range names {
		flavors[n] = &updater.Flavor{Name: n}
		for _, r := range []string{"GRA7", "GRA11"} {
			metrics = append(metrics, &updater.FlavorMetrics{FlavorName: n, RegionName: r})
		}
	}

	require.Equal(t, 6, applyOVHPrices(doc, metrics, flavors))

	cost := map[string]float64{}
	for _, m := range metrics {
		if m.RegionName == "GRA11" {
			cost[m.FlavorName] = m.Cost
		}
	}
	require.Equal(t, map[string]float64{
		"l4-90": 0.75, "a10-180": 3.04, "b300-1920": 85.6, "t2-le-180": 3.2,
		"b3-8": 0.0512, "i1-45": 0.439, "not-on-page": 0,
	}, cost)
	for _, m := range metrics {
		require.Equal(t, cost[m.FlavorName], m.Cost, "every region of %s gets the price", m.FlavorName)
	}

	type gpu struct {
		has        bool
		count, mem int
		quickDisk  bool
	}
	got := map[string]gpu{}
	for n, f := range flavors {
		got[n] = gpu{f.HasGPU, f.GPUCount, f.GPUMem, f.HasQuickDisk}
	}
	require.Equal(t, map[string]gpu{
		"l4-90":       {true, 1, 24, true},
		"a10-180":     {true, 4, 96, false},
		"b300-1920":   {true, 8, 2304, true}, // name cell carries a "Temporairement épuisé" badge
		"t2-le-180":   {true, 4, 128, true},
		"b3-8":        {false, 0, 0, false},
		"i1-45":       {false, 0, 0, true}, // NVMe in its own column
		"not-on-page": {false, 0, 0, false},
	}, got)
	require.Equal(t, "1x L4 (24 Go GDDR6)", flavors["l4-90"].GPU)
}
