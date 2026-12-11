package cmd

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cotsom/CloudExec/internal/utils"
	"github.com/spf13/cobra"
)

type exporterTestTransport func(*http.Request) (*http.Response, error)

func (f exporterTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func exporterTestResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

const exporterTestPprofIndex = `<html><head><title>/debug/pprof/</title></head><body>Types of profiles available:<a href="cmdline">cmdline</a><h2>Profile Descriptions</h2></body></html>`

const exporterTestMetrics = "# HELP node_exporter_build_info Exporter build information.\n# TYPE node_exporter_build_info gauge\nnode_exporter_build_info{version=\"test\"} 1\n"

func TestExporterDebugEndpoints(t *testing.T) {
	for _, tt := range []struct {
		name       string
		vars       string
		varsStatus int
		cmdline    string
		wantSecret string
		wantVars   bool
	}{
		{"vars argv", `{"cmdline":["exporter","--password=example"]}`, 200, "exporter", "--password=example", true},
		{"pprof fallback", `not found`, 404, "exporter\x00--password\x00example", "--password example", false},
		{"vars outside cmdline", `{"memstats":{"Alloc":1,"TotalAlloc":2,"Sys":3},"db":"postgres://demo:example@localhost/db"}`, 200, "exporter", "postgres://demo:example@localhost/db", true},
		{"malformed vars", `<html>not JSON</html>`, 200, "exporter", "", false},
		{"unauthorized vars", `{"cmdline":["--password=example"]}`, 401, "exporter", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var paths []string
			var reports []string
			s := exporterScanner{
				client: &http.Client{Transport: exporterTestTransport(func(r *http.Request) (*http.Response, error) {
					paths = append(paths, r.URL.Path)
					switch r.URL.Path {
					case "":
						return exporterTestResponse(200, "<h1>Node Exporter</h1>"), nil
					case "/debug/vars":
						return exporterTestResponse(tt.varsStatus, tt.vars), nil
					case "/debug/pprof/cmdline":
						return exporterTestResponse(200, tt.cmdline), nil
					case "/debug/pprof/":
						return exporterTestResponse(200, exporterTestPprofIndex), nil
					case "/metrics":
						return exporterTestResponse(200, exporterTestMetrics), nil
					default:
						return exporterTestResponse(404, "not found"), nil
					}
				})},
				report: func(_ utils.Color, message string) { reports = append(reports, message) },
			}
			s.checkPort(context.Background(), "http://example.test:9100")
			wantPaths := []string{"/debug/vars", "/debug/vars/cmdline", "/debug", "/debug/pprof/", "/debug/pprof/cmdline", "/probe", "/scrape", "/metrics", ""}
			if strings.Join(paths, "|") != strings.Join(wantPaths, "|") {
				t.Fatalf("requested %v, want %v; HTML must be last and confirmed slash aliases checked once", paths, wantPaths)
			}
			output := strings.Join(reports, "\n")
			if got := strings.Contains(output, "/debug/vars - found"); got != tt.wantVars {
				t.Errorf("vars found = %v, want %v: %s", got, tt.wantVars, output)
			}
			if tt.wantSecret != "" && !strings.Contains(output, "secret: "+tt.wantSecret) {
				t.Errorf("missing secret %q in %s", tt.wantSecret, output)
			}
			if tt.wantSecret == "" && strings.Contains(output, "secret:") {
				t.Errorf("unexpected secret: %s", output)
			}
		})
	}
}

func TestExporterEndpointsDoNotRequireHTML(t *testing.T) {
	for _, root := range []struct {
		name, body string
		status     int
		err        error
	}{
		{name: "missing root", status: 404, body: "not found"},
		{name: "protected root", status: 401, body: "login required"},
		{name: "non HTML root", status: 200, body: "healthy"},
		{name: "root error", err: io.ErrUnexpectedEOF},
	} {
		t.Run(root.name, func(t *testing.T) {
			var paths, reports []string
			s := exporterScanner{
				client: &http.Client{Transport: exporterTestTransport(func(r *http.Request) (*http.Response, error) {
					paths = append(paths, r.URL.Path)
					switch r.URL.Path {
					case "":
						if root.err != nil {
							return nil, root.err
						}
						return exporterTestResponse(root.status, root.body), nil
					case "/debug/vars":
						return exporterTestResponse(200, `{"cmdline":["exporter","--password=example"]}`), nil
					case "/metrics":
						return exporterTestResponse(200, exporterTestMetrics), nil
					default:
						return exporterTestResponse(404, "not found"), nil
					}
				})},
				report: func(_ utils.Color, message string) { reports = append(reports, message) },
			}
			s.checkPort(context.Background(), "http://example.test:9100")
			output := strings.Join(reports, "\n")
			for _, want := range []string{"/debug/vars - found", "secret: --password=example", "/metrics - found", "detected Node Exporter (metrics)"} {
				if !strings.Contains(output, want) {
					t.Errorf("missing %q: %s", want, output)
				}
			}
			if paths[0] == "" || paths[len(paths)-1] != "" {
				t.Fatalf("HTML must be optional and requested last: %v", paths)
			}
		})
	}
}

