package utils

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"golang.org/x/net/html"
)

// Copyright 2026 oyama forked cotsom

type ExporterEndpointInfo struct {
	Kind          string
	ExporterType  string
	Cmdline       string
	RequiredParam string
}

const exporterMetricNumber = `(?:[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?|[+-]?Inf|NaN)`
const exporterMetricLabel = `[a-zA-Z_][a-zA-Z0-9_]*\s*=\s*"(?:\\[\\n"]|[^"\\\r\n])*"`

var exporterMetricSample = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{\s*(?:` + exporterMetricLabel + `(?:\s*,\s*` + exporterMetricLabel + `)*\s*,?)?\})?[ \t]+` + exporterMetricNumber + `(?:[ \t]+` + exporterMetricNumber + `)?(?:[ \t]+#[ \t]+\{[^\r\n]*\}[ \t]+` + exporterMetricNumber + `(?:[ \t]+` + exporterMetricNumber + `)?)?[ \t]*$`)
var exporterMetricMetadata = regexp.MustCompile(`^# (?:HELP|TYPE|UNIT) [a-zA-Z_:][a-zA-Z0-9_:]*[ \t]+`)

var exporterBuildInfoTypes = map[string]string{
	"node_exporter_build_info":          "Node Exporter",
	"postgres_exporter_build_info":      "Postgres Exporter",
	"redis_exporter_build_info":         "Redis Exporter",
	"kafka_exporter_build_info":         "Kafka Exporter",
	"elasticsearch_exporter_build_info": "Elasticsearch Exporter",
	"pgbouncer_exporter_build_info":     "PgBouncer Exporter",
	"blackbox_exporter_build_info":      "Blackbox Exporter",
}

// Match formats rather than status codes: exporter landing pages often catch
// unknown paths and return HTML with a successful status.
func InspectExporterEndpoint(endpoint string, status int, body []byte, pprofKnown bool) (ExporterEndpointInfo, bool) {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return ExporterEndpointInfo{}, false
	}
	if status == http.StatusBadRequest {
		switch endpoint {
		case "/probe":
			if text == "target is required" || text == "missing target parameter" || text == "Target parameter is missing" {
				return ExporterEndpointInfo{Kind: "probe route", RequiredParam: "target"}, true
			}
			if text == `Unknown module "http_2xx"` {
				return ExporterEndpointInfo{Kind: "probe route", RequiredParam: "module"}, true
			}
		case "/scrape":
			if text == "'target' parameter must be specified" {
				return ExporterEndpointInfo{Kind: "scrape route", RequiredParam: "target"}, true
			}
		}
	}
	if status != http.StatusOK {
		return ExporterEndpointInfo{}, false
	}
	switch strings.TrimSuffix(endpoint, "/") {
	case "/metrics":
		exporterType, ok := matchExporterMetrics(text)
		return ExporterEndpointInfo{Kind: "Prometheus metrics", ExporterType: exporterType}, ok
	case "/debug", "/debug/vars":
		data, err := UnmarshallJsonString(text)
		if err == nil && isExporterExpvar(data) {
			cmdline, _ := ExportersExtractCmdline(data)
			return ExporterEndpointInfo{Kind: "Go expvar", Cmdline: cmdline}, true
		}
		if endpoint != "/debug" {
			break
		}
		fallthrough
	case "/debug/pprof":
		if strings.Contains(text, "/debug/pprof/") && strings.Contains(text, "Types of profiles available:") && strings.Contains(text, "Profile Descriptions") {
			return ExporterEndpointInfo{Kind: "Go pprof index"}, true
		}
	case "/debug/vars/cmdline", "/debug/pprof/cmdline":
		// A proxy may expose the JSON cmdline field through a separate route.
		if endpoint == "/debug/vars/cmdline" {
			var args []string
			if json.Unmarshal(body, &args) == nil && isExporterArgv(args) {
				cmdline := strings.TrimSpace(strings.Join(args, " "))
				if cmdline != "" {
					return ExporterEndpointInfo{Kind: "cmdline JSON", Cmdline: cmdline}, true
				}
			}
		}
		// Without NUL separators a single argv value needs corroboration from
		// the pprof index. Arbitrary text or a login page is not a cmdline.
		if (strings.ContainsRune(text, '\x00') || pprofKnown) && !strings.ContainsAny(text, "\r\n") && !strings.HasPrefix(text, "<") && !strings.HasPrefix(text, "{") && !strings.HasPrefix(text, "[") {
			cmdline := strings.TrimSpace(strings.ReplaceAll(text, "\x00", " "))
			if cmdline != "" {
				return ExporterEndpointInfo{Kind: "Go pprof cmdline", Cmdline: cmdline}, true
			}
		}
	}
	return ExporterEndpointInfo{}, false
}

