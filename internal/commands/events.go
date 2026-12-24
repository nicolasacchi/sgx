package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nicolasacchi/sgx/internal/output"
	"github.com/spf13/cobra"
)

var (
	eventsSince string
	eventsUntil string
)

var eventsCmd = &cobra.Command{
	Use:   "events",
	Short: "List and inspect events",
	Long: `List and inspect logged events and their derived metrics.

Examples:
  sgx events list
  sgx events get purchase
  sgx events metrics purchase`,
}

var eventsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List logged events",
	Long: `List logged events. Shows one page (50 events, or --limit up to 100), and says
on stderr when there are more. With --since or --until all pages are read and
then filtered, because the API has no time filter.

Examples:
  sgx events list
  sgx events list --limit 20
  sgx events list --since 2025-02-20 --until 2025-02-25`,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()
		c, err := getClient(cmd)
		if err != nil {
			return err
		}

		if err := checkEventDates(eventsSince, eventsUntil); err != nil {
			return err
		}

		timeFilter := eventsSince != "" || eventsUntil != ""
		params := url.Values{}
		maxPages := 0
		if !timeFilter {
			// Without a time filter one page is enough: a project logs many events.
			maxPages = 1
			if !cmd.Flags().Changed("limit") {
				params.Set("limit", "50")
			}
		}
		resp, err := fetchPages(ctx, c, "/console/v1/events", params, maxPages)
		if err != nil {
			return err
		}
		if resp.Pagination.HasNext() {
			if timeFilter {
				notef("--since/--until were applied to this page only; drop --page/--no-paginate to filter all events")
			} else {
				notef("one page of events shown, %d exist; use --limit (max 100) and --page for others", resp.Pagination.TotalItems)
			}
		}
		finalData, err := filterEventsByTime(resp.Data, eventsSince, eventsUntil)
		if err != nil {
			return err
		}
		return output.PrintSuccess(getFormat(), "events.list", nil, finalData, resp.Pagination)
	},
}

var eventsGetCmd = &cobra.Command{
	Use:   "get <name>",
	Short: "Get event details",
	Long: `Get details for a specific event by name.

Examples:
  sgx events get purchase`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()
		c, err := getClient(cmd)
		if err != nil {
			return err
		}

		resp, err := c.Get(ctx, "/console/v1/events/"+args[0], nil)
		if err != nil {
			return err
		}
		return output.PrintSuccess(getFormat(), "events.get", map[string]any{"name": args[0]}, resp.Data, nil)
	},
}

var eventsMetricsCmd = &cobra.Command{
	Use:   "metrics <name>",
	Short: "Get metrics derived from this event",
	Long: `Get which metrics are derived from a specific event.

Examples:
  sgx events metrics purchase`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()
		c, err := getClient(cmd)
		if err != nil {
			return err
		}

		resp, err := fetchList(ctx, c, "/console/v1/events/"+args[0]+"/metrics", nil)
		if err != nil {
			return err
		}
		return output.PrintSuccess(getFormat(), "events.metrics", map[string]any{"name": args[0]}, resp.Data, nil)
	},
}

type catalogEntry struct {
	Name       string `json:"name"`
	TotalCount int64  `json:"total_count"`
	Entries    int    `json:"entries"`
}

var eventsCatalogCmd = &cobra.Command{
	Use:   "catalog",
	Short: "Deduplicated event catalog",
	Long: `Fetch all events and produce a deduplicated catalog showing unique event
names with aggregated counts.

Examples:
  sgx events catalog
  sgx events catalog --format table`,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()
		c, err := getClient(cmd)
		if err != nil {
			return err
		}

		params := url.Values{"limit": {"100"}}
		data, _, err := c.GetAll(ctx, "/console/v1/events", params)
		if err != nil {
			return err
		}

		catalog := buildCatalog(data)
		catalogJSON, _ := json.Marshal(catalog)
		return output.PrintSuccess(getFormat(), "events.catalog", nil, json.RawMessage(catalogJSON), nil)
	},
}

func buildCatalog(raw []json.RawMessage) []catalogEntry {
	type event struct {
		Name  string `json:"name"`
		Count int64  `json:"count"`
	}

	byName := make(map[string]*catalogEntry)
	for _, item := range raw {
		var e event
		if json.Unmarshal(item, &e) != nil || e.Name == "" {
			continue
		}
		if existing, ok := byName[e.Name]; ok {
			existing.TotalCount += e.Count
			existing.Entries++
		} else {
			byName[e.Name] = &catalogEntry{
				Name:       e.Name,
				TotalCount: e.Count,
				Entries:    1,
			}
		}
	}

	result := make([]catalogEntry, 0, len(byName))
	for _, entry := range byName {
		result = append(result, *entry)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].TotalCount > result[j].TotalCount
	})
	return result
}

// checkEventDates rejects a bad date before any request is sent.
func checkEventDates(dates ...string) error {
	for i, name := range []string{"--since", "--until"} {
		if dates[i] == "" {
			continue
		}
		if _, err := time.Parse(time.DateOnly, dates[i]); err != nil {
			return fmt.Errorf("invalid %s: %w", name, err)
		}
	}
	return nil
}

// eventTime reads the time of an event: "date" (YYYY-MM-DD) or "timestamp"
// (milliseconds since 1970, as a string or a number).
func eventTime(raw json.RawMessage) (time.Time, bool) {
	var e struct {
		Date      string          `json:"date"`
		Timestamp json.RawMessage `json:"timestamp"`
	}
	if json.Unmarshal(raw, &e) != nil {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.DateOnly, e.Date); err == nil {
		return t, true
	}
	ms, err := strconv.ParseInt(strings.Trim(string(e.Timestamp), `"`), 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.UnixMilli(ms).UTC(), true
}

// filterEventsByTime keeps the events from since to until, both days included
// (UTC). Events without a readable time are kept, and counted on stderr.
func filterEventsByTime(data json.RawMessage, since, until string) (json.RawMessage, error) {
	if since == "" && until == "" {
		return data, nil
	}
	if err := checkEventDates(since, until); err != nil {
		return nil, err
	}

	var events []json.RawMessage
	if err := json.Unmarshal(data, &events); err != nil {
		return nil, fmt.Errorf("cannot filter by time, the events are not a list: %w", err)
	}

	from, _ := time.Parse(time.DateOnly, since) // zero when empty
	var to time.Time
	if until != "" {
		day, _ := time.Parse(time.DateOnly, until)
		to = day.AddDate(0, 0, 1)
	}

	undated := 0
	filtered := make([]json.RawMessage, 0)
	for _, event := range events {
		t, ok := eventTime(event)
		if !ok {
			undated++
		} else if t.Before(from) || (!to.IsZero() && !t.Before(to)) {
			continue
		}
		filtered = append(filtered, event)
	}
	if undated > 0 {
		notef("%d events have no readable time and were kept", undated)
	}
	return json.Marshal(filtered)
}

func init() {
	eventsListCmd.Flags().StringVar(&eventsSince, "since", "", "Only events from this day on (YYYY-MM-DD, UTC)")
	eventsListCmd.Flags().StringVar(&eventsUntil, "until", "", "Only events up to and including this day (YYYY-MM-DD, UTC)")

	eventsCmd.AddCommand(eventsListCmd)
	eventsCmd.AddCommand(eventsGetCmd)
	eventsCmd.AddCommand(eventsMetricsCmd)
	eventsCmd.AddCommand(eventsCatalogCmd)
	rootCmd.AddCommand(eventsCmd)
}
