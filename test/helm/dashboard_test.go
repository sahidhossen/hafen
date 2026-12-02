/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package helm_test checks the files the Helm chart ships.
package helm_test

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/sahidhossen/hafen/internal/modelmetrics"
	"github.com/sahidhossen/hafen/internal/router"
)

const dashboardPath = "../../charts/hafen/files/dashboards/hafen.json"

type datasource struct {
	Type string `json:"type"`
	UID  string `json:"uid"`
}

type target struct {
	Datasource *datasource `json:"datasource"`
	Expr       string      `json:"expr"`
}

type panel struct {
	ID         int         `json:"id"`
	Type       string      `json:"type"`
	Title      string      `json:"title"`
	Repeat     string      `json:"repeat"`
	Datasource *datasource `json:"datasource"`
	Targets    []target    `json:"targets"`
	Panels     []panel     `json:"panels"`
}

type variable struct {
	Name       string      `json:"name"`
	Type       string      `json:"type"`
	Query      any         `json:"query"`
	Datasource *datasource `json:"datasource"`
	Multi      bool        `json:"multi"`
	IncludeAll bool        `json:"includeAll"`
}

type dashboard struct {
	ID            *int    `json:"id"`
	UID           string  `json:"uid"`
	SchemaVersion int     `json:"schemaVersion"`
	Panels        []panel `json:"panels"`
	Templating    struct {
		List []variable `json:"list"`
	} `json:"templating"`
}

func loadDashboard(t *testing.T) dashboard {
	t.Helper()
	raw, err := os.ReadFile(dashboardPath)
	if err != nil {
		t.Fatalf("read dashboard: %v", err)
	}
	var d dashboard
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("parse dashboard: %v", err)
	}
	return d
}

// allPanels flattens collapsed rows, which keep their panels inside the row.
func allPanels(ps []panel) []panel {
	out := make([]panel, 0, len(ps))
	for _, p := range ps {
		out = append(out, p)
		out = append(out, allPanels(p.Panels)...)
	}
	return out
}

func usesDatasourceVar(ds *datasource) bool {
	return ds != nil && ds.Type == "prometheus" && ds.UID == "${datasource}"
}

func TestDashboardMetadata(t *testing.T) {
	d := loadDashboard(t)
	if d.ID != nil {
		t.Errorf("dashboard has an id %d; Grafana assigns it on import", *d.ID)
	}
	if d.UID != "hafen-models" {
		t.Errorf("uid = %q, want the stable hafen-models", d.UID)
	}
	if d.SchemaVersion < 36 {
		t.Errorf("schemaVersion = %d, want at least 36 for Grafana 10", d.SchemaVersion)
	}
}

func TestDashboardVariables(t *testing.T) {
	d := loadDashboard(t)
	vars := map[string]variable{}
	for _, v := range d.Templating.List {
		vars[v.Name] = v
	}
	ds, ok := vars["datasource"]
	if !ok || ds.Type != "datasource" || ds.Query != "prometheus" {
		t.Errorf("datasource variable = %+v, want a prometheus datasource variable", ds)
	}
	for _, name := range []string{"namespace", "model"} {
		v, ok := vars[name]
		if !ok {
			t.Errorf("variable %s missing", name)
			continue
		}
		if v.Type != "query" || !v.Multi || !v.IncludeAll || !usesDatasourceVar(v.Datasource) {
			t.Errorf("variable %s = %+v, want a multi query with All on ${datasource}", name, v)
		}
		q, _ := json.Marshal(v.Query)
		if !strings.Contains(string(q), "label_values(") {
			t.Errorf("variable %s query %s does not use label_values", name, q)
		}
	}
}

func TestDashboardRepeatsRowPerModel(t *testing.T) {
	d := loadDashboard(t)
	var rows []panel
	for _, p := range d.Panels {
		if p.Type == "row" {
			rows = append(rows, p)
		}
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want one row repeated per model", len(rows))
	}
	if rows[0].Repeat != "model" {
		t.Errorf("row repeat = %q, want model", rows[0].Repeat)
	}
}

func TestDashboardPanelsUseDatasourceVariable(t *testing.T) {
	d := loadDashboard(t)
	ids := map[int]string{}
	for _, p := range allPanels(d.Panels) {
		if other, dup := ids[p.ID]; dup {
			t.Errorf("panels %q and %q share id %d", other, p.Title, p.ID)
		}
		ids[p.ID] = p.Title
		if p.Type == "row" {
			continue
		}
		if !usesDatasourceVar(p.Datasource) {
			t.Errorf("panel %q datasource = %+v, want ${datasource}", p.Title, p.Datasource)
		}
		if len(p.Targets) == 0 {
			t.Errorf("panel %q has no queries", p.Title)
		}
		for _, tg := range p.Targets {
			if !usesDatasourceVar(tg.Datasource) {
				t.Errorf("panel %q query %q datasource = %+v, want ${datasource}", p.Title, tg.Expr, tg.Datasource)
			}
		}
	}
}

var metricName = regexp.MustCompile(`\bhafen_[a-z0-9_]+`)

// counterSuffix is stripped so a query on a histogram's series still
// matches the metric name the code registers.
var counterSuffix = regexp.MustCompile(`_(bucket|sum|count)$`)

func TestDashboardQueriesUseExportedMetrics(t *testing.T) {
	known := map[string]bool{}
	for _, n := range []string{
		modelmetrics.MetricDesiredReplicas,
		modelmetrics.MetricReadyReplicas,
		modelmetrics.MetricWaitingRequests,
		modelmetrics.MetricKVCacheUsage,
		modelmetrics.MetricGenerationTokensPerSecond,
		modelmetrics.MetricTimeToFirstToken,
		modelmetrics.MetricErrorRatio,
		modelmetrics.MetricColdStart,
		modelmetrics.MetricCostPerHour,
		modelmetrics.MetricCostPerMillionTokens,
		router.MetricPendingRequests,
		router.MetricRequestsTotal,
		router.MetricInFlightRequests,
		router.MetricTimeToFirstToken,
		router.MetricRequestErrorsTotal,
		router.MetricVersionFallbacksTotal,
	} {
		known[n] = true
	}

	d := loadDashboard(t)
	exprs := []string{}
	for _, p := range allPanels(d.Panels) {
		for _, tg := range p.Targets {
			exprs = append(exprs, tg.Expr)
		}
	}
	for _, v := range d.Templating.List {
		if v.Type == "query" {
			q, _ := json.Marshal(v.Query)
			exprs = append(exprs, string(q))
		}
	}

	used := map[string]bool{}
	for _, e := range exprs {
		names := metricName.FindAllString(e, -1)
		if len(names) == 0 {
			t.Errorf("query %q reads no hafen metric", e)
		}
		for _, n := range names {
			n = counterSuffix.ReplaceAllString(n, "")
			used[n] = true
			if !known[n] {
				t.Errorf("query %q reads %s, which neither the operator nor the router exports", e, n)
			}
		}
	}
	for _, n := range []string{
		modelmetrics.MetricDesiredReplicas, modelmetrics.MetricReadyReplicas,
		modelmetrics.MetricWaitingRequests, modelmetrics.MetricKVCacheUsage,
		modelmetrics.MetricGenerationTokensPerSecond, modelmetrics.MetricTimeToFirstToken,
		modelmetrics.MetricErrorRatio, modelmetrics.MetricColdStart,
		modelmetrics.MetricCostPerHour, modelmetrics.MetricCostPerMillionTokens,
		router.MetricRequestsTotal, router.MetricInFlightRequests,
	} {
		if !used[n] {
			t.Errorf("no panel shows %s", n)
		}
	}
}
