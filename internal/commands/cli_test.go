package commands

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/pflag"
)

// fakeAPI serves lists of a given length page by page, like the Console API.
type fakeAPI struct {
	*httptest.Server
	mu       sync.Mutex
	requests []string
}

// newFakeAPI: lists maps a path to its items, fail a path to an HTTP status.
func newFakeAPI(t *testing.T, lists map[string][]any, fail map[string]int) *fakeAPI {
	t.Helper()
	api := &fakeAPI{}
	api.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		api.requests = append(api.requests, r.URL.RequestURI())
		api.mu.Unlock()
		if status := fail[r.URL.Path]; status != 0 {
			w.WriteHeader(status)
			_, _ = fmt.Fprint(w, `{"message":"broken"}`)
			return
		}
		items, ok := lists[r.URL.Path]
		if !ok {
			_, _ = fmt.Fprint(w, `{"message":"ok","data":{}}`)
			return
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit == 0 {
			limit = 10
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		page = max(page, 1)
		start, end := min((page-1)*limit, len(items)), min(page*limit, len(items))
		var next any
		if end < len(items) {
			next = fmt.Sprintf("%s?page=%d&limit=%d", r.URL.Path, page+1, limit)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": "ok",
			"data":    items[start:end],
			"pagination": map[string]any{
				"itemsPerPage": limit, "pageNumber": page, "totalItems": len(items), "nextPage": next,
			},
		})
	}))
	t.Cleanup(api.Close)
	return api
}

func (a *fakeAPI) count(part string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, r := range a.requests {
		if strings.Contains(r, part) {
			n++
		}
	}
	return n
}

func items(prefix string, n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = map[string]any{"id": fmt.Sprintf("%s%d", prefix, i)}
	}
	return out
}

// runCLI runs sgx with a temporary HOME, a dummy key and default flags.
func runCLI(t *testing.T, api *fakeAPI, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("STATSIG_API_KEY", "console-dummy")
	t.Setenv("STATSIG_CONSOLE_KEY", "")
	t.Setenv("SGX_FORMAT", "")
	t.Setenv("SGX_BASE_URL", "")
	if api != nil {
		t.Setenv("SGX_BASE_URL", api.URL)
	}

	cmd, _, _ := rootCmd.Find(args)
	reset := func(f *pflag.Flag) { _ = f.Value.Set(f.DefValue); f.Changed = false }
	rootCmd.PersistentFlags().VisitAll(reset)
	cmd.Flags().VisitAll(reset)

	oldOut, oldErr := os.Stdout, os.Stderr
	dir := t.TempDir()
	outFile, _ := os.Create(filepath.Join(dir, "out"))
	errFile, _ := os.Create(filepath.Join(dir, "err"))
	os.Stdout, os.Stderr = outFile, errFile
	rootCmd.SetArgs(args)
	err = Execute()
	os.Stdout, os.Stderr = oldOut, oldErr
	o, _ := os.ReadFile(outFile.Name())
	e, _ := os.ReadFile(errFile.Name())
	return string(o), string(e), err
}

func dataLen(t *testing.T, stdout string) int {
	t.Helper()
	var env struct{ Data []json.RawMessage }
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("stdout is not the expected JSON: %v\n%s", err, stdout)
	}
	return len(env.Data)
}

func TestLists_ReadAllPages(t *testing.T) {
	const n = 2500
	for path, args := range map[string][]string{
		"/console/v1/gates":                      {"gates", "list"},
		"/console/v1/experiments":                {"experiments", "list"},
		"/console/v1/holdouts":                   {"holdouts", "list"},
		"/console/v1/layers":                     {"layers", "list"},
		"/console/v1/segments":                   {"segments", "list"},
		"/console/v1/metrics/list":               {"metrics", "list"},
		"/console/v1/metrics/metric_source/list": {"metrics", "sources"},
		"/console/v1/metrics/a::sum/experiments": {"metrics", "experiments", "a::sum"},
		"/console/v1/layers/l/experiments":       {"layers", "experiments", "l"},
		"/console/v1/experiments/e/versions":     {"experiments", "versions", "e"},
		"/console/v1/events/purchase/metrics":    {"events", "metrics", "purchase"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			api := newFakeAPI(t, map[string][]any{path: items("x", n)}, nil)
			stdout, _, err := runCLI(t, api, args...)
			if err != nil {
				t.Fatal(err)
			}
			if got := dataLen(t, stdout); got != n {
				t.Errorf("%d items, want %d", got, n)
			}
			stdout, _, err = runCLI(t, api, append(args, "--no-paginate")...)
			if err != nil || dataLen(t, stdout) != 100 {
				t.Errorf("--no-paginate: %d items (%v), want 100", dataLen(t, stdout), err)
			}
		})
	}
}

func TestAudit_BoundedWithNote(t *testing.T) {
	api := newFakeAPI(t, map[string][]any{"/console/v1/audit_logs": items("x", 2500)}, nil)
	stdout, stderr, err := runCLI(t, api, "audit")
	if err != nil || dataLen(t, stdout) != 2000 {
		t.Fatalf("%d entries (%v), want 2000", dataLen(t, stdout), err)
	}
	if !strings.Contains(stderr, "only the first 20 pages") || !strings.Contains(stderr, "2500") {
		t.Errorf("no note about the cut: %q", stderr)
	}
}

func TestEventsList_Limit(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want int
	}{
		{nil, 50},
		{[]string{"--limit", "100"}, 100},
		{[]string{"--limit", "20"}, 20},
	} {
		api := newFakeAPI(t, map[string][]any{"/console/v1/events": items("e", 300)}, nil)
		stdout, stderr, err := runCLI(t, api, append([]string{"events", "list"}, tc.args...)...)
		if err != nil {
			t.Fatal(err)
		}
		if got := dataLen(t, stdout); got != tc.want {
			t.Errorf("%v: %d events, want %d", tc.args, got, tc.want)
		}
		if !strings.Contains(stderr, "300 exist") {
			t.Errorf("%v: no note about the other pages: %q", tc.args, stderr)
		}
	}
}

