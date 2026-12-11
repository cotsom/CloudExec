// Exporterlab runs loopback-only synthetic HTTP fixtures for CLI integration tests.
package main

import (
	"context"
	"encoding/json"
	"expvar"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type profile struct {
	Name string `json:"name"`
	Port int    `json:"port"`
}

type audit struct {
	mu       sync.Mutex
	active   int
	Peak     int                       `json:"peak"`
	Requests map[string]map[string]int `json:"requests"`
	Ports    map[int]int               `json:"ports"`
	Unsafe   []string                  `json:"unexpected_requests"`
	First    map[string]string         `json:"first_path"`
	Last     map[string]string         `json:"last_path"`
}

func (a *audit) enter(name string, port int, r *http.Request) func() {
	a.mu.Lock()
	a.active++
	if a.active > a.Peak {
		a.Peak = a.active
	}
	if a.Requests[name] == nil {
		a.Requests[name] = map[string]int{}
	}
	a.Requests[name][r.URL.Path]++
	if _, ok := a.First[name]; !ok {
		a.First[name] = r.URL.Path
	}
	a.Last[name] = r.URL.Path
	a.Ports[port]++
	if r.Method != http.MethodGet || r.URL.RawQuery != "" || r.URL.Path == "/pve" || strings.HasPrefix(r.URL.Path, "/debug/pprof/profile") || strings.HasPrefix(r.URL.Path, "/debug/pprof/trace") || strings.HasPrefix(r.URL.Path, "/debug/pprof/goroutine") {
		a.Unsafe = append(a.Unsafe, r.Method+" "+r.URL.RequestURI())
	}
	a.mu.Unlock()
	return func() { a.mu.Lock(); a.active--; a.mu.Unlock() }
}

func metric(name string) string {
	return "# HELP " + name + " Synthetic fixture.\n# TYPE " + name + " gauge\n" + name + "{version=\"lab\"} 1\n"
}

func vars(w http.ResponseWriter, args ...string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"cmdline": args, "memstats": map[string]int{"Alloc": 0, "TotalAlloc": 0, "Sys": 0}})
}

func closeHTTP(w http.ResponseWriter, mode string) {
	conn, rw, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	if mode == "reset" {
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.SetLinger(0)
		}
	}
	if mode == "truncated" {
		_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 10000\r\nConnection: close\r\n\r\n{\"cmdline\":")
		_ = rw.Flush()
	}
}

