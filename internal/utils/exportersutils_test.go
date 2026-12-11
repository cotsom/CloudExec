package utils

import (
	"net/http"
	"strings"
	"testing"
)

func TestInspectExporterEndpoint(t *testing.T) {
	pprof := `<title>/debug/pprof/</title>Types of profiles available:<a href="cmdline">cmdline</a>Profile Descriptions`
	for _, tt := range []struct {
		name, path, body, kind, exporterType, cmdline string
		status                                        int
		pprofKnown, want                              bool
		requiredParam                                 string
	}{
		{name: "expvar argv", path: "/debug/vars", status: 200, body: `{"cmdline":["exporter","--password=example"]}`, kind: "Go expvar", cmdline: "exporter --password=example", want: true},
		{name: "expvar on debug root", path: "/debug", status: 200, body: `{"memstats":{"Alloc":0,"TotalAlloc":0,"Sys":0}}`, kind: "Go expvar", want: true},
		{name: "arbitrary JSON", path: "/debug/vars", status: 200, body: `{"status":"ok"}`},
		{name: "invalid argv", path: "/debug/vars", status: 200, body: `{"cmdline":[123,{"foo":"bar"}]}`},
		{name: "incomplete memstats", path: "/debug/vars", status: 200, body: `{"memstats":{"Alloc":1}}`},
		{name: "protected vars", path: "/debug/vars", status: 403, body: `{"cmdline":["exporter"]}`},
		{name: "pprof index", path: "/debug/pprof/", status: 200, body: pprof, kind: "Go pprof index", want: true},
		{name: "pprof no slash", path: "/debug/pprof", status: 200, body: pprof, kind: "Go pprof index", want: true},
		{name: "pprof title only", path: "/debug/pprof/", status: 200, body: `<title>/debug/pprof/</title>`},
		{name: "generic debug HTML", path: "/debug", status: 200, body: `<h1>Diagnostics</h1>`},
		{name: "cmdline NUL", path: "/debug/pprof/cmdline", status: 200, body: "exporter\x00--password=example", kind: "Go pprof cmdline", cmdline: "exporter --password=example", want: true},
		{name: "standalone argv needs corroboration", path: "/debug/pprof/cmdline", status: 200, body: "hello"},
		{name: "single argv with index", path: "/debug/pprof/cmdline", status: 200, body: "exporter", pprofKnown: true, kind: "Go pprof cmdline", cmdline: "exporter", want: true},
		{name: "compatibility cmdline JSON", path: "/debug/vars/cmdline", status: 200, body: `["exporter","--password=example"]`, kind: "cmdline JSON", cmdline: "exporter --password=example", want: true},
		{name: "compatibility HTML catchall", path: "/debug/vars/cmdline", status: 200, body: `<h1>Exporter</h1>`},
		{name: "compatibility generic JSON list", path: "/debug/vars/cmdline", status: 200, body: `["ok","ready"]`},
		{name: "metrics help only", path: "/metrics", status: 200, body: "# HELP go_goroutines Number of goroutines.\n# TYPE go_goroutines gauge\n"},
		{name: "generic metrics", path: "/metrics", status: 200, body: "# HELP go_goroutines Number of goroutines.\ngo_goroutines 2\n", kind: "Prometheus metrics", want: true},
		{name: "OpenMetrics exemplar", path: "/metrics/", status: 200, body: "# TYPE request_duration_seconds histogram\nrequest_duration_seconds_bucket{le=\"+Inf\",path=\"/a b\"} 3 # {trace_id=\"abc\"} 0.3 123.4\n# EOF\n", kind: "Prometheus metrics", want: true},
		{name: "escaped labels", path: "/metrics", status: 200, body: "# HELP sample Value.\nsample{label=\"quote\\\"and\\\\slash\"} -1.5e+02 12345\n", kind: "Prometheus metrics", want: true},
		{name: "non metric text", path: "/metrics", status: 200, body: "Everything is fine"},
		{name: "metadata inside HTML", path: "/metrics/", status: 200, body: "<html><pre>\n# HELP go_goroutines Goroutines.\ngo_goroutines 2\n</pre></html>"},
		{name: "build info in comment only", path: "/metrics", status: 200, body: "# HELP node_exporter_build_info Information.\n# TYPE node_exporter_build_info gauge\n# HELP go_goroutines Goroutines.\ngo_goroutines 2\n", kind: "Prometheus metrics", want: true},
		{name: "malformed metric value", path: "/metrics", status: 200, body: "# HELP node_exporter_build_info Information.\nnode_exporter_build_info not-a-number\n"},
		{name: "malformed labels", path: "/metrics", status: 200, body: "# HELP node_exporter_build_info Information.\nnode_exporter_build_info{broken} 1\n"},
		{name: "metrics on error", path: "/metrics", status: 500, body: "# HELP node_exporter_build_info Information.\nnode_exporter_build_info 1\n"},
		{name: "postgres route", path: "/probe", status: 400, body: "target is required\n", kind: "probe route", requiredParam: "target", want: true},
		{name: "elasticsearch route", path: "/probe", status: 400, body: "missing target parameter\n", kind: "probe route", requiredParam: "target", want: true},
		{name: "blackbox route", path: "/probe", status: 400, body: "Target parameter is missing\n", kind: "probe route", requiredParam: "target", want: true},
		{name: "blackbox missing default module", path: "/probe", status: 400, body: "Unknown module \"http_2xx\"\n", kind: "probe route", requiredParam: "module", want: true},
		{name: "redis route", path: "/scrape", status: 400, body: "'target' parameter must be specified\n", kind: "scrape route", requiredParam: "target", want: true},
		{name: "generic bad request", path: "/probe", status: 400, body: "bad request"},
		{name: "wrong route signature", path: "/debug", status: 400, body: "target is required"},
		{name: "missing target on 200", path: "/probe", status: 200, body: "target is required"},
		{name: "wrong slash route", path: "/probe/", status: 400, body: "target is required"},
		{name: "protected probe", path: "/probe", status: 401, body: "target is required"},
		{name: "PVE exporter metrics", path: "/metrics", status: 200, body: "# TYPE pve_collection_duration_seconds summary\npve_collection_duration_seconds_count{module=\"default\"} 0\npve_request_errors_total{module=\"default\"} 0\n", kind: "Prometheus metrics", exporterType: "Proxmox Exporter", want: true},
		{name: "backend down still exposes metrics", path: "/metrics", status: 200, body: "# HELP redis_up Redis availability.\nredis_up 0\n", kind: "Prometheus metrics", want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			info, ok := InspectExporterEndpoint(tt.path, tt.status, []byte(tt.body), tt.pprofKnown)
			if ok != tt.want {
				t.Fatalf("matched = %v, want %v: %+v", ok, tt.want, info)
			}
			if ok && (info.Kind != tt.kind || info.ExporterType != tt.exporterType || info.Cmdline != tt.cmdline || info.RequiredParam != tt.requiredParam) {
				t.Fatalf("unexpected endpoint info: %+v", info)
			}
		})
	}
	for _, tt := range []struct{ metric, want string }{
		{"node_exporter_build_info", "Node Exporter"},
		{"postgres_exporter_build_info", "Postgres Exporter"},
		{"redis_exporter_build_info", "Redis Exporter"},
		{"kafka_exporter_build_info", "Kafka Exporter"},
		{"elasticsearch_exporter_build_info", "Elasticsearch Exporter"},
		{"pgbouncer_exporter_build_info", "PgBouncer Exporter"},
		{"blackbox_exporter_build_info", "Blackbox Exporter"},
	} {
		t.Run(tt.metric, func(t *testing.T) {
			body := []byte("# TYPE " + tt.metric + " gauge\n" + tt.metric + "{version=\"test\"} 1\n")
			info, ok := InspectExporterEndpoint("/metrics", http.StatusOK, body, false)
			if !ok || info.ExporterType != tt.want {
				t.Fatalf("%s: matched=%v, info=%+v", tt.metric, ok, info)
			}
		})
	}
}

func TestParseExportersType(t *testing.T) {
	for _, tt := range []struct{ html, want string }{
		{"<header><h1>Node Exporter</h1></header>", "Node Exporter"},
		{"<h1>postgres_exporter</h1>", "postgres_exporter"},
		{"<title>Redis Exporter</title>", "Redis Exporter"},
		{"<h1>Welcome</h1><header><div><h1>Redis <span>Exporter</span></h1></div></header>", "Redis Exporter"},
		{"<header><h1></h1></header><title>Redis&#32;Exporter</title>", "Redis Exporter"},
		{"<header><h1>Login</h1></header><h1>Redis Exporter</h1>", ""},
		{"<h1>Login</h1>", ""},
		{"{}", ""},
		{"", ""},
	} {
		got, err := ParseExportersType(strings.NewReader(tt.html))
		if got != tt.want || (err != nil) != (tt.want == "") {
			t.Errorf("ParseExportersType(%q) = %q, %v; want %q", tt.html, got, err, tt.want)
		}
	}
}
