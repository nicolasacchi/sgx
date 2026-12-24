package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nicolasacchi/sgx/internal/client"
	"github.com/nicolasacchi/sgx/internal/output"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
)

var (
	overviewFull        bool
	overviewConcurrency int
	overviewExperiments string
)

// defaultPulseCount is how many experiments get their pulse without --full.
const defaultPulseCount = 10

var overviewCmd = &cobra.Command{
	Use:   "overview",
	Short: "Aggregated project dashboard",
	Long: `Fetches experiments, gates, holdouts, exposure counts, and alerts in parallel
and produces a unified project snapshot. For active experiments, also fetches
pulse results (the first 10 by default, all with --full, or only those named by
--experiments).

If alerts or a pulse cannot be read, the overview goes on without them and says
so on stderr; active_alerts is then null.

Examples:
  sgx overview
  sgx overview --full
  sgx overview --concurrency 3
  sgx overview --experiments exp1,exp2`,
	RunE: runOverview,
}

type overviewData struct {
	mu sync.Mutex

	activeExperiments json.RawMessage
	setupExperiments  json.RawMessage
	gates             json.RawMessage
	holdouts          json.RawMessage
	exposureCounts    json.RawMessage
	alerts            json.RawMessage
	pulseResults      map[string]json.RawMessage
}

func runOverview(cmd *cobra.Command, args []string) error {
	if overviewConcurrency < 1 {
		return fmt.Errorf("--concurrency must be at least 1")
	}
	ctx := context.Background()
	c, err := getClient(cmd)
	if err != nil {
		return err
	}

	data := &overviewData{
		pulseResults: make(map[string]json.RawMessage),
	}

	g, gctx := errgroup.WithContext(ctx)

	if verboseFlag {
		fmt.Fprintln(os.Stderr, "fetching project overview...")
	}

	// Fetch active experiments
	g.Go(func() error {
		params := url.Values{"status": {"active"}, "limit": {"100"}}
		resp, err := c.GetList(gctx, "/console/v1/experiments", params, 0)
		if err != nil {
			return fmt.Errorf("active experiments: %w", err)
		}
		data.activeExperiments = resp.Data
		return nil
	})

	// Fetch setup experiments
	g.Go(func() error {
		params := url.Values{"status": {"setup"}, "limit": {"100"}}
		resp, err := c.GetList(gctx, "/console/v1/experiments", params, 0)
		if err != nil {
			return fmt.Errorf("setup experiments: %w", err)
		}
		data.setupExperiments = resp.Data
		return nil
	})

	// Fetch gates
	g.Go(func() error {
		params := url.Values{"limit": {"100"}}
		resp, err := c.GetList(gctx, "/console/v1/gates", params, 0)
		if err != nil {
			return fmt.Errorf("gates: %w", err)
		}
		data.gates = resp.Data
		return nil
	})

	// Fetch holdouts
	g.Go(func() error {
		params := url.Values{"limit": {"100"}}
		resp, err := c.GetList(gctx, "/console/v1/holdouts", params, 0)
		if err != nil {
			return fmt.Errorf("holdouts: %w", err)
		}
		data.holdouts = resp.Data
		return nil
	})

	// Fetch exposure counts
	g.Go(func() error {
		resp, err := c.Get(gctx, "/console/v1/exposure_count", nil)
		if err != nil {
			return fmt.Errorf("exposure counts: %w", err)
		}
		data.exposureCounts = resp.Data
		return nil
	})

	// Fetch alerts
	g.Go(func() error {
		resp, err := c.GetList(gctx, "/console/v1/alerts", url.Values{"limit": {"100"}}, 0)
		if err != nil {
			// Alerts might not be available: null, not an empty list.
			notef("could not read alerts, active_alerts is null: %v", err)
			return nil
		}
		data.alerts = resp.Data
		return nil
	})

	if err := g.Wait(); err != nil {
		return err
	}

	fetchPulseResults(ctx, c, data)

	// Assemble overview
	result := assembleOverview(data)
	resultJSON, err := json.Marshal(result)
	if err != nil {
		return err
	}

	return output.PrintSuccess(getFormat(), "overview", nil, resultJSON, nil)
}

