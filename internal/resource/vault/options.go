package vault_resources

import "github.com/cotsom/CloudExec/internal/resource"

type VaultOptions struct {
	resource.Options

	// Auth: token OR userpass OR kubernetes (SA JWT in Token + Role)
	Token     string
	Username  string
	Password  string
	Role      string
	Namespace string

	// Module inputs
	Mount        string // KV mount (default: autodetect)
	Path         string // single secret <mount>/<path> for dump
	File         string // file with secret paths (one per line)
	Wordlist     string // custom wordlist for enum/roles brute
	RolePrefix   string // prefix for kubernetes role brute (e.g. "orgname-")
	RoleSuffixes string // role suffixes: 'r,rw,prod-rw', 'full', or default
	Out          string // output directory for dump

	Timeout int
}
