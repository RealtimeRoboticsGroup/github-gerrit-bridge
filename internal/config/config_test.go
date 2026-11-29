package config

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const full = `
listen: ":9000"
gerrit:
  url: https://gerrit.example.com/
  project: frc971/971-Robot-Code
  http_user: github-bridge
  http_password_file: /etc/bridge/gerrit-password
  mirror_dir: /var/cache/bridge/mirror.git
  ssh:
    address: gerrit.example.com:29418
    user: github-bridge
    key_file: /etc/bridge/id_ed25519
    known_hosts_file: /etc/bridge/known_hosts
    keepalive_interval: 30s
    watchdog: 1h
github:
  owner: frc971
  repo: 971-Robot-Code
  webhook_secret_file: /etc/bridge/webhook-secret
  token_file: /etc/bridge/github-token
  import_created_after: 2026-10-04T07:50:00Z
`

func TestParse(t *testing.T) {
	c, err := Parse([]byte(full))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":9000" {
		t.Errorf("Listen = %q", c.Listen)
	}
	if c.Gerrit.URL != "https://gerrit.example.com" {
		t.Errorf("URL not trimmed: %q", c.Gerrit.URL)
	}
	if c.Gerrit.SSH.KeepaliveInterval != 30*time.Second {
		t.Errorf("KeepaliveInterval = %v", c.Gerrit.SSH.KeepaliveInterval)
	}
	if c.Gerrit.SSH.Watchdog != time.Hour {
		t.Errorf("Watchdog = %v", c.Gerrit.SSH.Watchdog)
	}
	if want := time.Date(2026, 10, 4, 7, 50, 0, 0, time.UTC); !c.GitHub.ImportCreatedAfter.Equal(want) {
		t.Errorf("ImportCreatedAfter = %v", c.GitHub.ImportCreatedAfter)
	}
	// Defaults survive for keys that were not set.
	if c.Gerrit.SSH.KeepaliveCountMax != 3 || c.Workers != 4 || c.CI.TrustedGroup != "Verified Users" {
		t.Errorf("defaults lost: %+v", c)
	}
}

//go:embed example.yaml
var example []byte

func TestExample(t *testing.T) {
	if _, err := Parse(example); err != nil {
		t.Fatalf("example.yaml: %v", err)
	}
}

func TestUnknownKey(t *testing.T) {
	_, err := Parse([]byte(full + "  webhok_secret: oops\n"))
	if err == nil || !strings.Contains(err.Error(), "webhok_secret") {
		t.Fatalf("err = %v, want unknown-field error", err)
	}
}

func TestMissingRequired(t *testing.T) {
	_, err := Parse([]byte("gerrit:\n  url: https://g\n"))
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{"gerrit.project", "gerrit.ssh.key_file", "github.owner", "github.webhook_secret_file"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %s: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "gerrit.url") {
		t.Errorf("error mentions gerrit.url, which was set: %v", err)
	}
}

// The bridge checks it is not in CI's trusted group, so the group cannot
// be left out (sixth audit).
func TestTrustedGroupIsRequired(t *testing.T) {
	if _, err := Parse([]byte(full + "ci:\n  trusted_group: \"\"\n")); err == nil || !strings.Contains(err.Error(), "ci.trusted_group") {
		t.Errorf("err = %v", err)
	}
}