// pulseTargets returns the active experiments whose pulse is wanted: those named
// by --experiments, or the first ones (all with --full).
func pulseTargets(active []string) []string {
	if overviewExperiments != "" {
		var ids []string
		for _, id := range strings.Split(overviewExperiments, ",") {
			id = strings.TrimSpace(id)
			switch {
			case id == "" || slices.Contains(ids, id):
			case !slices.Contains(active, id):
				notef("%s is not an active experiment, no pulse fetched for it", id)
			default:
				ids = append(ids, id)
			}
		}
		return ids
	}
	if !overviewFull && len(active) > defaultPulseCount {
		notef("pulse fetched for the first %d of %d active experiments; use --full or --experiments for others", defaultPulseCount, len(active))
		return active[:defaultPulseCount]
	}
	return active
}

// fetchPulseResults adds the pulse of the wanted experiments. A failed call does
// not stop the overview: the experiment then has no "pulse" and stderr says so.
func fetchPulseResults(ctx context.Context, c *client.Client, data *overviewData) {
	var experiments []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data.activeExperiments, &experiments); err != nil {
		notef("no pulse fetched, the active experiments are not a list: %v", err)
		return
	}
	active := make([]string, len(experiments))
	for i, e := range experiments {
		active[i] = e.ID
	}

	var g errgroup.Group
	g.SetLimit(overviewConcurrency)
	for _, expID := range pulseTargets(active) {
		g.Go(func() error {
			params := url.Values{"cuped": {"true"}, "confidence": {"95"}}
			resp, err := c.Get(ctx, "/console/v1/experiments/"+expID+"/pulse_results", params)
			if err != nil {
				notef("could not read the pulse of %s: %v", expID, err)
				return nil
			}
			data.mu.Lock()
			data.pulseResults[expID] = resp.Data
			data.mu.Unlock()
			return nil
		})
	}
	_ = g.Wait() // the functions never return an error
}

func assembleOverview(data *overviewData) map[string]any {
	var activeExps []map[string]any
	_ = json.Unmarshal(data.activeExperiments, &activeExps)

	var setupExps []map[string]any
	_ = json.Unmarshal(data.setupExperiments, &setupExps)

	var gates []map[string]any
	_ = json.Unmarshal(data.gates, &gates)

	var holdouts []map[string]any
	_ = json.Unmarshal(data.holdouts, &holdouts)

	// Count stale gates
	var staleGates []map[string]any
	for _, g := range gates {
		if gType, ok := g["type"].(string); ok && gType == "STALE" {
			staleGates = append(staleGates, g)
		}
	}

	var alerts []any
	_ = json.Unmarshal(data.alerts, &alerts)

	// Enrich experiments with pulse results
	for i, exp := range activeExps {
		if id, ok := exp["id"].(string); ok {
			if pulse, found := data.pulseResults[id]; found {
				activeExps[i]["pulse"] = pulse
			}
		}
	}

	summary := map[string]any{
		"active_experiments": len(activeExps),
		"setup_experiments":  len(setupExps),
		"total_gates":        len(gates),
		"stale_gates":        len(staleGates),
		"active_holdouts":    len(holdouts),
		"active_alerts":      len(alerts),
	}
	if data.alerts == nil {
		summary["active_alerts"] = nil // the call failed: unknown, not 0
	}

	return map[string]any{
		"generated_at":    time.Now().UTC().Format(time.RFC3339),
		"project_summary": summary,
		"experiments":     activeExps,
		"gates":           gates,
		"stale_gates":     staleGates,
		"holdouts":        holdouts,
		"exposure_counts": data.exposureCounts,
		"alerts":          orNull(data.alerts),
	}
}

func init() {
	overviewCmd.Flags().BoolVar(&overviewFull, "full", false, "Fetch pulse for ALL active experiments (not just first 10)")
	overviewCmd.Flags().IntVar(&overviewConcurrency, "concurrency", 5, "Max parallel API requests for pulse fetching")
	overviewCmd.Flags().StringVar(&overviewExperiments, "experiments", "", "Only fetch pulse for these active experiment IDs (comma-separated)")

	rootCmd.AddCommand(overviewCmd)
}
