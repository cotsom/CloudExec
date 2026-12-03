package modules

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	utils "github.com/cotsom/CloudExec/internal/utils"

	"github.com/cotsom/CloudExec/internal/resource"
	vaultResources "github.com/cotsom/CloudExec/internal/resource/vault"
)

type VaultDumpModule struct {
	resource.Module

	Opts   *vaultResources.VaultOptions
	Logger *resource.Logger
}

type dumpTask struct {
	mount, path string
}

// Run downloads secrets to -out directory (default ./vault-secrets).
// Sources: -path (single secret), -file (path list), or full discovery
// (recursive listing / brute of common names) when neither is set.
func (m *VaultDumpModule) Run(target string) {
	cl := NewVaultClient(target, m.Opts.Port, m.Opts.Timeout)
	cl.DetectScheme()
	cl.Namespace = m.Opts.Namespace

	if err := cl.Authenticate(m.Opts); err != nil {
		m.Logger.Error(err.Error())
		return
	}

	mount := m.Opts.Mount
	if mount == "" {
		var err error
		mount, err = cl.AutodetectMount()
		if err != nil {
			m.Logger.Error(err.Error())
			return
		}
	}

	seen := map[string]bool{}
	var tasks []dumpTask
	add := func(mount, path string) {
		key := mount + "/" + path
		if path != "" && !seen[key] {
			seen[key] = true
			tasks = append(tasks, dumpTask{mount, path})
		}
	}

	// Explicit paths may be written as "<mount>/<path>" or "<path>" relative
	// to the default (autodetected) mount. When -m is not set, a path whose
	// first segment names a visible KV mount resolves to that mount.
	kvMounts := map[string]bool{}
	if m.Opts.Mount == "" && (m.Opts.Path != "" || m.Opts.File != "") {
		if names, err := cl.KVMountNames(); err == nil {
			for _, n := range names {
				kvMounts[n] = true
			}
		}
	}
	resolve := func(p string) (mt, rest string) {
		if m.Opts.Mount == "" {
			if i := strings.Index(p, "/"); i > 0 && kvMounts[p[:i]] {
				return p[:i], p[i+1:]
			}
		}
		return splitPath(mount, p)
	}

	if m.Opts.Path != "" {
		mt, rest := resolve(m.Opts.Path)
		add(mt, rest)
	}
	if m.Opts.File != "" {
		for _, line := range loadWordlist(m.Opts.File, mount) {
			mt, rest := resolve(line)
			add(mt, rest)
		}
	}
	if len(tasks) == 0 {
		d := DiscoverPaths(cl, mount, m.Opts.Wordlist, m.Opts.Threads)
		for _, p := range d.Paths {
			add(mount, p)
		}
		if len(tasks) == 0 {
			m.Logger.Error("no secrets discovered")
			return
		}
	}

	threads := m.Opts.Threads
	if threads < 1 {
		threads = 1
	}
	if threads > 50 {
		threads = 50
	}

	var (
		mu     sync.Mutex
		wg     sync.WaitGroup
		sem    = make(chan struct{}, threads)
		dumped int
		failed int
	)

	for _, t := range tasks {
		wg.Add(1)
		sem <- struct{}{}
		go func(t dumpTask) {
			defer func() {
				<-sem
				wg.Done()
			}()

			data, metadata, kvVersion, code, err := cl.ReadKV(t.mount, t.path)
			if err != nil || code != 200 {
				mu.Lock()
				failed++
				mu.Unlock()
				utils.Colorize(utils.ColorRed, fmt.Sprintf("[-] %s/%s: HTTP %d", t.mount, t.path, code))
				return
			}

			fn, err := saveSecret(m.Opts.Out, t.mount, t.path, kvVersion, metadata, data)
			if err != nil {
				mu.Lock()
				failed++
				mu.Unlock()
				utils.Colorize(utils.ColorRed, fmt.Sprintf("[-] %s/%s: save: %v", t.mount, t.path, err))
				return
			}

			mu.Lock()
			dumped++
			mu.Unlock()
			utils.Colorize(utils.ColorGreen, fmt.Sprintf("[+] %s/%s -> %s", t.mount, t.path, fn))
		}(t)
	}
	wg.Wait()

	m.Logger.Raw(fmt.Sprintf("dump %s: %d saved, %d failed -> %s", target, dumped, failed, m.Opts.Out))
}

func saveSecret(outDir, mount, path string, kvVersion int, metadata, data map[string]any) (string, error) {
	rel := filepath.Join(outDir, mount, filepath.FromSlash(path))
	if !strings.HasSuffix(rel, ".json") {
		rel += ".json"
	}
	if err := os.MkdirAll(filepath.Dir(rel), 0o700); err != nil {
		return "", err
	}

	doc := struct {
		Path      string         `json:"path"`
		Mount     string         `json:"mount"`
		KVVersion int            `json:"kv_version"`
		Metadata  map[string]any `json:"metadata,omitempty"`
		Data      map[string]any `json:"data"`
	}{
		Path:      path,
		Mount:     mount,
		KVVersion: kvVersion,
		Metadata:  metadata,
		Data:      data,
	}

	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(rel, b, 0o600); err != nil {
		return "", err
	}
	return rel, nil
}

func NewVaultDumpModule(opts *vaultResources.VaultOptions, logger *resource.Logger) *VaultDumpModule {
	module := &VaultDumpModule{
		Module: resource.Module{
			Name:        "dump",
			Description: "Dump secrets to -out dir (default ./vault-secrets): -path single secret, -file path list, or everything discovered",
		},
		Logger: logger,
		Opts:   opts,
	}

	module.Module.ModuleIface = module

	return module
}
