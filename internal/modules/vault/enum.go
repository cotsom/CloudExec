package modules

import (
	"fmt"

	utils "github.com/cotsom/CloudExec/internal/utils"

	"github.com/cotsom/CloudExec/internal/resource"
	vaultResources "github.com/cotsom/CloudExec/internal/resource/vault"
)

type VaultEnumModule struct {
	resource.Module

	Opts   *vaultResources.VaultOptions
	Logger *resource.Logger
}

// Run enumerates secret paths in a KV mount: recursive metadata listing
// when the list capability is granted, brute-force of common names otherwise.
func (m *VaultEnumModule) Run(target string) {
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

	d := DiscoverPaths(cl, mount, m.Opts.Wordlist, m.Opts.Threads)

	for _, p := range d.Paths {
		utils.Colorize(utils.ColorGreen, fmt.Sprintf("[+] %s/%s", mount, p))
	}

	m.Logger.Raw(fmt.Sprintf("enum %s/%s: source=%s, live=%d, notFound=%d, denied=%d, errors=%d",
		target, mount, d.Source, len(d.Paths), d.NotFound, d.Denied, d.Errors))
}

func NewVaultEnumModule(opts *vaultResources.VaultOptions, logger *resource.Logger) *VaultEnumModule {
	module := &VaultEnumModule{
		Module: resource.Module{
			Name:        "enum",
			Description: "Enumerate secret paths in KV mount (list if allowed, brute of common names otherwise; -mount, -wordlist)",
		},
		Logger: logger,
		Opts:   opts,
	}

	module.Module.ModuleIface = module

	return module
}
