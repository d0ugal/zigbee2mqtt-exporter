package metrics

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// metricNameRe matches metric names declared as `Name: "zigbee2mqtt_..."`.
var metricNameRe = regexp.MustCompile(`Name:\s+"(zigbee2mqtt_[a-z0-9_]+)"`)

// TestReadmeDocumentsAllMetrics fails when a metric is declared in the code
// but missing from the README.
func TestReadmeDocumentsAllMetrics(t *testing.T) {
	readme, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}

	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}

	found := 0

	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}

		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}

		for _, m := range metricNameRe.FindAllStringSubmatch(string(src), -1) {
			found++

			if !strings.Contains(string(readme), "`"+m[1]) {
				t.Errorf("metric %s is declared in %s but not documented in README.md", m[1], f)
			}
		}
	}

	if found == 0 {
		t.Fatal("no metrics found in source; the pattern is out of date")
	}
}

// TestExampleDashboardIsPortable checks the shipped dashboard is valid JSON
// and has no hardcoded data source or instance-specific identifiers.
func TestExampleDashboardIsPortable(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "dashboards", "zigbee2mqtt-exporter.json"))
	if err != nil {
		t.Fatal(err)
	}

	var dash struct {
		ID         *int `json:"id"`
		Templating struct {
			List []struct {
				Name    string         `json:"name"`
				Current map[string]any `json:"current"`
			} `json:"list"`
		} `json:"templating"`
	}

	if err := json.Unmarshal(raw, &dash); err != nil {
		t.Fatalf("dashboard is not valid JSON: %v", err)
	}

	if dash.ID != nil {
		t.Error("dashboard id must be null so it imports cleanly")
	}

	for _, v := range dash.Templating.List {
		if v.Name == "datasource" && len(v.Current) != 0 {
			t.Error("datasource variable must not pin a data source uid")
		}
	}

	if regexp.MustCompile(`"uid":\s*"P[A-F0-9]{15}"`).Match(raw) {
		t.Error("dashboard references a hardcoded data source uid")
	}
}