func TestExporterDebugAndProbeRoutesAreIndependent(t *testing.T) {
	var reports []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			t.Errorf("detection must not supply a target: %s", r.URL)
		}
		switch r.URL.Path {
		case "/debug":
			io.WriteString(w, "<h1>Diagnostics</h1>")
		case "/debug/vars":
			http.Error(w, "forbidden", http.StatusForbidden)
		case "/debug/vars/cmdline":
			io.WriteString(w, `["exporter","--password=example"]`)
		case "/probe":
			http.Error(w, "target is required", http.StatusBadRequest)
		case "/scrape":
			http.Error(w, "'target' parameter must be specified", http.StatusBadRequest)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s := exporterScanner{
		client: server.Client(),
		report: func(_ utils.Color, message string) { reports = append(reports, message) },
	}
	s.checkPort(context.Background(), server.URL)
	output := strings.Join(reports, "\n")
	for _, want := range []string{
		"/debug - HTTP 200 (unrecognized debug response",
		"/debug/vars - access denied (HTTP 403",
		"/debug/vars/cmdline - found (cmdline JSON)",
		"secret: --password=example",
		"/probe - probe route detected (HTTP 400; target required",
		"/scrape - scrape route detected (HTTP 400; target required",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %q: %s", want, output)
		}
	}
	for _, bad := range []string{"/debug/vars - found", "potential relay", "relay confirmed", "detected Postgres Exporter"} {
		if strings.Contains(output, bad) {
			t.Errorf("false claim %q: %s", bad, output)
		}
	}
}

func TestExporterDebugRootDoesNotImplyVars(t *testing.T) {
	var reports []string
	s := exporterScanner{
		client: &http.Client{Transport: exporterTestTransport(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/debug":
				return exporterTestResponse(200, `{"cmdline":["exporter","--password=example"]}`), nil
			case "/debug/vars":
				return exporterTestResponse(403, "forbidden"), nil
			default:
				return exporterTestResponse(404, "not found"), nil
			}
		})},
		report: func(_ utils.Color, message string) { reports = append(reports, message) },
	}
	s.checkPort(context.Background(), "http://example.test:9100")
	output := strings.Join(reports, "\n")
	if !strings.Contains(output, "/debug - found (Go expvar)") || !strings.Contains(output, "/debug/vars - access denied") || strings.Contains(output, "/debug/vars - found") {
		t.Fatalf("debug and vars availability must remain independent: %s", output)
	}
}

func TestExporterCatchAllAndRedirectsDoNotConfirmEndpoints(t *testing.T) {
	for _, redirect := range []bool{false, true} {
		var reports []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if redirect && r.URL.Path != "/" {
				http.Redirect(w, r, "/", http.StatusFound)
				return
			}
			io.WriteString(w, "<html><h1>Node Exporter</h1><a href='/metrics'>Metrics</a></html>")
		}))
		s := exporterScanner{client: server.Client(), report: func(_ utils.Color, message string) { reports = append(reports, message) }}
		s.checkPort(context.Background(), server.URL)
		server.Close()
		output := strings.Join(reports, "\n")
		if strings.Contains(output, " - found") || strings.Contains(output, "route detected") || strings.Contains(output, "secret:") {
			t.Fatalf("catch-all HTML confirmed endpoints (redirect=%v): %s", redirect, output)
		}
		if !strings.Contains(output, "HTML hint: Node Exporter") {
			t.Fatalf("missing additional HTML hint: %s", output)
		}
	}
}

func TestExporterMetricsSlashFallback(t *testing.T) {
	var reports []string
	var canonical, fallback atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			canonical.Add(1)
			http.NotFound(w, r)
		case "/metrics/":
			fallback.Add(1)
			io.WriteString(w, exporterTestMetrics)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s := exporterScanner{client: server.Client(), report: func(_ utils.Color, message string) { reports = append(reports, message) }}
	s.checkPort(context.Background(), server.URL)
	if canonical.Load() != 1 || fallback.Load() != 1 || !strings.Contains(strings.Join(reports, "\n"), "/metrics/ - found (Prometheus metrics)") {
		t.Fatalf("metrics fallback was not detected: %v", reports)
	}
}

func TestExporterDialFailureStopsPort(t *testing.T) {
	requests := 0
	s := exporterScanner{
		client: &http.Client{Transport: exporterTestTransport(func(*http.Request) (*http.Response, error) {
			requests++
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
		})},
		report: func(utils.Color, string) { t.Fatal("closed port must not produce findings") },
	}
	s.checkPort(context.Background(), "http://example.test:9100")
	if requests != 1 {
		t.Fatalf("closed port received %d requests, want one", requests)
	}
}

