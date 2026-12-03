package modules

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	vaultResources "github.com/cotsom/CloudExec/internal/resource/vault"
)

const (
	defaultVaultPort   = 8200
	defaultHTTPTimeout = 5
)

// VaultClient is a minimal unauthenticated/authenticated Vault API client.
type VaultClient struct {
	Scheme    string
	Target    string
	Port      int
	Token     string
	Namespace string
	HTTP      *http.Client
}

func NewVaultClient(target string, port, timeout int) *VaultClient {
	if port <= 0 {
		port = defaultVaultPort
	}
	// "<host>:<port>" targets (input lists may carry ports) override -P.
	if h, p, err := net.SplitHostPort(target); err == nil && p != "" {
		if pi, e := strconv.Atoi(p); e == nil {
			if strings.Contains(h, ":") {
				h = "[" + h + "]" // IPv6 literal
			}
			target, port = h, pi
		}
	}
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	return &VaultClient{
		Target: target,
		Port:   port,
		HTTP: &http.Client{
			Timeout: time.Duration(timeout) * time.Second,
			Transport: &http.Transport{
				TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
				MaxIdleConns:        256,
				MaxIdleConnsPerHost: 128,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
}

func (c *VaultClient) base() string {
	return fmt.Sprintf("%s://%s:%d", c.Scheme, c.Target, c.Port)
}

// Base exposes the scheme://host:port address (for output).
func (c *VaultClient) Base() string { return c.base() }

func (c *VaultClient) Req(method, path string, body []byte) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, c.base()+path, rdr)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Token != "" {
		req.Header.Set("X-Vault-Token", c.Token)
	}
	if c.Namespace != "" {
		req.Header.Set("X-Vault-Namespace", c.Namespace)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return resp.StatusCode, data, err
}

// ---------- service detection ----------

type SealStatus struct {
	Type        string `json:"type"`
	Version     string `json:"version"`
	Sealed      bool   `json:"sealed"`
	T           int    `json:"t"`
	N           int    `json:"n"`
	StorageType string `json:"storage_type"`
}

// DetectScheme probes unauthenticated /v1/sys/seal-status over http, then https.
func (c *VaultClient) DetectScheme() (*SealStatus, bool) {
	for _, scheme := range []string{"http", "https"} {
		c.Scheme = scheme
		code, body, err := c.Req(http.MethodGet, "/v1/sys/seal-status", nil)
		if err != nil || code != 200 {
			continue
		}
		var st SealStatus
		if json.Unmarshal(body, &st) == nil && st.Type != "" && st.Version != "" {
			return &st, true
		}
	}
	return nil, false
}

// ---------- auth ----------

func (c *VaultClient) LoginUserpass(username, password string) error {
	b, _ := json.Marshal(map[string]string{"password": password})
	code, body, err := c.Req(http.MethodPost, "/v1/auth/userpass/login/"+username, b)
	if err != nil {
		return err
	}
	var out struct {
		Auth *struct {
			ClientToken   string   `json:"client_token"`
			Policies      []string `json:"policies"`
			LeaseDuration int      `json:"lease_duration"`
		} `json:"auth"`
		Errors []string `json:"errors"`
	}
	_ = json.Unmarshal(body, &out)
	if code != 200 || out.Auth == nil {
		return fmt.Errorf("HTTP %d: %s", code, strings.Join(out.Errors, "; "))
	}
	c.Token = out.Auth.ClientToken
	return nil
}

// Authenticate resolves credentials from options into c.Token:
// kubernetes login (-r + SA JWT in -token), a raw token, or userpass.
func (c *VaultClient) Authenticate(o *vaultResources.VaultOptions) error {
	switch {
	case o.Role != "":
		return c.LoginKubernetes(o.Role, o.Token)
	case o.Token != "":
		c.Token = o.Token
		return nil
	case o.Username != "":
		return c.LoginUserpass(o.Username, o.Password)
	}
	return fmt.Errorf("no credentials: use -token or -u/-p")
}

// LoginKubernetes exchanges a kubernetes SA JWT for a Vault token.
func (c *VaultClient) LoginKubernetes(role, jwt string) error {
	b, _ := json.Marshal(map[string]string{"role": role, "jwt": jwt})
	code, body, err := c.Req(http.MethodPost, "/v1/auth/kubernetes/login", b)
	if err != nil {
		return err
	}
	var out struct {
		Auth *struct {
			ClientToken   string   `json:"client_token"`
			Policies      []string `json:"policies"`
			LeaseDuration int      `json:"lease_duration"`
		} `json:"auth"`
		Errors []string `json:"errors"`
	}
	_ = json.Unmarshal(body, &out)
	if code != 200 || out.Auth == nil {
		return fmt.Errorf("HTTP %d: %s", code, strings.Join(out.Errors, "; "))
	}
	c.Token = out.Auth.ClientToken
	return nil
}

type TokenInfo struct {
	DisplayName string   `json:"display_name"`
	Policies    []string `json:"policies"`
	TTL         int      `json:"ttl"`
	Renewable   bool     `json:"renewable"`
}

func (c *VaultClient) LookupSelf() (*TokenInfo, int, error) {
	code, body, err := c.Req(http.MethodGet, "/v1/auth/token/lookup-self", nil)
	if err != nil {
		return nil, 0, err
	}
	if code != 200 {
		return nil, code, nil
	}
	var out struct {
		Data TokenInfo `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, code, err
	}
	return &out.Data, code, nil
}

// ---------- mounts ----------

type MountInfo struct {
	Type        string         `json:"type"`
	Description string         `json:"description"`
	Options     map[string]any `json:"options"`
}

type Mounts struct {
	Secret map[string]MountInfo `json:"secret"`
	Auth   map[string]MountInfo `json:"auth"`
}

func (c *VaultClient) GetMounts() (*Mounts, int, error) {
	code, body, err := c.Req(http.MethodGet, "/v1/sys/internal/ui/mounts", nil)
	if err != nil {
		return nil, 0, err
	}
	if code != 200 {
		return nil, code, nil
	}
	var out struct {
		Data Mounts `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, code, err
	}
	return &out.Data, code, nil
}

// AutodetectMount returns the first visible KV secret mount.
func (c *VaultClient) AutodetectMount() (string, error) {
	names, err := c.KVMountNames()
	if err != nil {
		return "", err
	}
	if len(names) == 0 {
		return "", fmt.Errorf("no visible KV mounts - specify -mount")
	}
	return names[0], nil
}

// KVMountNames returns the names of visible KV secret mounts, trimmed and sorted.
func (c *VaultClient) KVMountNames() ([]string, error) {
	mounts, code, err := c.GetMounts()
	if err != nil {
		return nil, err
	}
	if code != 200 || mounts == nil {
		return nil, fmt.Errorf("mounts not visible (HTTP %d) - specify -mount", code)
	}
	names := make([]string, 0, len(mounts.Secret))
	for name, mi := range mounts.Secret {
		if mi.Type == "kv" {
			names = append(names, strings.Trim(name, "/"))
		}
	}
	sort.Strings(names)
	return names, nil
}

// ---------- KV ----------

// ProbeKV returns the HTTP code of GET /v1/<mount>/data/<path>.
func (c *VaultClient) ProbeKV(mount, path string) int {
	code, _, err := c.Req(http.MethodGet, fmt.Sprintf("/v1/%s/data/%s", mount, path), nil)
	if err != nil {
		return -1
	}
	return code
}

// ReadKV reads a secret: KV v2 first, KV v1 fallback on 404.
func (c *VaultClient) ReadKV(mount, path string) (data, metadata map[string]any, kvVersion, code int, err error) {
	code, body, err := c.Req(http.MethodGet, fmt.Sprintf("/v1/%s/data/%s", mount, path), nil)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	if code == 200 {
		var raw struct {
			Data struct {
				Data     map[string]any `json:"data"`
				Metadata map[string]any `json:"metadata"`
			} `json:"data"`
		}
		if e := json.Unmarshal(body, &raw); e != nil {
			return nil, nil, 0, code, e
		}
		return raw.Data.Data, raw.Data.Metadata, 2, code, nil
	}
	if code == 404 {
		code1, body1, err1 := c.Req(http.MethodGet, fmt.Sprintf("/v1/%s/%s", mount, path), nil)
		if err1 == nil && code1 == 200 {
			var raw struct {
				Data map[string]any `json:"data"`
			}
			if e := json.Unmarshal(body1, &raw); e != nil {
				return nil, nil, 0, code1, e
			}
			return raw.Data, nil, 1, code1, nil
		}
	}
	return nil, nil, 0, code, nil
}

// ListTree recursively lists KV v2 metadata. Errors when the list capability is denied.
func (c *VaultClient) ListTree(mount string) ([]string, error) {
	var out []string
	queue := []string{""}
	seen := map[string]bool{"": true}
	for len(queue) > 0 {
		prefix := queue[0]
		queue = queue[1:]

		listPath := "/v1/" + mount + "/metadata"
		if prefix != "" {
			listPath += "/" + prefix
		}
		code, body, err := c.Req(http.MethodGet, listPath+"?list=true", nil)
		if err != nil {
			return nil, err
		}
		switch code {
		case 200:
			var r struct {
				Data struct {
					Keys []string `json:"keys"`
				} `json:"data"`
			}
			if err := json.Unmarshal(body, &r); err != nil {
				return nil, err
			}
			for _, k := range r.Data.Keys {
				if strings.HasSuffix(k, "/") {
					np := prefix + k
					if !seen[np] {
						seen[np] = true
						queue = append(queue, np)
					}
				} else {
					out = append(out, prefix+k)
				}
			}
		case 403:
			return nil, fmt.Errorf("listing denied (no list capability on %s/metadata/*)", mount)
		case 404:
			continue
		default:
			return nil, fmt.Errorf("list HTTP %d", code)
		}
	}
	sort.Strings(out)
	return out, nil
}

// ---------- kubernetes auth roles oracle ----------
// POST /v1/auth/kubernetes/login with a garbage jwt:
//   400 "invalid role name" -> role absent
//   403 "service account name not authorized" -> role exists

func (c *VaultClient) RoleProbe(role string) int {
	b, _ := json.Marshal(map[string]string{"role": role, "jwt": "clx-probe.x.y"})
	code, _, err := c.Req(http.MethodPost, "/v1/auth/kubernetes/login", b)
	if err != nil {
		return -1
	}
	return code
}

// ---------- wordlists & discovery ----------

// LoadWordlistForTest exposes the wordlist loader for benchmarks.
func LoadWordlistForTest(fname, mount string) []string { return loadWordlist(fname, mount) }

func loadWordlist(fname, mount string) []string {
	f, err := os.Open(fname)
	if err != nil {
		fmt.Println("wordlist:", err)
		return nil
	}
	defer f.Close()

	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
		if line == "" {
			continue
		}
		if mount != "" {
			line = strings.TrimPrefix(line, mount+"/")
		}
		out = append(out, line)
	}
	return out
}

// splitPath splits "<mount>/<path>" using mount flag when set.
func splitPath(mountFlag, p string) (mount, rest string) {
	if mountFlag != "" {
		return mountFlag, strings.TrimPrefix(p, mountFlag+"/")
	}
	i := strings.Index(p, "/")
	if i < 0 {
		return "", p
	}
	return p[:i], p[i+1:]
}

type Discovery struct {
	Source   string // list | brute | wordlist
	Paths    []string
	NotFound int
	Denied   int
	Errors   int
}

// DiscoverPaths lists a KV mount recursively; when listing is denied,
// falls back to brute-forcing common names (or a custom wordlist).
func DiscoverPaths(c *VaultClient, mount, wordlist string, threads int) *Discovery {
	d := &Discovery{}

	paths, err := c.ListTree(mount)
	if err == nil {
		d.Source = "list"
		d.Paths = paths
		return d
	}

	d.Source = "brute"
	cands := buildSecretCandidates()
	if wordlist != "" {
		cands = loadWordlist(wordlist, mount)
		d.Source = "wordlist"
	}

	if threads < 1 {
		threads = 1
	}
	if threads > 200 {
		threads = 200
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, threads)

	for _, cand := range cands {
		wg.Add(1)
		sem <- struct{}{}
		go func(p string) {
			defer func() {
				<-sem
				wg.Done()
			}()
			code := c.ProbeKV(mount, p)
			mu.Lock()
			defer mu.Unlock()
			switch code {
			case 200:
				d.Paths = append(d.Paths, p)
			case 404:
				d.NotFound++
			case 403:
				d.Denied++
			default:
				d.Errors++
			}
		}(cand)
	}
	wg.Wait()

	sort.Strings(d.Paths)
	return d
}

// ---------- built-in dictionaries (common Vault content in dev/prod infra) ----------

// envNames extend an app prefix ("app-prod/secret"); kept short on purpose.
// envMiddle are the most common env segments in the middle of a path
// ("app/prod/secret").
var envNames = []string{"prod", "production", "stage", "staging", "dev", "test", "qa", "uat"}

var envMiddle = []string{"prod", "staging", "dev", "test"}

// secretSuffixes are industry-common KV object names, used flat and as the
// last path segment under an application prefix. Generic on purpose: the
// built-in dictionary must work against any organization. Org-specific
// conventions belong in a -w wordlist, not here.
var secretSuffixes = []string{
	// application config
	"settings", "config", "configuration", "app-config", "app-settings",
	"application", "application-config", "application-settings",
	"common", "common-config", "global", "shared", "main", "default",
	// databases
	"db", "database", "db-connection", "db-credentials", "db-creds",
	"credentials", "creds", "datasource", "connection-strings",
	"postgres", "postgresql", "postgres-connection", "mysql", "mariadb",
	"mongo", "mongodb", "mssql", "oracle", "clickhouse",
	// caches, queues, search
	"redis", "redis-connection", "memcached",
	"kafka", "kafka-connection", "kafka-credentials",
	"rabbitmq", "rabbit-mq", "nats", "pulsar",
	"elastic", "elasticsearch", "opensearch", "elastic-connection", "search",
	// object storage / clouds
	"s3", "s3-connection", "s3-credentials", "s3-settings", "minio", "storage",
	"aws", "aws-credentials", "aws-keys", "gcp", "gcp-credentials",
	"azure", "azure-credentials",
	// auth / identity
	"auth", "auth-settings", "authentication", "oauth", "oauth2", "oidc", "saml",
	"sso", "jwt", "jwt-secret", "jwt-keys", "token", "tokens",
	"api-key", "api-keys", "api-keys-settings", "ldap", "ldap-auth",
	"active-directory", "keycloak",
	// mail & messaging
	"smtp", "smtp-connection", "mail", "mailer", "mail-sender",
	"sendgrid", "mailgun", "slack", "slack-webhook", "telegram", "telegram-bot",
	"webhook", "webhooks",
	// devops / ci-cd
	"github", "gitlab", "jenkins", "ansible", "terraform", "argocd",
	"external-secrets",
	// observability
	"grafana", "prometheus", "monitoring", "metrics", "sentry", "sentry-dsn", "datadog",
	// certs & crypto
	"cert", "certificate", "certificates", "tls", "ssl", "ca", "ca-cert",
	"ssh", "ssh-keys", "pki", "encryption-key", "gpg",
	// misc integrations
	"captcha", "recaptcha", "twilio", "stripe", "payment", "payments",
	"sms-gateway", "push", "firebase", "cloudflare", "yandex", "vk",
}

// appPrefixes are generic first-path-segment names: application and service
// names met most often in KV mounts across organizations.
var appPrefixes = []string{
	"app", "application", "api", "backend", "frontend", "web", "service",
	"services", "common", "core", "main", "default", "shared", "internal",
	"infra", "config", "admin", "dashboard", "portal",
	"auth", "sso", "identity", "accounts", "users",
	"gateway", "api-gateway",
	"payments", "billing", "checkout", "orders", "shop",
	"notifications", "mailer", "mail", "sms", "bot",
	"database", "postgres", "mysql", "redis", "kafka", "rabbitmq",
	"elastic", "storage", "s3", "analytics", "ml",
	"integration", "integrations", "connector", "sync", "worker", "jobs",
	"cron", "scheduler", "queue",
	"monitoring", "metrics", "grafana", "prometheus", "backup",
	"deploy", "gitlab", "jenkins", "ansible", "terraform", "vault",
	"secrets", "docker", "registry", "kubernetes", "mobile", "partner", "public", "crm",
}

// buildSecretCandidates generates KV path candidates from the generic
// dictionaries: flat names, app/name, app-env/name and app/env/name.
func buildSecretCandidates() []string {
	set := map[string]struct{}{}
	for _, s := range secretSuffixes {
		set[s] = struct{}{}
	}
	for _, a := range appPrefixes {
		set[a] = struct{}{}
		for _, s := range secretSuffixes {
			set[a+"/"+s] = struct{}{}
			// env as app-prefix suffix: "app-prod/secret"
			for _, e := range envNames {
				set[a+"-"+e+"/"+s] = struct{}{}
			}
			// env as middle path segment: "app/prod/secret"
			for _, e := range envMiddle {
				set[a+"/"+e+"/"+s] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// Small default set of role suffixes - keeps the default run fast (~200 candidates).
// Extend with --role-suffixes ('r,rw,prod-rw' or 'full') or a -w wordlist.
var roleSuffixes = []string{"", "-r", "-rw"}

// roleSuffixesFull is the extended set, selectable via --role-suffixes full.
var roleSuffixesFull = []string{
	"", "-r", "-rw", "-ro", "-stage", "-stage-r", "-stage-rw",
	"-admin", "-ci", "-deploy",
	"-prod", "-prod-r", "-prod-rw",
	"-dev", "-dev-r", "-dev-rw",
	"-test", "-test-r", "-test-rw",
	"-qa", "-uat",
}

// parseRoleSuffixes turns a comma-separated flag value into a suffix list:
// "r, rw, prod-rw" -> ["-r", "-rw", "-prod-rw"]; "full" -> extended set.
func parseRoleSuffixes(s string) []string {
	if s == "full" {
		return roleSuffixesFull
	}
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !strings.HasPrefix(p, "-") {
			p = "-" + p
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return roleSuffixes
	}
	return out
}

var roleGenericNames = []string{
	"admin", "root", "ci", "cd", "deploy", "gitlab", "gitlab-ci", "jenkins",
	"ansible", "terraform", "argocd", "eso", "external-secrets", "operator",
	"backup", "monitoring", "prometheus", "grafana", "vault-agent", "injector",
	"default", "users", "serviceaccount", "kubernetes",
}

func buildRoleCandidates(prefix string, suffixes []string) []string {
	set := map[string]struct{}{}
	for _, a := range appPrefixes {
		for _, s := range suffixes {
			set[prefix+a+s] = struct{}{}
		}
	}
	for _, g := range roleGenericNames {
		set[g] = struct{}{}
		if prefix != "" {
			set[prefix+g] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for r := range set {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}
