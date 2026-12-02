package openstack

// OVH Public Cloud updater (flavors + prices) — Go port of your v1 Python logic
// -----------------------------------------------------------------------------
// This implementation:
//   • Lists flavors via OVH's own Cloud API (not generic OpenStack):
//       GET /cloud/project/{serviceName}/flavor
//   • Scrapes OVH Public Cloud pricing page to attach hourly price per flavor
//       https://www.ovhcloud.com/fr/public-cloud/prices/
//   • Parses disk, NVMe tag, and GPU info from the pricing tables similarly to the Python.
//   • Upserts flavors and (flavor,region) metrics via updater.GenericProvider.
//
// Minimum env/config expected (env names mirror your Python):
//   OVH_APPLICATIONKEY, OVH_APPLICATIONSECRET, OVH_CONSUMERKEY (mandatory)
//   OS_PROJECT_ID      — OVH "project/service name" (mandatory)
//   OVH_REGIONS        — optional (space-separated). If empty, we query regions from OVH API.
//   OVH_ENDPOINT       — optional; defaults to "ovh-eu"
//
// Wire this in updater dispatcher (server/updater/run/run.go):
//   case *config.OpenstackConfig: return openstack.Run(cfg, *c)
// (or a new dedicated OVH config if you prefer).

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	ovh "github.com/ovh/go-ovh/ovh"

	"github.com/scitq/scitq/server/config"
	"github.com/scitq/scitq/server/updater"
)

// ---------- Public entrypoint ----------
func Run(cfg config.Config, c config.OpenstackConfig) error {
	client, serviceName, regions, err := newOVHClientFromConfig(c)
	if err != nil {
		return err
	}

	gp, err := updater.NewGenericProvider(cfg, c.GetName())
	if err != nil {
		return err
	}
	defer gp.Close()

	// Operator-configured include/exclude regex.
	flavorFilter, err := updater.CompileFlavorFilter(c.FlavorIncludePatterns, c.FlavorExcludePatterns)
	if err != nil {
		return fmt.Errorf("compile flavor filter for openstack.%s: %w", c.GetName(), err)
	}

	// 1) Flavors
	log.Printf("Fetching OVH flavors for project %q in regions: %v", serviceName, regions)
	flavors, metrics, err := fetchOVHFlavors(client, gp.ProviderID, serviceName, regions)
	if err != nil {
		return err
	}

	// Drop flavors that don't pass the operator filter. Drop their
	// metrics too so UpdateFlavorMetrics will mark stale rows as
	// available=false. See memory/project_recruitment_followups.md.
	flavors, metrics = applyFlavorFilter(flavorFilter, flavors, metrics)

	// Build index of flavors by name for price/GPU enrichment (mutations to these pointers will be persisted)
	idxFlavors := make(map[string]*updater.Flavor, len(flavors))
	for _, f := range flavors {
		idxFlavors[f.Name] = f
	}

	// 2) Prices + disk/GPU/NVMe tags from public page (mutates flavors in idxFlavors)
	if err := enrichMetricsWithOVHPrices(metrics, idxFlavors); err != nil {
		return err
	}

	// Now persist flavors with updated GPU/NVMe flags
	if err := gp.UpdateFlavors(flavors); err != nil {
		return err
	}

	// Diagnostics: summarize metrics and detect in-batch dups before filtering

	// 3) Persist metrics (only those with cost > 0 like the Python)
	var filtered []*updater.FlavorMetrics
	seen := make(map[string]struct{}, len(metrics))
	for _, v := range metrics {
		if v.Cost > 0 {
			k := fmt.Sprintf("%d|%s|%s", v.ProviderID, v.FlavorName, v.RegionName)
			if _, ok := seen[k]; ok {
				continue
			}
			seen[k] = struct{}{}
			filtered = append(filtered, v)
		}
	}
	return gp.UpdateFlavorMetrics(filtered)
}

