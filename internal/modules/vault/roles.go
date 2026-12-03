package modules

import (
	"fmt"
	"sync"

	utils "github.com/cotsom/CloudExec/internal/utils"

	"github.com/cotsom/CloudExec/internal/resource"
	vaultResources "github.com/cotsom/CloudExec/internal/resource/vault"
)

type VaultRolesModule struct {
	resource.Module

	Opts   *vaultResources.VaultOptions
	Logger *resource.Logger
}

// Run enumerates kubernetes auth roles without authentication via the
// login endpoint oracle: 400 "invalid role name" = absent, 403/200 = exists.
func (m *VaultRolesModule) Run(target string) {
	cl := NewVaultClient(target, m.Opts.Port, m.Opts.Timeout)
	cl.DetectScheme()
	cl.Namespace = m.Opts.Namespace

	suffixes := roleSuffixes
	if m.Opts.RoleSuffixes != "" {
		suffixes = parseRoleSuffixes(m.Opts.RoleSuffixes)
	}

	cands := buildRoleCandidates(m.Opts.RolePrefix, suffixes)
	if m.Opts.Wordlist != "" {
		cands = loadWordlist(m.Opts.Wordlist, "")
	}

	threads := m.Opts.Threads
	if threads < 1 {
		threads = 1
	}
	if threads > 100 {
		threads = 100
	}

	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		sem   = make(chan struct{}, threads)
		found []string
	)

	for _, role := range cands {
		wg.Add(1)
		sem <- struct{}{}
		go func(r string) {
			defer func() {
				<-sem
				wg.Done()
			}()

			code := cl.RoleProbe(r)
			if code == 400 || code < 0 {
				return
			}
			mu.Lock()
			found = append(found, r)
			mu.Unlock()
			utils.Colorize(utils.ColorGreen, fmt.Sprintf("[+] kubernetes role exists: %s (HTTP %d)", r, code))
		}(role)
	}
	wg.Wait()

	m.Logger.Raw(fmt.Sprintf("roles %s: %d of %d candidates exist", target, len(found), len(cands)))
}

func NewVaultRolesModule(opts *vaultResources.VaultOptions, logger *resource.Logger) *VaultRolesModule {
	module := &VaultRolesModule{
		Module: resource.Module{
			Name:        "roles",
			Description: "Enumerate kubernetes auth roles without auth (login endpoint 400/403 oracle; -role-prefix, -role-suffixes, -wordlist)",
		},
		Logger: logger,
		Opts:   opts,
	}

	module.Module.ModuleIface = module

	return module
}