func handler(name string, tlsURL string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		writeMetric := func(n string) {
			w.Header().Set("Content-Type", "text/plain; version=0.0.4")
			_, _ = fmt.Fprint(w, metric(n))
		}
		switch name {
		case "outside-before", "outside-after":
			writeMetric("node_exporter_build_info")
			return
		case "node-runtime":
			switch path {
			case "/debug/vars":
				expvar.Handler().ServeHTTP(w, r)
				return
			case "/debug/pprof/", "/debug/pprof":
				if path == "/debug/pprof" {
					http.Redirect(w, r, "/debug/pprof/", 301)
				} else {
					pprof.Index(w, r)
				}
				return
			case "/debug/pprof/cmdline":
				pprof.Cmdline(w, r)
				return
			case "/metrics":
				writeMetric("node_exporter_build_info")
				return
			}
		case "postgres":
			switch path {
			case "/debug/vars":
				vars(w, "postgres_exporter", "postgresql://lab:LAB_ONLY_POSTGRES@127.0.0.1/lab")
				return
			case "/probe":
				http.Error(w, "target is required", 400)
				return
			case "/metrics":
				writeMetric("postgres_exporter_build_info")
				return
			}
		case "redis":
			if path == "/scrape" {
				http.Error(w, "'target' parameter must be specified", 400)
				return
			}
			if path == "/metrics" {
				writeMetric("redis_exporter_build_info")
				_, _ = fmt.Fprint(w, "# HELP redis_up Backend availability.\nredis_up 0\n")
				return
			}
		case "kafka", "pgbouncer", "elasticsearch", "blackbox":
			if path == "/metrics" {
				writeMetric(name + "_exporter_build_info")
				return
			}
			if path == "/probe" && name == "elasticsearch" {
				http.Error(w, "missing target parameter", 400)
				return
			}
			if path == "/probe" && name == "blackbox" {
				http.Error(w, "Target parameter is missing", 400)
				return
			}
		case "pve":
			if path == "/metrics" {
				_, _ = fmt.Fprint(w, "# TYPE pve_collection_duration_seconds summary\npve_collection_duration_seconds_count{module=\"default\"} 0\n# TYPE pve_request_errors_total counter\npve_request_errors_total{module=\"default\"} 0\n")
				return
			}
		case "blackbox-module":
			if path == "/probe" {
				http.Error(w, `Unknown module "http_2xx"`, 400)
				return
			}
		case "debug-vars-denied":
			if path == "/debug" {
				vars(w, "exporter", "--password=LAB_ONLY_DEBUG")
				return
			}
			if path == "/debug/vars" {
				http.Error(w, "forbidden", 403)
				return
			}
		case "compat-cmdline":
			if path == "/debug/vars" {
				http.Error(w, "forbidden", 403)
				return
			}
			if path == "/debug/vars/cmdline" {
				_ = json.NewEncoder(w).Encode([]string{"synthetic_exporter", "--password=LAB_ONLY_COMPAT"})
				return
			}
		case "pprof-only", "single-argv":
			if path == "/debug/pprof/" {
				pprof.Index(w, r)
				return
			}
			if path == "/debug/pprof/cmdline" {
				if name == "single-argv" {
					_, _ = fmt.Fprint(w, "synthetic_exporter")
				} else {
					_, _ = fmt.Fprint(w, "synthetic_exporter\x00--password=LAB_ONLY_PPROF")
				}
				return
			}
		case "catchall":
			_, _ = fmt.Fprint(w, "<html><h1>Node Exporter</h1><a href='/metrics'>Metrics</a></html>")
			return
		case "login-redirect":
			if path != "/login" {
				http.Redirect(w, r, "/login", 302)
			} else {
				_, _ = fmt.Fprint(w, "<html><h1>Sign in</h1></html>")
			}
			return
		case "protected":
			http.Error(w, "authentication required", 401)
			return
		case "slash-metrics", "redirect-metrics":
			if path == "/metrics/" {
				writeMetric("redis_exporter_build_info")
				return
			}
			if name == "redirect-metrics" && path == "/metrics" {
				http.Redirect(w, r, "/metrics/", 301)
				return
			}
		case "malformed":
			switch path {
			case "/debug/vars":
				_, _ = fmt.Fprint(w, `{"cmdline":`)
				return
			case "/probe":
				http.Error(w, "bad request", 400)
				return
			case "/debug/pprof/":
				_, _ = fmt.Fprint(w, "<title>/debug/pprof/</title>")
				return
			case "/metrics":
				_, _ = fmt.Fprint(w, "# TYPE node_exporter_build_info gauge\nnode_exporter_build_info{broken} nope\n")
				return
			}
		case "eof", "truncated", "reset", "timeout", "oversized":
			if path == "/debug/vars" {
				switch name {
				case "eof", "truncated", "reset":
					closeHTTP(w, name)
				case "timeout":
					select {
					case <-r.Context().Done():
					case <-time.After(5 * time.Second):
					}
				case "oversized":
					_, _ = fmt.Fprint(w, strings.Repeat("x", (4<<20)+1))
				}
				return
			}
			if path == "/metrics" {
				writeMetric("node_exporter_build_info")
				return
			}
		case "eof-only":
			closeHTTP(w, "eof")
			return
		case "wrong-status":
			if path == "/debug/vars" {
				w.WriteHeader(403)
				vars(w, "exporter", "--password=LAB_ONLY_MUST_NOT_PRINT")
				return
			}
			if path == "/metrics" {
				w.WriteHeader(500)
				writeMetric("node_exporter_build_info")
				return
			}
		case "generic-openmetrics":
			if path == "/metrics" {
				_, _ = fmt.Fprint(w, "# TYPE request_duration_seconds histogram\nrequest_duration_seconds_bucket{le=\"+Inf\",path=\"/a b\"} 3 # {trace_id=\"abc\"} 0.3 123.4\n# EOF\n")
				return
			}
		case "tls-redirect":
			http.Redirect(w, r, tlsURL+path, 302)
			return
		case "html-conflict":
			if path == "/metrics" {
				writeMetric("postgres_exporter_build_info")
				return
			}
			if path == "/" {
				_, _ = fmt.Fprint(w, "<h1>Redis Exporter</h1>")
				return
			}
		case "pprof-error":
			if path == "/debug/pprof/" {
				pprof.Index(w, r)
				return
			}
			if path == "/debug/pprof/cmdline" {
				_, _ = fmt.Fprint(w, `{"error":"not available"}`)
				return
			}
		}
		http.NotFound(w, r)
	}
}