// applyFlavorFilter drops any flavor (and its corresponding metrics)
// that fails the operator-configured include/exclude regex test. A
// nil filter is a no-op.
func applyFlavorFilter(f *updater.FlavorFilter, flavors []*updater.Flavor, metrics []*updater.FlavorMetrics) ([]*updater.Flavor, []*updater.FlavorMetrics) {
	if f == nil || (len(f.Includes) == 0 && len(f.Excludes) == 0) {
		return flavors, metrics
	}
	allowed := make(map[string]bool, len(flavors))
	keptFlavors := flavors[:0]
	for _, fl := range flavors {
		if f.Allows(fl.Name) {
			allowed[fl.Name] = true
			keptFlavors = append(keptFlavors, fl)
		}
	}
	keptMetrics := metrics[:0]
	for _, m := range metrics {
		if allowed[m.FlavorName] {
			keptMetrics = append(keptMetrics, m)
		}
	}
	dropped := len(flavors) - len(keptFlavors)
	if dropped > 0 {
		log.Printf("FlavorFilter (openstack): dropped %d flavor(s) of %d via include/exclude rules", dropped, len(flavors))
	}
	return keptFlavors, keptMetrics
}

// ---------- OVH API ----------

type ovhFlavor struct {
	Name              string  `json:"name"`
	Region            string  `json:"region"`
	VCPUs             int     `json:"vcpus"`
	RAMMB             float64 `json:"ram"`
	DiskGB            float64 `json:"disk"`
	InboundBandwidthK float64 `json:"inboundBandwidth"`
	Available         bool    `json:"available"`
	OsType            string  `json:"osType"`
}

// newOVHClientFromConfig builds an OVH API client using YAML config values.
// Generic OpenStack fields remain in OpenstackConfig; OVH commercial API creds live under c.Custom:
//
//	custom:
//	  ovh_endpoint: "ovh-eu"
//	  ovh_application_key: "<appKey>"
//	  ovh_application_secret: "<appSecret>"
//	  ovh_consumer_key: "<consumerKey>"
//	  ovh_project_id: "<serviceName UUID>"
func newOVHClientFromConfig(c config.OpenstackConfig) (*ovh.Client, string, []string, error) {
	// Extract OVH-specific values from Custom
	getStr := func(key string) string {
		if c.Custom == nil {
			return ""
		}
		if v, ok := c.Custom[key]; ok {
			if s, ok := v.(string); ok {
				return s
			}
		}
		return ""
	}
	getSlice := func(key string) []string {
		if c.Custom == nil {
			return nil
		}
		if v, ok := c.Custom[key]; ok {
			switch vv := v.(type) {
			case []string:
				return vv
			case string:
				f := strings.Fields(vv)
				if len(f) > 0 {
					return f
				}
			case []interface{}:
				out := make([]string, 0, len(vv))
				for _, x := range vv {
					if s, ok := x.(string); ok && strings.TrimSpace(s) != "" {
						out = append(out, strings.TrimSpace(s))
					}
				}
				if len(out) > 0 {
					return out
				}
			}
		}
		return nil
	}
	app := getStr("ovh_application_key")
	sec := getStr("ovh_application_secret")
	ck := getStr("ovh_consumer_key")
	if app == "" || sec == "" || ck == "" {
		return nil, "", nil, errors.New("missing OVH credentials in config.openstack.custom: ovh_application_key / ovh_application_secret / ovh_consumer_key")
	}

	// Project/Service name (aka OS_PROJECT_ID in v1); prefer ProjectID, else TenantName
	service := c.ProjectID
	if service == "" {
		service = c.TenantName
	}
	if service == "" {
		// As a last resort, attempt discovery: if the account has exactly one project, use it.
		// OVH project ID not set in config.openstack.project_id or tenant_name; attempting discovery
		client, _ := ovh.NewClient(getStr("ovh_endpoint"), app, sec, ck)
		var projects []string
		if err := client.Get("/cloud/project", &projects); err == nil && len(projects) == 1 {
			service = projects[0]
		}
	}
	if service == "" {
		return nil, "", nil, errors.New("missing OVH project identifier: set custom.ovh_project_id or project_id or tenant_name (or ensure a single project on the OVH account)")
	}

	endpoint := getStr("ovh_endpoint")
	if endpoint == "" {
		endpoint = "ovh-eu"
	}

	client, err := ovh.NewClient(endpoint, app, sec, ck)
	if err != nil {
		return nil, "", nil, fmt.Errorf("ovh client: %w", err)
	}

	// Regions: STRICTLY honor YAML if provided; else try custom.ovh_regions; else discover via OVH API
	regions := c.GetRegions()
	if len(regions) == 0 {
		return nil, "", nil, fmt.Errorf("no OVH regions configured: set providers.openstack.<provider>.regions or quotas within %v", getSlice("ovh_regions"))
	}
	return client, service, regions, nil
}

