/*
Copyright © 2026 oyama forked cotsom
*/
package cmd

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cotsom/CloudExec/internal/secretsengine"
	"github.com/cotsom/CloudExec/internal/utils"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var (
	RelayFlag          = false
	RelayIP            = ""
	ExportersPortBegin = 9100
	ExportersPortEnd   = 9999
)

var RelayEndpoints = map[string]string{
	"postgres":      "/probe?target=",
	"pgbouncer":     "/probe?target=",
	"proxmox":       "/pve?target=",
	"redis":         "/scrape?target=",
	"elasticsearch": "/probe?target=",
}

var ExporterEndpoints = []string{
	"/debug/vars",
	"/debug/vars/cmdline",
	"/debug",
	"/debug/pprof/",
	"/debug/pprof",
	"/debug/pprof/cmdline",
	"/probe",
	"/scrape",
	"/metrics",
	"/metrics/",
}

const maxExporterBodySize = 4 << 20

var exportersCmd = &cobra.Command{
	Use:   "exporters",
	Short: "Prometheus exporters Weaknesses",
	Long: `General Exporters Weaknesses:
			- /metrics and /metrics/
			- /debug
			- /debug/pprof/
			- /debug/pprof/cmdline
			- /debug/vars
			- /probe and /scrape route availability`,
	RunE: runExporters,
}

func runExporters(cmd *cobra.Command, args []string) error {
	flags := make(map[string]string)
	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		flags[f.Name] = f.Value.String()
	})
	threads, timeout, err := exportersOptions(flags)
	if err != nil {
		return err
	}
	firstPort, lastPort, err := parseExportersPorts(flags["port"])
	if err != nil {
		return err
	}
	targets, err := utils.GetTargets(flags, args)
	if err != nil {
		return err
	}
	if err := secretsengine.LoadRules(); err != nil {
		return err
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Exporters may redirect to HTTPS with self-signed certificates.
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	// The scan touches many different hosts and ports. Bound the idle pool too.
	transport.MaxIdleConns = threads
	defer transport.CloseIdleConnections()
	scanner := exporterScanner{
		client: &http.Client{Timeout: timeout, Transport: transport},
		relay:  RelayFlag,
		report: utils.Colorize,
	}
	return scanner.scan(cmd.Context(), targets, threads, firstPort, lastPort)
}

func parseExportersPorts(value string) (int, int, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return ExportersPortBegin, ExportersPortEnd, nil
	}
	first, last, isRange := strings.Cut(value, "-")
	if !isRange {
		last = first
	}
	firstPort, firstErr := strconv.Atoi(first)
	lastPort, lastErr := strconv.Atoi(last)
	if firstErr != nil || lastErr != nil || firstPort < 1 || lastPort > 65535 || firstPort > lastPort {
		return 0, 0, fmt.Errorf("port must be a number or an ascending range within 1-65535 (e.g. 9100 or 9100-9200)")
	}
	return firstPort, lastPort, nil
}

func exportersOptions(flags map[string]string) (int, time.Duration, error) {
	threads, err := strconv.Atoi(flags["threads"])
	if err != nil || threads <= 0 {
		return 0, 0, fmt.Errorf("threads must be a positive integer")
	}
	timeoutValue := flags["timeout"]
	if timeoutValue == "" {
		timeoutValue = "2"
	}
	timeout, err := time.ParseDuration(timeoutValue + "s")
	if err != nil || timeout <= 0 {
		return 0, 0, fmt.Errorf("timeout must be a positive number of seconds")
	}
	return threads, timeout, nil
}

func init() {
	rootCmd.AddCommand(exportersCmd)
	exportersCmd.Flags().IntP("threads", "t", 100, "Maximum concurrent exporter checks across all hosts and ports")
	exportersCmd.Flags().StringP("inputlist", "i", "", "Input from list of hosts")
	exportersCmd.Flags().String("port", "", fmt.Sprintf("Exporter port or inclusive range (e.g. 9100 or 9100-9200; default %d-%d)", ExportersPortBegin, ExportersPortEnd))
	exportersCmd.Flags().StringP("module", "M", "", "Choose module")
	exportersCmd.Flags().StringP("timeout", "", "2", "Seconds to wait for each HTTP response")
	exportersCmd.Flags().BoolVarP(&RelayFlag, "relay", "r", false, "Check exporter relay endpoint availability without a target")
}

type exporterScanner struct {
	client *http.Client
	relay  bool
	report func(utils.Color, string)
}

func (s *exporterScanner) scan(ctx context.Context, targets []string, threads, firstPort, lastPort int) error {
	if threads <= 0 {
		return fmt.Errorf("threads must be a positive integer")
	}
	if firstPort < 1 || lastPort > 65535 || firstPort > lastPort {
		return fmt.Errorf("invalid exporter port range")
	}
	// Use one worker pool for both discovery and debug requests.
	jobs := make(chan string)
	var wg sync.WaitGroup
	for range threads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for baseURL := range jobs {
				if ctx.Err() != nil {
					return
				}
				s.checkPort(ctx, baseURL)
			}
		}()
	}
