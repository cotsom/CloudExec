package modules

import (
	"fmt"
	"sort"
	"strings"

	"github.com/cotsom/CloudExec/internal/resource"
	vaultResources "github.com/cotsom/CloudExec/internal/resource/vault"
)

type VaultMountsModule struct {
	resource.Module

	Opts   *vaultResources.VaultOptions
	Logger *resource.Logger
}

func (m *VaultMountsModule) Run(target string) {
	cl := NewVaultClient(target, m.Opts.Port, m.Opts.Timeout)
	cl.DetectScheme()
	cl.Namespace = m.Opts.Namespace

	if err := cl.Authenticate(m.Opts); err != nil {
		m.Logger.Info("no credentials (-token / -u -p): showing unauthenticated view only")
	}

	mounts, code, err := cl.GetMounts()
	if err != nil {
		m.Logger.Error(fmt.Sprintf("mounts request failed: %v", err))
		return
	}
	if code != 200 {
		m.Logger.Error(fmt.Sprintf("mounts listing failed (HTTP %d)", code))
		return
	}

	secretNames := make([]string, 0, len(mounts.Secret))
	for n := range mounts.Secret {
		secretNames = append(secretNames, n)
	}
	sort.Strings(secretNames)

	if len(secretNames) == 0 {
		m.Logger.Raw("No secret mounts visible (authenticate to see more)")
	} else {
		m.Logger.Raw(fmt.Sprintf("Secret mounts on %s:", target))
		for _, n := range secretNames {
			mi := mounts.Secret[n]
			ver := ""
			if v, ok := mi.Options["version"]; ok {
				ver = fmt.Sprintf(" v%s", v)
			}
			m.Logger.List(fmt.Sprintf("%s (%s%s)", strings.Trim(n, "/"), mi.Type, ver))
		}
	}

	authNames := make([]string, 0, len(mounts.Auth))
	for n := range mounts.Auth {
		authNames = append(authNames, n)
	}
	sort.Strings(authNames)

	if len(authNames) > 0 {
		m.Logger.Raw("Auth mounts:")
		for _, n := range authNames {
			m.Logger.List(fmt.Sprintf("%s (%s)", strings.Trim(n, "/"), mounts.Auth[n].Type))
		}
	}
}

func NewVaultMountsModule(opts *vaultResources.VaultOptions, logger *resource.Logger) *VaultMountsModule {
	module := &VaultMountsModule{
		Module: resource.Module{
			Name:        "mounts",
			Description: "List visible secret and auth mounts",
		},
		Logger: logger,
		Opts:   opts,
	}

	module.Module.ModuleIface = module

	return module
}