func isExporterArgv(args []string) bool {
	if len(args) == 0 || strings.TrimSpace(args[0]) == "" {
		return false
	}
	if strings.ContainsAny(args[0], `/\`) || strings.Contains(strings.ToLower(args[0]), "exporter") {
		return true
	}
	for _, arg := range args[1:] {
		if strings.HasPrefix(arg, "-") {
			return true
		}
	}
	return false
}

func isExporterExpvar(data map[string]interface{}) bool {
	switch cmdline := data["cmdline"].(type) {
	case string:
		if strings.TrimSpace(cmdline) != "" {
			return true
		}
	case []interface{}:
		if len(cmdline) > 0 {
			valid := true
			for _, arg := range cmdline {
				if _, ok := arg.(string); !ok {
					valid = false
				}
			}
			if valid {
				return true
			}
		}
	}
	memstats, ok := data["memstats"].(map[string]interface{})
	if !ok {
		return false
	}
	for _, key := range []string{"Alloc", "TotalAlloc", "Sys"} {
		if _, ok := memstats[key].(float64); !ok {
			return false
		}
	}
	return true
}

func matchExporterMetrics(text string) (string, bool) {
	if strings.HasPrefix(text, "<") {
		return "", false
	}
	var metadata, sample, pveDuration, pveErrors bool
	exporterType := ""
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			metadata = metadata || exporterMetricMetadata.MatchString(line)
			continue
		}
		match := exporterMetricSample.FindStringSubmatch(line)
		if len(match) == 0 {
			continue
		}
		sample = true
		if name, ok := exporterBuildInfoTypes[match[1]]; ok && exporterType == "" {
			exporterType = name
		}
		pveDuration = pveDuration || match[1] == "pve_collection_duration_seconds_count"
		pveErrors = pveErrors || match[1] == "pve_request_errors_total"
	}
	if exporterType == "" && pveDuration && pveErrors {
		exporterType = "Proxmox Exporter"
	}
	return exporterType, sample && (metadata || exporterType != "")
}

func ParseExportersType(body io.Reader) (string, error) {
	doc, err := html.Parse(body)
	if err != nil {
		return "", fmt.Errorf("не удалось распарсить HTML: %w", err)
	}

	var headerHeading, heading, pageTitle *html.Node
	var walk func(*html.Node, bool)
	walk = func(node *html.Node, inHeader bool) {
		if node.Type == html.ElementNode {
			inHeader = inHeader || node.Data == "header"
			if node.Data == "h1" {
				if heading == nil {
					heading = node
				}
				if inHeader && headerHeading == nil {
					headerHeading = node
				}
			}
			if node.Data == "title" && pageTitle == nil {
				pageTitle = node
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child, inHeader)
		}
	}
	walk(doc, false)

	title := ""
	for _, node := range []*html.Node{headerHeading, heading, pageTitle} {
		if node == nil {
			continue
		}
		title = strings.TrimSpace(exporterHTMLText(node))
		if title != "" {
			break
		}
	}
	if !strings.Contains(strings.ToLower(title), "exporter") {
		return "", fmt.Errorf("page does not identify an exporter")
	}

	return title, nil
}

func exporterHTMLText(node *html.Node) string {
	var text strings.Builder
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.TextNode {
			text.WriteString(node.Data)
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(node)
	return text.String()
}

func UnmarshallJsonString(jsonString string) (map[string]interface{}, error) {
	if jsonString == "" {
		return nil, fmt.Errorf("json string is empty")
	}

	jsonString = strings.TrimSpace(jsonString)
	if jsonString == "" {
		return nil, fmt.Errorf("json string is empty after trim")
	}

	var result map[string]interface{}

	if err := json.Unmarshal([]byte(jsonString), &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal JSON: %w", err)
	}

	if result == nil {
		return nil, fmt.Errorf("JSON root is not an object (got null or array/primitive)")
	}

	return result, nil
}

func ExportersExtractCmdline(data map[string]interface{}) (string, bool) {
	if data == nil {
		return "", false
	}

	cmdlineIface, ok := data["cmdline"]
	if !ok || cmdlineIface == nil {
		return "", false
	}

	switch v := cmdlineIface.(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			return v, true
		}
	case []interface{}:
		var sb strings.Builder
		for _, arg := range v {
			if arg != nil {
				sb.WriteString(fmt.Sprintf("%v ", arg))
			}
		}
		result := strings.TrimSpace(sb.String())
		if result != "" {
			return result, true
		}
	default:
		s := fmt.Sprintf("%v", v)
		if strings.TrimSpace(s) != "" {
			return s, true
		}
	}

	return "", false
}