func TestCommitter(t *testing.T) {
	c, err := Parse([]byte(full + "  committer_name: Gerrit\n  committer_email: gerrit@example.com\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.GitHub.CommitterName != "Gerrit" || c.GitHub.CommitterEmail != "gerrit@example.com" {
		t.Errorf("committer = %q <%q>", c.GitHub.CommitterName, c.GitHub.CommitterEmail)
	}
	for _, bad := range []string{"  committer_email: \"a>b\"\n", "  committer_name: \"Eve <e@x>\"\n", "  committer_name: \"a\\nb\"\n"} {
		if _, err := Parse([]byte(full + bad)); err == nil || !strings.Contains(err.Error(), "committer") {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}

func TestExactlyOneToken(t *testing.T) {
	both := strings.Replace(full, "  token_file:", "  token_command: [gh, auth, token]\n  token_file:", 1)
	none := strings.Replace(full, "  token_file: /etc/bridge/github-token\n", "", 1)
	for name, in := range map[string]string{"both": both, "none": none} {
		if _, err := Parse([]byte(in)); err == nil || !strings.Contains(err.Error(), "token") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestWebhookSecretIsLong(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s")
	os.WriteFile(p, []byte(strings.Repeat("a", MinWebhookSecret-1)+"\n"), 0o600)
	if _, err := ReadWebhookSecret(p); err == nil {
		t.Error("short secret accepted")
	}
	os.WriteFile(p, []byte(strings.Repeat("a", MinWebhookSecret)+"\n"), 0o600)
	if s, err := ReadWebhookSecret(p); err != nil || len(s) != MinWebhookSecret {
		t.Errorf("ReadWebhookSecret = %q, %v", s, err)
	}
}

func TestReadSecret(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "s")
	os.WriteFile(p, []byte("  hunter2\n"), 0o600)
	if s, err := ReadSecret(p); err != nil || s != "hunter2" {
		t.Errorf("ReadSecret = %q, %v", s, err)
	}
	os.WriteFile(p, []byte("\n"), 0o600)
	if _, err := ReadSecret(p); err == nil {
		t.Error("empty secret accepted")
	}
}

func TestSafeDefaults(t *testing.T) {
	c, err := Parse([]byte(strings.Replace(full, "listen: \":9000\"\n", "", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != "127.0.0.1:8080" || c.ResyncInterval != 30*time.Minute {
		t.Errorf("listen %q, resync %v", c.Listen, c.ResyncInterval)
	}
	if want := []string{"Service Users", "Administrators"}; strings.Join(c.Identity.NeverGroups, ",") != strings.Join(want, ",") {
		t.Errorf("never_groups = %q", c.Identity.NeverGroups)
	}
}

func TestGerritURLMustBeHTTPS(t *testing.T) {
	for url, ok := range map[string]bool{"http://gerrit.example.com": false, "http://127.0.0.1:18080/gerrit": true, "http://localhost:8080": false, "https://gerrit.example.com": true,
		"https://u:p@gerrit.example.com": false, "https://gerrit.example.com/?x=1": false, "https://gerrit.example.com/#f": false, "ftp://127.0.0.1": false, "https:///gerrit": false} {
		_, err := Parse([]byte(strings.Replace(full, "https://gerrit.example.com/", url, 1)))
		if (err == nil) != ok {
			t.Errorf("%s: err = %v", url, err)
		}
	}
}

func TestBuildkiteURLMustBeHTTPS(t *testing.T) {
	bk := "ci:\n  buildkite:\n    organization: o\n    pipeline: p\n    token_file: /x\n    api_url: %s\n"
	for url, ok := range map[string]bool{"http://buildkite.example.com": false, "http://127.0.0.1:18090": true, "https://api.buildkite.com": true,
		"https://u:p@api.buildkite.com": false, "https://api.buildkite.com/?q": false} {
		_, err := Parse([]byte(full + fmt.Sprintf(bk, url)))
		if (err == nil) != ok {
			t.Errorf("%s: err = %v", url, err)
		}
	}
}

func TestWebhookAllowedNetworks(t *testing.T) {
	_, err := Parse([]byte(full + "  webhook_allowed_networks: [140.82.112.0/20, nonsense]\n"))
	if err == nil || !strings.Contains(err.Error(), "webhook_allowed_networks") {
		t.Errorf("err = %v", err)
	}
}

func TestLooseSecret(t *testing.T) {
	dir := t.TempDir()
	tight, loose := filepath.Join(dir, "tight"), filepath.Join(dir, "loose")
	os.WriteFile(tight, []byte("s"), 0o600)
	os.WriteFile(loose, []byte("s"), 0o644)
	os.Chmod(loose, 0o644)
	if LooseSecret(tight) || !LooseSecret(loose) {
		t.Errorf("tight %v, loose %v", LooseSecret(tight), LooseSecret(loose))
	}
}

// The status page tells when the bridge is starved: only on loopback.
func TestStatusListenIsLoopbackOnly(t *testing.T) {
	for addr, ok := range map[string]bool{"": true, "127.0.0.1:8081": true, "[::1]:8081": true, "localhost:8081": false,
		":8081": false, "0.0.0.0:8081": false, "192.0.2.1:8081": false, "127.0.0.1": false} {
		c, err := Parse([]byte(strings.Replace(full, "listen: \":9000\"\n", "listen: \":9000\"\nstatus_listen: \""+addr+"\"\n", 1)))
		if (err == nil) != ok {
			t.Errorf("status_listen %q: %v", addr, err)
		}
		if err == nil && c.StatusListen != addr {
			t.Errorf("status_listen %q read as %q", addr, c.StatusListen)
		}
	}
}

// status_resync is off unless set, and needs the status page.
func TestStatusResync(t *testing.T) {
	c, err := Parse([]byte(full))
	if err != nil || c.StatusResync {
		t.Errorf("default: %v %v", c.StatusResync, err)
	}
	with := strings.Replace(full, "listen: \":9000\"\n", "listen: \":9000\"\nstatus_listen: \"127.0.0.1:8081\"\nstatus_resync: true\n", 1)
	if c, err := Parse([]byte(with)); err != nil || !c.StatusResync {
		t.Errorf("status_resync: true: %v %v", c, err)
	}
	without := strings.Replace(full, "listen: \":9000\"\n", "listen: \":9000\"\nstatus_resync: true\n", 1)
	if _, err := Parse([]byte(without)); err == nil || !strings.Contains(err.Error(), "status_resync needs status_listen") {
		t.Errorf("status_resync without status_listen: %v", err)
	}
}

func TestUserApp(t *testing.T) {
	app := full + `  user_app:
    client_id: Iv1.abc
    client_secret_file: /etc/bridge/app-secret
    public_url: https://bridge.example.com
    tokens_file: /var/lib/bridge/user-tokens
    key_file: /etc/bridge/user-tokens-key
`
	c, err := Parse([]byte(app))
	if err != nil {
		t.Fatal(err)
	}
	if a := c.GitHub.UserApp; a == nil || a.ClientID != "Iv1.abc" || a.PublicURL != "https://bridge.example.com" || a.KeyFile != "/etc/bridge/user-tokens-key" {
		t.Errorf("user_app = %+v", c.GitHub.UserApp)
	}
	for _, bad := range []struct{ from, to, want string }{
		{"    key_file: /etc/bridge/user-tokens-key\n", "", "github.user_app.key_file is required"},
		{"https://bridge.example.com", "http://bridge.example.com", "github.user_app.public_url must be https"},
		{"    client_id: Iv1.abc\n", "", "github.user_app.client_id is required"},
	} {
		if _, err := Parse([]byte(strings.Replace(app, bad.from, bad.to, 1))); err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("%q: err %v, want %q", bad.want, err, bad.want)
		}
	}
	if c, err := Parse([]byte(strings.Replace(app, "https://bridge.example.com", "http://127.0.0.1:18081", 1))); err != nil || c.GitHub.UserApp.PublicURL != "http://127.0.0.1:18081" {
		t.Errorf("loopback: %v", err)
	}
}

const userApp = `
  user_app:
    client_id: Iv1.abc
    client_secret_file: /etc/bridge/app-secret
    public_url: https://bridge.example.com
    tokens_file: /var/lib/bridge/tokens
    key_file: /etc/bridge/tokens-key
`

func TestBranchOwner(t *testing.T) {
	c, err := Parse([]byte(full))
	if err != nil {
		t.Fatal(err)
	}
	if c.BranchOwner != OwnerGerrit || c.GitHubOwned() {
		t.Errorf("default owner = %q, GitHubOwned %v; want gerrit", c.BranchOwner, c.GitHubOwned())
	}
	c, err = Parse([]byte(full + userApp + "branch_owner: github\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !c.GitHubOwned() {
		t.Error("branch_owner github is not GitHubOwned")
	}
	// Under Gerrit's path, when it has one.
	underPath := strings.Replace(full, "url: https://gerrit.example.com/\n", "url: https://gerrit.example.com/gerrit/\n", 1)
	for _, u := range []string{"https://gerrit.example.com/gerrit/bridge", "https://gerrit.example.com/gerrit"} {
		if _, err := Parse([]byte(underPath + userApp + "branch_owner: github\nci:\n  checks_url: " + u + "\n")); err != nil {
			t.Errorf("checks_url %s under Gerrit's path: %v", u, err)
		}
	}
	// Same origin as Gerrit: browsers send their Gerrit session along.
	if _, err := Parse([]byte(full + userApp + "branch_owner: github\nci:\n  checks_url: https://gerrit.example.com/bridge\n")); err != nil {
		t.Errorf("checks_url under Gerrit's origin: %v", err)
	}
	if c, err := Parse([]byte(full + userApp + "branch_owner: github\nci:\n  github_workflow: ci.yml\n")); err != nil || c.CI.GitHubWorkflow != "ci.yml" {
		t.Errorf("github_workflow with github: %v", err)
	}
	for name, cfg := range map[string]string{
		"github_workflow with gerrit":  full + "ci:\n  github_workflow: ci.yml\n",
		"unknown owner":                full + "branch_owner: gitlab\n",
		"no user app":                  full + "branch_owner: github\n",
		"buildkite with github":        full + userApp + "branch_owner: github\nci:\n  buildkite:\n    organization: o\n    pipeline: p\n    token_file: /t\n",
		"checks_url on another origin": full + userApp + "branch_owner: github\nci:\n  checks_url: https://bridge.example.com\n",
		"checks_url on another port":   full + userApp + "branch_owner: github\nci:\n  checks_url: https://gerrit.example.com:8443/bridge\n",
		"checks_url on another scheme": full + userApp + "branch_owner: github\nci:\n  checks_url: http://gerrit.example.com/bridge\n",
		"checks_url without buildkite": full + "ci:\n  checks_url: https://gerrit.example.com/bridge\n",
		// Gerrit's session cookie is for its path: "/gerrit-bridge" is
		// beside "/gerrit", not under it.
		"checks_url beside Gerrit's path":          underPath + userApp + "branch_owner: github\nci:\n  checks_url: https://gerrit.example.com/gerrit-bridge\n",
		"checks_url with credentials":              full + userApp + "branch_owner: github\nci:\n  checks_url: https://u:p@gerrit.example.com/bridge\n",
		"checks_url with a query":                  full + userApp + "branch_owner: github\nci:\n  checks_url: https://gerrit.example.com/bridge?x\n",
		"gerrit-owned checks_url, with a fragment": full + "ci:\n  buildkite:\n    organization: o\n    pipeline: p\n    token_file: /t\n  checks_url: https://bridge.example.com/#x\n",
	} {
		if _, err := Parse([]byte(cfg)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

// identity.ldap: off unless set (AOS's config is unchanged), defaulted
// when set, and only an ldaps:// URL with a base DN.
func TestIdentityLDAP(t *testing.T) {
	c, err := Parse([]byte(full))
	if err != nil || c.Identity.LDAP != nil {
		t.Fatalf("unset: %+v %v", c.Identity.LDAP, err)
	}
	c, err = Parse([]byte(full + `identity:
  match_usernames: false
  ldap:
    url: ldaps://ldap.spacecookies.dev:636
    ca_file: /etc/github-bridge/ldap-ca.pem
    base_dn: ou=People,dc=spacecookies,dc=dev
`))
	if err != nil {
		t.Fatal(err)
	}
	if l := c.Identity.LDAP; l.ObjectClass != "githubAccount" || l.Refresh != 5*time.Minute || l.CAFile != "/etc/github-bridge/ldap-ca.pem" || c.Identity.MatchesUsernames() {
		t.Errorf("%+v, match usernames %v", l, c.Identity.MatchesUsernames())
	}
	// Without match_usernames said, it is off: the directory is the only
	// mapping.
	c, err = Parse([]byte(full + "identity:\n  ldap:\n    url: ldaps://ldap.spacecookies.dev\n    base_dn: dc=x\n"))
	if err != nil || c.Identity.MatchesUsernames() {
		t.Errorf("match usernames %v with LDAP (%v)", c.Identity.MatchesUsernames(), err)
	}
	// The limits themselves are allowed.
	for _, d := range []string{"10s", "1h"} {
		if _, err := Parse([]byte(full + "identity:\n  ldap:\n    url: ldaps://ldap.spacecookies.dev\n    base_dn: dc=x\n    refresh_interval: " + d + "\n")); err != nil {
			t.Errorf("refresh %s: %v", d, err)
		}
	}
	for _, bad := range []string{
		"  ldap:\n    url: ldap://ldap.spacecookies.dev\n    base_dn: dc=x\n",
		"  match_usernames: true\n  ldap:\n    url: ldaps://ldap.spacecookies.dev\n    base_dn: dc=x\n",
		"  github_to_gerrit:\n    octocat: ocat\n  ldap:\n    url: ldaps://ldap.spacecookies.dev\n    base_dn: dc=x\n",
		"  ldap:\n    url: ldaps://ldap.spacecookies.dev\n",
		"  ldap:\n    base_dn: dc=x\n",
		"  ldap:\n    url: ldaps://ldap.spacecookies.dev\n    base_dn: dc=x\n    refresh_interval: 1s\n",
		"  ldap:\n    url: ldaps://ldap.spacecookies.dev\n    base_dn: dc=x\n    refresh_interval: 2h\n",
		"  ldap:\n    url: ldaps://ldap.spacecookies.dev\n    base_dn: dc=x\n    refresh_interval: 1h0m1s\n",
		"  ldap:\n    url: ldaps://ldap.spacecookies.dev\n    base_dn: dc=x\n    refresh_interval: 9s\n",
		"  never_groups: [Administrators]\n  ldap:\n    url: ldaps://ldap.spacecookies.dev\n    base_dn: dc=x\n",
	} {
		if _, err := Parse([]byte(full + "identity:\n" + bad)); err == nil {
			t.Errorf("accepted:\n%s", bad)
		}
	}
}

// never_groups' default stands without identity.ldap (AOS's config is
// unchanged), and an explicit list, empty or not, is kept.
func TestNeverGroupsDefault(t *testing.T) {
	for in, want := range map[string]string{
		"": "Service Users,Administrators",
		"identity:\n  github_to_gerrit:\n    a: b\n": "Service Users,Administrators",
		"identity:\n  never_groups: []\n":            "",
		"identity:\n  never_groups: [Bots]\n":        "Bots",
	} {
		c, err := Parse([]byte(full + in))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(c.Identity.NeverGroups, ","); got != want {
			t.Errorf("%q: never_groups %q, want %q", in, got, want)
		}
	}
	c, err := Parse([]byte(full + "identity:\n  ldap:\n    url: ldaps://ldap.spacecookies.dev\n    base_dn: dc=x\n"))
	if err != nil || len(c.Identity.NeverGroups) != 0 {
		t.Errorf("with LDAP: %v %v", c.Identity.NeverGroups, err)
	}
}

// An empty never_groups: (every entry commented out) is none, as on
// main; not there at all, the default (fifteenth review: the default came
// back).
func TestEmptyNeverGroupsKeyMeansNone(t *testing.T) {
	c, err := Parse([]byte(full + "identity:\n  never_groups:\n  # - Service Users\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Identity.NeverGroups) != 0 {
		t.Errorf("never_groups = %q, want none", c.Identity.NeverGroups)
	}
	if c, err = Parse([]byte(full)); err != nil || !slices.Equal(c.Identity.NeverGroups, []string{"Service Users", "Administrators"}) {
		t.Errorf("unset: %q %v", c.Identity.NeverGroups, err)
	}
	// Changing one config's never changes the next's default.
	c.Identity.NeverGroups[0] = "Changed"
	if c, err = Parse([]byte(full)); err != nil || c.Identity.NeverGroups[0] != "Service Users" {
		t.Errorf("default shared: %q %v", c.Identity.NeverGroups, err)
	}
}

// github.stacks is true unless set false (docs/no-stacks.md).
func TestStacks(t *testing.T) {
	for in, want := range map[string]bool{"": true, "  stacks: true\n": true, "  stacks: false\n": false} {
		c, err := Parse([]byte(full + in))
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if got := c.GitHub.UseStacks(); got != want {
			t.Errorf("%q: UseStacks() = %v, want %v", in, got, want)
		}
	}
}
