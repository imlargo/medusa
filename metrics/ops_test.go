package metrics_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/imlargo/medusa/metrics"
)

// metricName finds what looks like one of this package's metrics in a
// PromQL expression.
var metricName = regexp.MustCompile(`\b(?:http|jobs)_[a-z_]+\b`)

// The dashboards and the alert rules in ops/ read the metrics this package
// exports, by name. A metric renamed here, or a typo there, would leave a
// panel empty or an alert that never fires, and nothing else would say so.
func TestTheDashboardsAndAlertsReadMetricsThatExist(t *testing.T) {
	exported := exportedNames(t)

	files, err := filepath.Glob("../ops/*/*")
	if err != nil || len(files) == 0 {
		t.Fatalf("found no files in ops/: %v", err)
	}

	read := map[string]bool{}
	for _, file := range files {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(file, ".json") {
			var dashboard map[string]any
			if err := json.Unmarshal(content, &dashboard); err != nil {
				t.Errorf("%s is not valid JSON: %v", file, err)
				continue
			}
		}

		for _, name := range metricName.FindAllString(string(content), -1) {
			base := name
			for _, suffix := range []string{"_bucket", "_count", "_sum"} {
				if trimmed, found := strings.CutSuffix(name, suffix); found && exported[trimmed] {
					base = trimmed
				}
			}
			if !exported[base] {
				t.Errorf("%s reads %s, which this package does not export", file, name)
			}
			read[base] = true
		}
	}

	var unread []string
	for name := range exported {
		if !read[name] {
			unread = append(unread, name)
		}
	}
	slices.Sort(unread)
	if len(unread) != 0 {
		t.Errorf("no dashboard or alert reads %v: add a panel, or the metric has no use", unread)
	}
}

// exportedNames is the name of every metric NewHTTP and NewJobs register.
func exportedNames(t *testing.T) map[string]bool {
	t.Helper()

	registry := prometheus.NewRegistry()
	requests, err := metrics.NewHTTP(registry)
	if err != nil {
		t.Fatalf("NewHTTP() = %v", err)
	}
	jobs, err := metrics.NewJobs(registry, func(context.Context) ([]metrics.QueueStats, error) {
		return []metrics.QueueStats{{Queue: "default"}}, nil
	})
	if err != nil {
		t.Fatalf("NewJobs() = %v", err)
	}
	// A metric with labels is exported once it has a value.
	requests.RecordHTTPRequest("GET", "/", "200")
	requests.RecordHTTPDuration("GET", "/", "200", time.Millisecond)
	jobs.ObserveRun("default", "a.kind", time.Millisecond, time.Millisecond, nil)

	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("Gather() = %v", err)
	}
	names := make(map[string]bool, len(families))
	for _, family := range families {
		names[family.GetName()] = true
	}
	return names
}