func TestEventsList_TimeFilterReadsAllPages(t *testing.T) {
	events := make([]any, 0, 302)
	for range 300 {
		events = append(events, map[string]any{"name": "old", "date": "2025-01-01"})
	}
	events = append(events,
		map[string]any{"name": "by date", "date": "2025-02-20"},
		map[string]any{"name": "by timestamp", "timestamp": "1740182400000"}, // 2025-02-22
		map[string]any{"name": "day after", "date": "2025-02-26"},
	)
	api := newFakeAPI(t, map[string][]any{"/console/v1/events": events}, nil)
	stdout, _, err := runCLI(t, api, "events", "list", "--since", "2025-02-20", "--until", "2025-02-25")
	if err != nil {
		t.Fatal(err)
	}
	if got := dataLen(t, stdout); got != 2 {
		t.Errorf("%d events, want 2: %s", got, stdout)
	}
	_, stderr, err := runCLI(t, api, "events", "list", "--since", "2025-02-20", "--page", "1")
	if err != nil || !strings.Contains(stderr, "this page only") {
		t.Errorf("--page with a filter needs a note, got %q (%v)", stderr, err)
	}
	if _, _, err := runCLI(t, api, "events", "list", "--since", "yesterday"); err == nil {
		t.Error("a bad --since must fail")
	}
}

func overviewLists() map[string][]any {
	return map[string][]any{
		"/console/v1/experiments": items("exp", 120),
		"/console/v1/gates":       items("gate", 2500),
		"/console/v1/holdouts":    items("h", 130),
		"/console/v1/alerts":      items("a", 110),
	}
}

func overviewSummary(t *testing.T, stdout string) map[string]any {
	t.Helper()
	var env struct {
		Data struct {
			Summary map[string]any `json:"project_summary"`
		}
	}
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("%v\n%s", err, stdout)
	}
	return env.Data.Summary
}

func TestOverview_CountsEverything(t *testing.T) {
	api := newFakeAPI(t, overviewLists(), nil)
	stdout, stderr, err := runCLI(t, api, "overview")
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]float64{
		"active_experiments": 120, "total_gates": 2500, "active_holdouts": 130, "active_alerts": 110,
	} {
		if got := overviewSummary(t, stdout)[key]; got != want {
			t.Errorf("%s = %v, want %v", key, got, want)
		}
	}
	if !strings.Contains(stderr, "first 10 of 120") {
		t.Errorf("no note about the pulse limit: %q", stderr)
	}
}

func TestOverview_FailedCallsAreReported(t *testing.T) {
	api := newFakeAPI(t, overviewLists(), map[string]int{
		"/console/v1/alerts":                         500,
		"/console/v1/experiments/exp3/pulse_results": 500,
	})
	stdout, stderr, err := runCLI(t, api, "overview")
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := overviewSummary(t, stdout)["active_alerts"]; !ok || got != nil {
		t.Errorf("active_alerts = %v, want null", got)
	}
	for _, want := range []string{"could not read alerts", "pulse of exp3"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q: %q", want, stderr)
		}
	}
}

func TestOverview_Experiments(t *testing.T) {
	api := newFakeAPI(t, overviewLists(), nil)
	_, stderr, err := runCLI(t, api, "overview", "--experiments", "exp50, exp7,nope")
	if err != nil {
		t.Fatal(err)
	}
	if n := api.count("pulse_results"); n != 2 {
		t.Errorf("%d pulse requests, want 2", n)
	}
	if api.count("/exp50/pulse_results") != 1 || api.count("/exp7/pulse_results") != 1 {
		t.Errorf("wrong pulse requests: %v", api.requests)
	}
	if !strings.Contains(stderr, "nope is not an active experiment") {
		t.Errorf("no note about the unknown ID: %q", stderr)
	}
	if _, _, err := runCLI(t, api, "overview", "--concurrency", "0"); err == nil {
		t.Error("--concurrency 0 must fail")
	}
}

func TestInspectAndRefs_FailedCallsAreReported(t *testing.T) {
	api := newFakeAPI(t, nil, map[string]int{
		"/console/v1/experiments/e/context":       500,
		"/console/v1/gates/g/gate_references":     500,
		"/console/v1/experiments/e/pulse_results": 500,
	})
	_, stderr, err := runCLI(t, api, "experiments", "inspect", "e")
	if err != nil || !strings.Contains(stderr, "could not read context") || !strings.Contains(stderr, "could not read pulse") {
		t.Errorf("inspect: stderr %q (%v)", stderr, err)
	}
	_, stderr, err = runCLI(t, api, "gates", "refs", "g")
	if err != nil || !strings.Contains(stderr, "could not read gate_references") {
		t.Errorf("refs: stderr %q (%v)", stderr, err)
	}
}

func TestUnknownSubcommandFails(t *testing.T) {
	stdout, _, err := runCLI(t, nil, "gates", "lst")
	if err == nil || !strings.Contains(err.Error(), `unknown command "lst"`) {
		t.Errorf("want an unknown command error, got %v", err)
	}
	if stdout != "" {
		t.Errorf("stdout should be empty, got %q", stdout)
	}
}

func TestUnknownProjectFails(t *testing.T) {
	api := newFakeAPI(t, overviewLists(), nil)
	if _, _, err := runCLI(t, api, "gates", "list", "--project", "nope"); err == nil || !strings.Contains(err.Error(), `"nope" not found`) {
		t.Errorf("want an error for an unknown project, got %v", err)
	}
}