// fetchOVHFlavors gets flavors and builds Flavor + FlavorMetrics slices (empty cost initially)
func fetchOVHFlavors(client *ovh.Client, providerId int32, service string, regions []string) ([]*updater.Flavor, []*updater.FlavorMetrics, error) {
	var raw []ovhFlavor
	if err := client.Get(fmt.Sprintf("/cloud/project/%s/flavor", service), &raw); err != nil {
		return nil, nil, fmt.Errorf("list flavors: %w", err)
	}

	flavors := map[string]*updater.Flavor{}
	var metrics []*updater.FlavorMetrics
	// local index for deduplication by flavor|region
	metricIndex := map[string]struct{}{}

	for _, f := range raw {
		if !f.Available || strings.EqualFold(f.OsType, "windows") || strings.Contains(f.Name, "flex") || !stringSliceContains(regions, f.Region) {
			continue
		}
		// OVH bug quirk from Python: t1-90 sometimes reports 16 vcpus; fix to 18
		vcpus := f.VCPUs
		if f.Name == "t1-90" && vcpus == 16 {
			vcpus = 18
		}

		if _, ok := flavors[f.Name]; !ok {
			flavors[f.Name] = &updater.Flavor{
				ProviderID:   int(providerId),
				Name:         f.Name,
				CPU:          vcpus,
				Mem:          f.RAMMB,
				Disk:         f.DiskGB,
				Bandwidth:    int(f.InboundBandwidthK / 1000),
				HasGPU:       false,
				HasQuickDisk: false,
			}
		}
		key := keyFR(f.Name, f.Region)
		if _, ok := metricIndex[key]; !ok {
			metrics = append(metrics, &updater.FlavorMetrics{
				FlavorName: f.Name,
				RegionName: f.Region,
				ProviderID: int(providerId),
				Cost:       0,
				Eviction:   0,
			})
			metricIndex[key] = struct{}{}
		}
	}

	// deterministic order for UpsertFlavors
	names := make([]string, 0, len(flavors))
	for n := range flavors {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]*updater.Flavor, 0, len(names))
	for _, n := range names {
		out = append(out, flavors[n])
	}
	return out, metrics, nil
}

// ---------- Pricing page scraping (French locale tables) ----------

const ovhPricesURL = "https://www.ovhcloud.com/fr/public-cloud/prices/"

var (
	rePriceEUR = regexp.MustCompile(`([0-9][0-9 ]*(?:,[0-9]+)?)\s*€`)
	reGPUCount = regexp.MustCompile(`^([0-9]+)\s*[x×]`)
	reGPUMem   = regexp.MustCompile(`\(([0-9]+)\s*Go`)
)

func enrichMetricsWithOVHPrices(metrics []*updater.FlavorMetrics, flavorsByName map[string]*updater.Flavor) error {
	req, _ := http.NewRequest(http.MethodGet, ovhPricesURL, nil)
	req.Header.Set("User-Agent", "scitq-updater/1.0")
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("GET prices: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("prices HTTP %d", resp.StatusCode)
	}
	doc, err := goquery.NewDocumentFromReader(resp.Body)
	if err != nil {
		return fmt.Errorf("parse html: %w", err)
	}
	if n := applyOVHPrices(doc, metrics, flavorsByName); n == 0 {
		// Prices then stay at their last scraped value and flavors lose their
		// GPU/NVMe tags: the page layout has changed and this parser needs
		// updating.
		log.Printf("⚠️ OVH prices: no flavor of this project found in the instance tables of %s", ovhPricesURL)
	}
	return nil
}