produce:
	for _, target := range targets {
		target = strings.TrimSpace(target)
		if target == "" {
			continue
		}
		for port := firstPort; port <= lastPort; port++ {
			baseURL := "http://" + net.JoinHostPort(target, strconv.Itoa(port))
			select {
			case jobs <- baseURL:
			case <-ctx.Done():
				break produce
			}
		}
	}
	close(jobs)
	wg.Wait()
	return ctx.Err()
}

// Read and close each response before starting another request, including on
// status/read errors. The size limit prevents a single page exhausting memory.
func (s *exporterScanner) fetch(ctx context.Context, url string) ([]byte, int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, err
	}
	response, err := s.client.Do(request)
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxExporterBodySize+1))
	if err != nil {
		return nil, response.StatusCode, err
	}
	if len(body) > maxExporterBodySize {
		return nil, response.StatusCode, fmt.Errorf("response exceeds %d bytes", maxExporterBodySize)
	}
	return body, response.StatusCode, nil
}

func (s *exporterScanner) checkPort(ctx context.Context, baseURL string) {
	exporterType := ""
	pprofKnown := false
	matched := make(map[string]bool)
	for _, endpoint := range ExporterEndpoints {
		if ctx.Err() != nil {
			return
		}
		family := strings.TrimSuffix(endpoint, "/")
		if matched[family] {
			continue
		}
		url := baseURL + endpoint
		body, status, err := s.fetch(ctx, url)
		if err != nil {
			// A failed dial cannot be fixed by another path on the same port.
			var opErr *net.OpError
			if errors.As(err, &opErr) && opErr.Op == "dial" {
				return
			}
			if ctx.Err() == nil {
				s.report(utils.ColorYellow, fmt.Sprintf("[*] %s - request failed: %v", url, err))
			}
			continue
		}
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			s.report(utils.ColorYellow, fmt.Sprintf("[*] %s - access denied (HTTP %d; endpoint presence unconfirmed)", url, status))
			continue
		}
		if len(bytes.TrimSpace(body)) == 0 {
			continue
		}
		info, ok := utils.InspectExporterEndpoint(endpoint, status, body, pprofKnown)
		if !ok {
			if endpoint == "/debug" && status == http.StatusOK {
				s.report(utils.ColorYellow, fmt.Sprintf("[*] %s - HTTP 200 (unrecognized debug response; vars checked separately)", url))
			}
			continue
		}
		matched[family] = true
		if info.RequiredParam != "" {
			s.report(utils.ColorYellow, fmt.Sprintf("[*] %s - %s detected (HTTP %d; %s required, downstream connection not tested)", url, info.Kind, status, info.RequiredParam))
			continue
		}
		pprofKnown = pprofKnown || info.Kind == "Go pprof index"
		s.report(utils.ColorGreen, fmt.Sprintf("[*] %s - found (%s)", url, info.Kind))
		if info.ExporterType != "" && exporterType == "" {
			exporterType = info.ExporterType
			s.report(utils.ColorBlue, fmt.Sprintf("[*] %s - detected %s (metrics)", baseURL, exporterType))
		}
		if info.Kind == "Prometheus metrics" {
			continue
		}
		text := info.Cmdline + "\n" + strings.ReplaceAll(string(body), "\x00", " ")
		if secret := secretsengine.FindSecrets(text); secret != "" {
			s.report(utils.ColorRed, fmt.Sprintf("[*] %s - secret: %s", url, secret))
		}
	}
	if ctx.Err() != nil {
		return
	}
	// The landing page only adds a type hint; it never gates endpoint checks.
	body, status, err := s.fetch(ctx, baseURL)
	if err == nil && status == http.StatusOK {
		if hint, err := utils.ParseExportersType(bytes.NewReader(body)); err == nil {
			s.report(utils.ColorBlue, fmt.Sprintf("[*] %s - HTML hint: %s", baseURL, hint))
			if exporterType == "" {
				exporterType = hint
			}
		}
	}
	if s.relay && exporterType != "" && ctx.Err() == nil && !matched["/probe"] && !matched["/scrape"] {
		s.checkRelay(ctx, baseURL, exporterType)
	}
}

func (s *exporterScanner) checkRelay(ctx context.Context, baseURL, exporterType string) {
	name := strings.ToLower(exporterType)
	name = strings.NewReplacer("_", " ", "-", " ").Replace(name)
	name = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(name, "prometheus "), "exporter"))
	if name == "postgresql" {
		name = "postgres"
	}
	endpoint, ok := RelayEndpoints[name]
	if !ok {
		return
	}
	path, _, _ := strings.Cut(endpoint, "?")
	// Other handlers, such as /pve, can use a default backend when target is
	// absent. Only these routes have a verified missing-target early return.
	if path != "/probe" && path != "/scrape" {
		return
	}
	body, status, err := s.fetch(ctx, baseURL+path)
	if err != nil {
		return
	}
	if info, ok := utils.InspectExporterEndpoint(path, status, body, false); ok && info.RequiredParam != "" {
		s.report(utils.ColorYellow, fmt.Sprintf("[*] %s%s - %s detected (%s required; downstream connection not tested)", baseURL, path, info.Kind, info.RequiredParam))
	}
}