func TestExporterRequestFailuresAreSilentAndDoNotHideFindings(t *testing.T) {
	for _, requestErr := range []error{io.EOF, io.ErrUnexpectedEOF, context.DeadlineExceeded, errors.New("connection reset by peer")} {
		t.Run(requestErr.Error(), func(t *testing.T) {
			var reports []string
			s := exporterScanner{
				client: &http.Client{Transport: exporterTestTransport(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/debug/vars":
						return nil, requestErr
					case "/metrics":
						return exporterTestResponse(200, exporterTestMetrics), nil
					default:
						return exporterTestResponse(404, "not found"), nil
					}
				})},
				report: func(_ utils.Color, message string) { reports = append(reports, message) },
			}
			s.checkPort(context.Background(), "http://example.test:9100")
			if len(reports) != 2 || !strings.Contains(reports[0], "/metrics - found") || !strings.Contains(reports[1], "detected Node Exporter") {
				t.Fatalf("expected only findings after a failed request, got %v", reports)
			}
		})
	}
}

func TestExporterGlobalConcurrencyAndFailureRecovery(t *testing.T) {
	var active, peak, roots atomic.Int32
	var mu sync.Mutex
	seen := make(map[string]bool)
	s := exporterScanner{
		client: &http.Client{Transport: exporterTestTransport(func(r *http.Request) (*http.Response, error) {
			n := active.Add(1)
			defer active.Add(-1)
			for old := peak.Load(); n > old; old = peak.Load() {
				if peak.CompareAndSwap(old, n) {
					break
				}
			}
			time.Sleep(time.Millisecond)
			mu.Lock()
			seen[r.URL.String()] = true
			mu.Unlock()
			if r.URL.Path == "" {
				roots.Add(1)
				return exporterTestResponse(200, "<h1>Redis Exporter</h1>"), nil
			}
			if r.URL.Path == "/debug/vars" {
				return nil, errors.New("connection reset")
			}
			return exporterTestResponse(404, "missing"), nil
		})},
		report: func(utils.Color, string) {},
	}
	if err := s.scan(context.Background(), []string{"one.test", "two.test", "three.test", " ", " ::1 "}, 3, 9100, 9104); err != nil {
		t.Fatal(err)
	}
	if peak.Load() > 3 || peak.Load() < 2 {
		t.Fatalf("maximum concurrent requests = %d, want 2..3", peak.Load())
	}
	if roots.Load() != 20 || len(seen) != 20*(len(ExporterEndpoints)+1) {
		t.Fatalf("scan lost jobs after request failures: roots=%d, URLs=%d", roots.Load(), len(seen))
	}
	if !seen["http://[::1]:9100/debug/pprof/"] {
		t.Fatal("IPv6 address was not formatted correctly")
	}
}

func TestExporterTimeoutContinuesToNextEndpoint(t *testing.T) {
	var cmdlineCalled atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			io.WriteString(w, "<h1>Node Exporter</h1>")
		case "/debug/vars":
			<-r.Context().Done()
		case "/debug/pprof/cmdline":
			cmdlineCalled.Store(true)
			io.WriteString(w, "exporter\x00--password=example")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s := exporterScanner{client: &http.Client{Timeout: 100 * time.Millisecond}, report: func(utils.Color, string) {}}
	s.checkPort(context.Background(), server.URL)
	if !cmdlineCalled.Load() {
		t.Fatal("timeout in vars prevented checking cmdline")
	}
}

func TestExporterScanCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	s := exporterScanner{
		client: &http.Client{Transport: exporterTestTransport(func(r *http.Request) (*http.Response, error) {
			close(started)
			<-r.Context().Done()
			return nil, r.Context().Err()
		})},
		report: func(utils.Color, string) {},
	}
	done := make(chan error, 1)
	go func() { done <- s.scan(ctx, []string{"example.test"}, 1, 9100, 9999) }()
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("scan error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled scan did not stop its workers")
	}
}

type exporterTestBody struct {
	io.Reader
	closed bool
}

func (b *exporterTestBody) Close() error { b.closed = true; return nil }

type exporterErrorReader struct{}

func (exporterErrorReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestExporterFetchClosesBodies(t *testing.T) {
	for _, tt := range []struct {
		name    string
		status  int
		reader  io.Reader
		wantErr bool
	}{
		{"success", 200, strings.NewReader("ok"), false},
		{"HTTP error", 500, strings.NewReader("error"), false},
		{"read error", 200, exporterErrorReader{}, true},
		{"oversized", 200, strings.NewReader(strings.Repeat("x", maxExporterBodySize+1)), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := &exporterTestBody{Reader: tt.reader}
			s := exporterScanner{client: &http.Client{Transport: exporterTestTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: tt.status, Body: body, Header: make(http.Header)}, nil
			})}}
			_, _, err := s.fetch(context.Background(), "http://example.test")
			if (err != nil) != tt.wantErr || !body.closed {
				t.Fatalf("fetch error=%v, body closed=%v", err, body.closed)
			}
		})
	}
}

