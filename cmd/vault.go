package cmd

import (
	"fmt"
	"os"
	"strings"

	modules "github.com/cotsom/CloudExec/internal/modules/vault"
	"github.com/cotsom/CloudExec/internal/resource"
	vaultResources "github.com/cotsom/CloudExec/internal/resource/vault"

	"github.com/spf13/cobra"
)

type VaultCmd struct {
	resource.Command

	// Redefining
	Opts vaultResources.VaultOptions
}

func NewVaultCmd(opts vaultResources.VaultOptions) *VaultCmd {
	c := &VaultCmd{
		Opts: opts,
		Command: resource.Command{
			Logger: resource.NewLogger(),
		},
	}

	// Sets child `Check` function realization for parent interface
	c.Command.CommandIface = c

	return c
}

// Default command method with main functionality
func (c *VaultCmd) Check(target string) error {
	cl := modules.NewVaultClient(target, c.Opts.Port, c.Opts.Timeout)
	cl.Namespace = c.Opts.Namespace

	st, ok := cl.DetectScheme()
	if !ok {
		// dead host or not a Vault - silently skip (scan mode)
		return fmt.Errorf("not a vault")
	}

	// Identify the host only in scan mode; when credentials are given the
	// auth result line below already names the target - don't duplicate.
	if c.Opts.Token == "" && c.Opts.Role == "" && c.Opts.Username == "" {
		c.Logger.Info(fmt.Sprintf("Vault: %s - v%s", cl.Base(), st.Version))
	}

	if st.Sealed {
		c.Logger.Fatal(fmt.Sprintf("Vault %s is sealed - skipping", cl.Base()))
		return fmt.Errorf("sealed")
	}

	// Unauthenticated information disclosure check
	if mounts, code, err := cl.GetMounts(); err == nil && code == 200 && mounts != nil {
		total := len(mounts.Secret) + len(mounts.Auth)
		if total > 0 {
			c.Logger.Found(fmt.Sprintf("Unauth mounts disclosure: %d mounts visible without token", total))
		}
	}

	// Resolve credentials: kubernetes login, token or userpass
	switch {
	case c.Opts.Role != "":
		// kubernetes auth: exchange SA JWT (passed in -token) for a Vault token
		if err := cl.LoginKubernetes(c.Opts.Role, c.Opts.Token); err != nil {
			c.Logger.Error(fmt.Sprintf("kubernetes login failed: %s - role=%s (%v)", target, c.Opts.Role, err))
			return nil
		}
	case c.Opts.Token != "":
		cl.Token = c.Opts.Token
	case c.Opts.Username != "":
		if err := cl.LoginUserpass(c.Opts.Username, c.Opts.Password); err != nil {
			c.Logger.Error(fmt.Sprintf("userpass login failed: %s - %s (%v)", target, c.Opts.Username, err))
			return nil
		}
	}

	if cl.Token != "" {
		ti, code, err := cl.LookupSelf()
		if err != nil || code != 200 {
			c.Logger.Error(fmt.Sprintf("token invalid: %s (HTTP %d)", target, code))
			return nil
		}
		c.Logger.Found(fmt.Sprintf("Vault auth: %s - %s, policies=[%s], ttl=%ds",
			target, ti.DisplayName, strings.Join(ti.Policies, ", "), ti.TTL))
		for _, p := range ti.Policies {
			if p == "root" {
				c.Logger.Fatal(fmt.Sprintf("Pwned! %s - root policy token", target))
			}
		}
	}

	return nil
}

func NewCmdVault() *cobra.Command {
	o := vaultResources.VaultOptions{}

	c := NewVaultCmd(o)

	cmd := &cobra.Command{
		Use:   "vault",
		Short: "discover & exploit HashiCorp Vault",
		Long: `Mode for discover & exploit HashiCorp Vault
Will scan and highlight all found hosts with Vault API (unauth /v1/sys/seal-status),
showing version. With -token or -u/-p (userpass)
it validates credentials; a root-policy token is highlighted with "Pwned!".

Modules:
* mounts - list visible secret and auth mounts (KV engines and versions)
* enum   - enumerate secret paths in a KV mount: recursive listing when the
           list capability is granted, brute-force of common names otherwise
* dump   - download secrets to -out dir (default ./vault-secrets):
           -path for a single secret, -file for a path list, or everything discovered
* roles  - enumerate kubernetes auth roles without authentication via the
           login endpoint 400/403 oracle (-role-prefix, -role-suffixes, -wordlist)`,
		Run: func(cmd *cobra.Command, args []string) {
			// resource.Command.Run() reads the common flags from the embedded
			// Command.Opts, while modules hold the outer typed Opts - sync them
			// so parsed values (-t, -i, -M, -L) reach the modules.
			c.Opts.Threads = c.Command.Opts.Threads
			c.Opts.Inputlist = c.Command.Opts.Inputlist
			c.Opts.Module = c.Command.Opts.Module
			c.Opts.ListModules = c.Command.Opts.ListModules
			c.Command.Run(cmd, args)
		},
	}

	// Set default opts from parent
	c.SetDefaultOptions(cmd)

	// Reset default attributes
	cmd.Flags().IntVarP(&c.Opts.Port, "port", "P", 8200, "Vault API port")

	// Set not default options
	cmd.Flags().StringVarP(&c.Opts.Token, "token", "", os.Getenv("VAULT_TOKEN"), "Vault token or kubernetes SA JWT with -r (or VAULT_TOKEN env)")
	cmd.Flags().StringVarP(&c.Opts.Username, "username", "u", "", "userpass username")
	cmd.Flags().StringVarP(&c.Opts.Password, "password", "p", "", "userpass password")
	cmd.Flags().StringVarP(&c.Opts.Role, "role", "r", "", "kubernetes auth role: login with SA JWT from -token")
	cmd.Flags().StringVarP(&c.Opts.Namespace, "namespace", "", "", "X-Vault-Namespace header (Enterprise)")

	cmd.Flags().StringVarP(&c.Opts.Mount, "mount", "m", "", "KV mount (default: autodetect)")
	cmd.Flags().StringVarP(&c.Opts.Path, "path", "", "", "single secret <mount>/<path> for dump")
	cmd.Flags().StringVarP(&c.Opts.File, "file", "f", "", "file with secret paths (one per line)")
	cmd.Flags().StringVarP(&c.Opts.Wordlist, "wordlist", "w", "", "custom wordlist for enum/roles brute")
	cmd.Flags().StringVarP(&c.Opts.RolePrefix, "role-prefix", "", "", "prefix for kubernetes role brute (e.g. orgname-)")
	cmd.Flags().StringVarP(&c.Opts.RoleSuffixes, "role-suffixes", "", "", "role suffixes to brute: 'r,rw,prod-rw' or 'full' (default: r,rw only)")
	cmd.Flags().StringVarP(&c.Opts.Out, "out", "o", "./vault-secrets", "output directory for dump")
	cmd.Flags().IntVarP(&c.Opts.Timeout, "timeout", "", 5, "HTTP timeout, seconds")

	// Modules
	c.RegisterModule(modules.NewVaultMountsModule(&c.Opts, c.Logger))
	c.RegisterModule(modules.NewVaultEnumModule(&c.Opts, c.Logger))
	c.RegisterModule(modules.NewVaultDumpModule(&c.Opts, c.Logger))
	c.RegisterModule(modules.NewVaultRolesModule(&c.Opts, c.Logger))

	return cmd
}

func init() {
	rootCmd.AddCommand(NewCmdVault())
}