func main() {
	base := flag.Int("base-port", 11337, "First native loopback fixture port; moves to a free block if occupied")
	manifestPath := flag.String("manifest", "", "Write manifest JSON here")
	_ = flag.String("password", "LAB_ONLY_RUNTIME", "Synthetic argv marker, never a real credential")
	flag.Parse()
	names := []string{"node-runtime", "postgres", "redis", "kafka", "pgbouncer", "elasticsearch", "blackbox", "pve", "blackbox-module", "debug-vars-denied", "compat-cmdline", "pprof-only", "single-argv", "catchall", "login-redirect", "protected", "slash-metrics", "redirect-metrics", "malformed", "eof", "truncated", "reset", "timeout", "oversized", "eof-only", "wrong-status", "generic-openmetrics", "tls-redirect", "html-conflict", "pprof-error", "connection-refused"}
	all := append([]string{"outside-before"}, names...)
	all = append(all, "outside-after")
	var listeners []net.Listener
	for attempt := 0; attempt < 20; attempt++ {
		listeners = nil
		for i := range all {
			listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(*base-1+i)))
			if err != nil {
				break
			}
			listeners = append(listeners, listener)
		}
		if len(listeners) == len(all) {
			break
		}
		for _, listener := range listeners {
			_ = listener.Close()
		}
		*base += len(all) + 1
	}
	if len(listeners) != len(all) {
		fmt.Fprintln(os.Stderr, "could not reserve fixture ports")
		os.Exit(1)
	}
	a := &audit{Requests: map[string]map[string]int{}, Ports: map[int]int{}, First: map[string]string{}, Last: map[string]string{}}
	wrap := func(name string, port int, h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer a.enter(name, port, r)()
			if name != "timeout" {
				time.Sleep(2 * time.Millisecond)
			}
			h.ServeHTTP(w, r)
		})
	}
	tlsServer := httptest.NewTLSServer(wrap("tls-backend", 0, handler("node-runtime", "")))
	defer tlsServer.Close()
	var servers []*http.Server
	profiles := map[string]profile{}
	for i, name := range all {
		port := *base - 1 + i
		profiles[name] = profile{Name: name, Port: port}
		if name == "connection-refused" {
			_ = listeners[i].Close()
			continue
		}
		server := &http.Server{Handler: wrap(name, port, handler(name, tlsServer.URL)), ReadHeaderTimeout: time.Second}
		servers = append(servers, server)
		go func(s *http.Server, l net.Listener) { _ = s.Serve(l) }(server, listeners[i])
	}
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.IsAbs() {
			if r.URL.Hostname() != "exporterlab.invalid" {
				http.Error(w, "lab host only", 403)
				return
			}
			port, _ := strconv.Atoi(r.URL.Port())
			name := "virtual-closed"
			var h http.Handler = http.NotFoundHandler()
			if port == 9155 {
				name = "virtual-default"
				h = handler("redis", "")
			}
			wrap(name, port, h).ServeHTTP(w, r)
			return
		}
		switch r.URL.Path {
		case "/stats":
			a.mu.Lock()
			defer a.mu.Unlock()
			_ = json.NewEncoder(w).Encode(a)
		case "/reset":
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.active != 0 {
				http.Error(w, "requests still active", 409)
				return
			}
			a.Peak = 0
			a.Requests = map[string]map[string]int{}
			a.Ports = map[int]int{}
			a.Unsafe = nil
			a.First = map[string]string{}
			a.Last = map[string]string{}
			_, _ = fmt.Fprint(w, "ok")
		default:
			http.NotFound(w, r)
		}
	}))
	defer control.Close()
	manifest := map[string]interface{}{"host": "127.0.0.1", "control": control.URL, "profiles": profiles, "first_port": *base, "last_port": *base + len(names) - 1, "pid": os.Getpid(), "synthetic_only": true, "go_version": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH}
	if l, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		port := l.Addr().(*net.TCPAddr).Port
		manifest["ipv6_port"] = port
		s := &http.Server{Handler: wrap("ipv6", port, handler("redis", "")), ReadHeaderTimeout: time.Second}
		servers = append(servers, s)
		go func() { _ = s.Serve(l) }()
	}
	data, _ := json.MarshalIndent(manifest, "", "  ")
	if *manifestPath != "" {
		if err := os.MkdirAll(filepath.Dir(*manifestPath), 0700); err != nil {
			panic(err)
		}
		if err := os.WriteFile(*manifestPath, data, 0600); err != nil {
			panic(err)
		}
	}
	fmt.Println(string(data))
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	<-ctx.Done()
	for _, s := range servers {
		_ = s.Close()
	}
}