func TestExportersOptions(t *testing.T) {
	for _, tt := range []struct{ threads, timeout string }{
		{"0", "2"}, {"-1", "2"}, {"bad", "2"}, {"1", "0"}, {"1", "-2"}, {"1", "bad"}, {"1", "999999999999999999999999"},
	} {
		if _, _, err := exportersOptions(map[string]string{"threads": tt.threads, "timeout": tt.timeout}); err == nil {
			t.Errorf("accepted invalid options: %+v", tt)
		}
	}
	threads, timeout, err := exportersOptions(map[string]string{"threads": "3", "timeout": "5"})
	if err != nil || threads != 3 || timeout != 5*time.Second {
		t.Fatalf("options = %d, %s, %v", threads, timeout, err)
	}
}

func TestParseExportersPorts(t *testing.T) {
	for _, tt := range []struct {
		value       string
		first, last int
	}{
		{"", ExportersPortBegin, ExportersPortEnd},
		{"9100", 9100, 9100},
		{"9100-9200", 9100, 9200},
		{"9100-9100", 9100, 9100},
		{"1", 1, 1},
		{"65535", 65535, 65535},
		{"1-65535", 1, 65535},
		{" 9100-9200 ", 9100, 9200},
	} {
		t.Run(tt.value, func(t *testing.T) {
			first, last, err := parseExportersPorts(tt.value)
			if err != nil || first != tt.first || last != tt.last {
				t.Fatalf("parseExportersPorts(%q) = %d, %d, %v; want %d, %d", tt.value, first, last, err, tt.first, tt.last)
			}
		})
	}
	for _, value := range []string{
		"0", "-1", "65536", "bad", "9100,9200", "9100-", "-9200",
		"9200-9100", "0-9200", "9100-65536", "9100-bad", "bad-9200",
		"9100-9200-9300", "999999999999999999999999",
	} {
		t.Run(value, func(t *testing.T) {
			if _, _, err := parseExportersPorts(value); err == nil {
				t.Fatalf("accepted invalid ports %q", value)
			}
		})
	}
}

func TestExporterRelayRecognizesExporterTitle(t *testing.T) {
	var requested string
	s := exporterScanner{
		client: &http.Client{Transport: exporterTestTransport(func(r *http.Request) (*http.Response, error) {
			requested = r.URL.RequestURI()
			return exporterTestResponse(400, "target is required"), nil
		})},
		report: func(utils.Color, string) {},
	}
	s.checkRelay(context.Background(), "http://example.test:9187", "Prometheus PostgreSQL Exporter")
	if requested != "/probe" {
		t.Fatalf("relay request = %q", requested)
	}
}

func TestExporterRelayDoesNotProbeDefaultBackendOrHTML(t *testing.T) {
	requests := 0
	s := exporterScanner{
		client: &http.Client{Transport: exporterTestTransport(func(r *http.Request) (*http.Response, error) {
			requests++
			if r.URL.RawQuery != "" {
				t.Errorf("unexpected target parameter: %s", r.URL)
			}
			return exporterTestResponse(200, "<h1>Exporter</h1>"), nil
		})},
		report: func(utils.Color, string) { t.Fatal("HTML must not confirm a relay route") },
	}
	s.checkRelay(context.Background(), "http://example.test:9221", "Proxmox Exporter")
	if requests != 0 {
		t.Fatal("PVE route can start collection with a default target")
	}
	s.checkRelay(context.Background(), "http://example.test:9187", "Postgres Exporter")
	if requests != 1 {
		t.Fatal("expected a single no-target route check")
	}
}

// A scan with more targets than workers must finish without any findings.
func TestExportersCommandCompletesWithNoExporters(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			requests.Add(1)
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	host, portString, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(t.TempDir(), "targets.txt")
	if err := os.WriteFile(targetFile, []byte(strings.Repeat(host+"\n", 3)), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := &cobra.Command{}
	cmd.Flags().Int("threads", 1, "")
	cmd.Flags().String("timeout", "1", "")
	cmd.Flags().String("inputlist", targetFile, "")
	cmd.Flags().String("port", portString, "")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd.SetContext(ctx)
	done := make(chan error, 1)
	go func() { done <- runExporters(cmd, nil) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
		if got := requests.Load(); got != 3 {
			t.Fatalf("requests to selected port = %d, want 3", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("exporters command deadlocked after workers returned without findings")
	}
}