// applyOVHPrices reads the instance tables of the OVH pricing page (columns
// Nom, Stockage, Prix(HT/heure), and optionally GPU, Disques NVMe) and sets
// the hourly cost of every region entry of a flavor, its GPU fields and its
// NVMe tag. Returns the number of flavors found.
func applyOVHPrices(doc *goquery.Document, metrics []*updater.FlavorMetrics, flavorsByName map[string]*updater.Flavor) int {
	metricsByFlavor := make(map[string][]*updater.FlavorMetrics)
	for _, fm := range metrics {
		metricsByFlavor[fm.FlavorName] = append(metricsByFlavor[fm.FlavorName], fm)
	}

	found := 0
	doc.Find("table").Each(func(_ int, table *goquery.Selection) {
		col := map[string]int{}
		table.Find("thead th").Each(func(i int, th *goquery.Selection) {
			col[normalizeHeader(th.Text())] = i
		})
		nameCol, okName := col["Nom"]
		priceCol, okPrice := col["Prix(HT/heure)"]
		storCol, okStor := col["Stockage"]
		if !okName || !okPrice || !okStor {
			return
		}
		gpuCol, hasGPUCol := col["GPU"]
		nvmeCol, hasNVMeCol := col["DisquesNVMe"]

		table.Find("tbody tr").Each(func(_ int, tr *goquery.Selection) {
			cells := tr.Find("td")
			cell := func(i int) string {
				return strings.TrimSpace(strings.ReplaceAll(cells.Eq(i).Text(), "\u00a0", " "))
			}
			// The title attribute holds the bare name; the text may carry a
			// badge such as "Temporairement épuisé".
			name, ok := cells.Eq(nameCol).Attr("title")
			if !ok {
				name = cell(nameCol)
			}
			name = strings.TrimSpace(name)
			fl := flavorsByName[name]
			if fl == nil {
				return
			}
			found++

			if m := rePriceEUR.FindStringSubmatch(cell(priceCol)); m != nil {
				p, err := strconv.ParseFloat(strings.ReplaceAll(strings.ReplaceAll(m[1], " ", ""), ",", "."), 64)
				if err == nil {
					for _, fm := range metricsByFlavor[name] {
						fm.Cost = p
					}
				}
			}

			if strings.Contains(strings.ToUpper(cell(storCol)), "NVME") ||
				(hasNVMeCol && cell(nvmeCol) != "" && cell(nvmeCol) != "-") {
				fl.HasQuickDisk = true
			}

			if hasGPUCol {
				if gpu := cell(gpuCol); gpu != "" && gpu != "-" {
					fl.HasGPU = true
					fl.GPU = gpu
					fl.GPUCount = 1
					if m := reGPUCount.FindStringSubmatch(gpu); m != nil {
						fl.GPUCount, _ = strconv.Atoi(m[1])
					}
					if m := reGPUMem.FindStringSubmatch(gpu); m != nil {
						perGPU, _ := strconv.Atoi(m[1])
						fl.GPUMem = fl.GPUCount * perGPU
					}
				}
			}
		})
	})
	return found
}

// normalizeHeader drops every space so "Prix (HT/heure)" and "Prix(HT/heure)"
// (the text of nested spans) read the same.
func normalizeHeader(h string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(h, "\u00a0", " ")), "")
}

// ---------- small helpers ----------

func keyFR(flavor, region string) string { return flavor + "|" + region }

// ---------- optional: debug pretty-print ----------
func pp(v any) string { b, _ := json.MarshalIndent(v, "", "  "); return string(b) }

func keysOf(m map[string]string) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// stringSliceContains returns true if s is present in slice
func stringSliceContains(slice []string, s string) bool {
	for _, v := range slice {
		if v == s {
			return true
		}
	}
	return false
}
