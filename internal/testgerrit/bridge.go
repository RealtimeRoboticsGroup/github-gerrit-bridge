package testgerrit

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/AustinSchuh/github-gerrit-bridge/internal/gerrit"
	"github.com/AustinSchuh/github-gerrit-bridge/internal/gitmirror"
)

// BridgeGroup is the group the bridge account is in; refs/bridge/* is
// visible to it alone.
const BridgeGroup = "GitHub Bridge"

// GitHubOwnedGroup and GitHubOwnedAccount are a GitHub-owned project's
// bridge's own: only it has Maintain Server, which a Gerrit-owned bridge
// (as AOS's) never needs (thirteenth review: they shared one account).
const (
	GitHubOwnedGroup   = "GitHub Bridge (GitHub-owned)"
	GitHubOwnedAccount = "github-bridge-gh"
)

// TrustedGroup is the CI group from design §6.5. The bridge is not in it.
const TrustedGroup = "Verified Users"

// SubmitGroup may submit, as on AOS: not every registered user. Submit
// also lets one rebase anyone's change on behalf of its uploader, which
// CI must not take for the uploader's own work.
const SubmitGroup = "Submitters"

// Env is a project set up the way the bridge expects a real one to be.
type Env struct {
	Project string
	Bridge  *User
	// Alice is a trusted (CI-verified) developer; Bob is not.
	Alice, Bob *User
}

// SetupBridge creates project with the bridge's accounts, groups, ACLs and
// labels. It is not idempotent: call it once, on a fresh site.
func (s *Server) SetupBridge(ctx context.Context, project string) (*Env, error) {
	// AOS's groups and access rules, and the bridge's group.
	if err := s.ConfigureAllProjects(ctx); err != nil {
		return nil, err
	}
	var err error
	e := &Env{Project: project}
	// Not in Service Users, whose members may vote Verified: the bridge's
	// own group gets just the capabilities it needs (GrantRunAs).
	if e.Bridge, err = s.CreateUser(ctx, "github-bridge", "GitHub Bridge", BridgeGroup); err != nil {
		return nil, err
	}
	if e.Alice, err = s.CreateUser(ctx, "alice", "Alice Trusted", TrustedGroup, SubmitGroup); err != nil {
		return nil, err
	}
	if e.Bob, err = s.CreateUser(ctx, "bob", "Bob Newcomer"); err != nil {
		return nil, err
	}
	if err := s.CreateProject(ctx, project); err != nil {
		return nil, fmt.Errorf("project %s: %w", project, err)
	}
	if err := s.ConfigureProject(ctx, project); err != nil {
		return nil, err
	}
	if err := s.GrantRunAs(ctx, project); err != nil {
		return nil, err
	}
	return e, nil
}

// WriteBridgeConfig writes a bridge config, and the secrets it names, into
// dir, for running cmd/bridge against this server and GitHub repo
// owner/repo.
func (s *Server) WriteBridgeConfig(dir string, e *Env, owner, repo string, listen string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	kh, err := s.KnownHostsLine()
	if err != nil {
		return "", err
	}
	secret := make([]byte, 16)
	rand.Read(secret)
	// A separate peer key, so imports from GitHub are owned by the mapped
	// user (suexec, design §5.2).
	peer, err := s.CreatePeerKey()
	if err != nil {
		return "", err
	}
	files := map[string]string{
		"gerrit-http-password": e.Bridge.HTTPPassword + "\n",
		"id_ed25519":           string(e.Bridge.PrivateKeyPEM),
		"known_hosts":          kh + "\n",
		"webhook-secret":       fmt.Sprintf("%x\n", secret),
		"peer_key":             string(peer),
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			return "", err
		}
	}
	return s.WriteProjectConfig(dir, ProjectConfig{
		File: "config.yaml", Project: e.Project, Owner: owner, Repo: repo, Listen: listen,
		Identity: map[string]string{owner: "alice"}, ResyncInterval: time.Minute,
	})
}

// WriteSecrets writes a bridge account's secret files into dir, named
// with prefix (see ProjectConfig.Secrets): its HTTP password and SSH key,
// a peer key of its own, and a webhook secret of its own.
func (s *Server) WriteSecrets(dir, prefix string, u *User) error {
	peer, err := s.CreatePeerKey()
	if err != nil {
		return err
	}
	secret := make([]byte, 16)
	if _, err := rand.Read(secret); err != nil {
		return err
	}
	for name, content := range map[string]string{
		"gerrit-http-password": u.HTTPPassword + "\n",
		"id_ed25519":           string(u.PrivateKeyPEM),
		"webhook-secret":       fmt.Sprintf("%x\n", secret),
		"peer_key":             string(peer),
	} {
		if err := os.WriteFile(filepath.Join(dir, prefix+name), []byte(content), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// ProjectConfig describes a bridge config written by WriteProjectConfig.
type ProjectConfig struct {
	File, Project, Owner, Repo, Listen string
	// Account is the bridge's Gerrit account ("github-bridge" if empty),
	// and Secrets the prefix of its secret files in the directory
	// (gerrit-http-password, id_ed25519, peer_key, webhook-secret): ""
	// for the first bridge's.
	Account, Secrets string
	// StatusListen, if set, is where the bridge serves its status page.
	StatusListen string
	// Identity maps GitHub logins to Gerrit usernames.
	Identity           map[string]string
	ImportCreatedAfter time.Time
	ResyncInterval     time.Duration
	// TokenUser is the gh account whose token the bridge uses (the bot);
	// empty means gh's active account.
	TokenUser string
	// CIAccount is CI's Gerrit username.
	CIAccount string
	// Buildkite is the (fake) Buildkite API URL CI uses, organization
	// "test", pipeline "ci"; empty means none. The bridge then serves
	// Gerrit's Checks tab at http://Listen.
	Buildkite string
	// GitHubOwned makes GitHub own the branches (branch_owner: github,
	// design §3.1). It needs UserApp.
	GitHubOwned bool
	// GitHubWorkflow is ci.github_workflow: the GitHub Actions workflow
	// the bridge may run on a PR's branch.
	GitHubWorkflow string
	// NoStacks is github.stacks false (docs/no-stacks.md).
	NoStacks bool
	// GerritURL, if set, is the Gerrit URL the bridge uses instead of the
	// server's own (a front proxy), and ChecksURL where browsers fetch
	// its Checks tab (under GerritURL's path, where GitHub owns).
	GerritURL, ChecksURL string
	// UserApp is the linking GitHub App (github.user_app).
	UserApp *UserApp
}

// UserApp is a bridge config's github.user_app.
type UserApp struct {
	ClientID, ClientSecretFile, PublicURL, TokensFile, KeyFile string
}

// WriteProjectConfig writes a bridge config for one project into dir,
// using the credentials WriteBridgeConfig put there. Each project gets its
// own mirror directory.
func (s *Server) WriteProjectConfig(dir string, c ProjectConfig) (string, error) {
	account := cmp.Or(c.Account, "github-bridge")
	gerritURL := s.URL
	if c.GerritURL != "" {
		gerritURL = c.GerritURL
	}
	var b strings.Builder
	fmt.Fprintf(&b, `# Generated by testgerrit for a local test Gerrit. Do not use in production.
listen: %q
resync_interval: %s
gerrit:
  url: %s
  project: %s
  http_user: %s
  http_password_file: %s
  mirror_dir: %s
  ssh:
    address: %s
    user: %s
    key_file: %s
    peer_key_file: %s
    known_hosts_file: %s
github:
  owner: %s
  repo: %s
  webhook_secret_file: %s
  token_command: [%s]
`, c.Listen, c.ResyncInterval, gerritURL, c.Project, account, filepath.Join(dir, c.Secrets+"gerrit-http-password"),
		filepath.Join(dir, c.Project+"-mirror.git"), s.SSHAddr, account, filepath.Join(dir, c.Secrets+"id_ed25519"),
		filepath.Join(dir, c.Secrets+"peer_key"), filepath.Join(dir, "known_hosts"), c.Owner, c.Repo, filepath.Join(dir, c.Secrets+"webhook-secret"), tokenCommand(c.TokenUser))
	if !c.ImportCreatedAfter.IsZero() {
		fmt.Fprintf(&b, "  import_created_after: %s\n", c.ImportCreatedAfter.UTC().Format(time.RFC3339))
	}
	if a := c.UserApp; a != nil {
		fmt.Fprintf(&b, "  user_app:\n    client_id: %s\n    client_secret_file: %s\n    public_url: %s\n    tokens_file: %s\n    key_file: %s\n",
			a.ClientID, a.ClientSecretFile, a.PublicURL, a.TokensFile, a.KeyFile)
	}
	if c.NoStacks {
		b.WriteString("  stacks: false\n")
	}
	if c.GitHubOwned {
		b.WriteString("branch_owner: github\n")
	}
	b.WriteString("identity:\n  github_to_gerrit:\n")
	for gh, user := range c.Identity {
		fmt.Fprintf(&b, "    %s: %s\n", gh, user)
	}
	fmt.Fprintf(&b, "ci:\n  trusted_group: %s\n", TrustedGroup)
	if c.CIAccount != "" {
		fmt.Fprintf(&b, "  account: %s\n", c.CIAccount)
	}
	if c.Buildkite != "" {
		tok := filepath.Join(dir, "buildkite-token")
		if err := os.WriteFile(tok, []byte("fake\n"), 0o600); err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "  buildkite:\n    api_url: %s\n    organization: test\n    pipeline: ci\n    token_file: %s\n  checks_url: http://%s\n",
			c.Buildkite, tok, c.Listen)
	}
	if c.ChecksURL != "" {
		fmt.Fprintf(&b, "  checks_url: %s\n", c.ChecksURL)
	}
	if c.GitHubWorkflow != "" {
		fmt.Fprintf(&b, "  github_workflow: %s\n", c.GitHubWorkflow)
	}
	if c.StatusListen != "" {
		fmt.Fprintf(&b, "status_listen: %q\n", c.StatusListen)
	}
	path := filepath.Join(dir, c.File)
	return path, os.WriteFile(path, []byte(b.String()), 0o600)
}

// AddPeerKey lets key log in as Gerrit's peer daemon user (SSH user
// "Gerrit Code Review"), which may run `suexec --as <user> -- <command>`.
// Gerrit rereads the file when it changes.
//
// The file format is not authorized_keys: each line is the base64 key blob
// and an optional one-word comment, with no key type. A line with more
// fields makes Gerrit silently ignore the whole file.
func (s *Server) AddPeerKey(key ssh.PublicKey, comment string) error {
	f, err := os.OpenFile(filepath.Join(s.Site, "etc", "peer_keys"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "%s %s\n", base64.StdEncoding.EncodeToString(key.Marshal()), strings.Join(strings.Fields(comment), "_"))
	return err
}

// CreatePeerKey generates a key, registers it in etc/peer_keys and returns
// the private key in OpenSSH PEM form.
func (s *Server) CreatePeerKey() ([]byte, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, err
	}
	if err := s.AddPeerKey(signer.PublicKey(), "bridge-peer"); err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(priv, "bridge-peer")
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(block), nil
}

func (s *Server) groupID(ctx context.Context, name string) (string, error) {
	var g struct {
		ID string `json:"id"`
	}
	err := s.Admin.Do(ctx, http.MethodGet, "groups/"+url.PathEscape(name), nil, &g)
	return g.ID, err
}

// ConfigureProject sets up project the way the bridge expects (and the
// way the real site should be): AOS's own project.config (labels, submit
// requirements, Verified for Service Users), plus what the bridge needs
// (BridgeProject).
func (s *Server) ConfigureProject(ctx context.Context, project string) error {
	return s.ConfigureProjectFor(ctx, project, BridgeGroup)
}

// ConfigureProjectFor is ConfigureProject for the bridge whose group is
// group.
func (s *Server) ConfigureProjectFor(ctx context.Context, project, group string) error {
	return s.WriteAccess(ctx, project, "Configure like AOS, plus the bridge's", AOSProject,
		append(append([][]string{}, ProjectFor314...), BridgeProjectFor(group)...))
}

// GrantRunAs gives the bridge group the global capabilities the bridge
// needs, and no more (design §7.1): Run As, which /submit, votes and
// mirrored edits use, and Stream Events. It is idempotent, and brings an
// older site in line: the bridge leaves Service Users, and the
// administrators' abandon and WIP grants move from All-Projects to
// project.
func (s *Server) GrantRunAs(ctx context.Context, project string) error {
	return s.GrantRunAsTo(ctx, project, BridgeGroup)
}

// GrantRunAsTo is GrantRunAs for the bridge whose group is group.
func (s *Server) GrantRunAsTo(ctx context.Context, project, group string) error {
	bridge, err := s.groupID(ctx, group)
	if err != nil {
		return err
	}
	admins, err := s.groupID(ctx, "Administrators")
	if err != nil {
		return err
	}
	allow := map[string]any{"rules": map[string]any{bridge: map[string]any{"action": "ALLOW"}}}
	if err := s.Admin.Do(ctx, http.MethodPost, "projects/All-Projects/access", map[string]any{
		"add": map[string]any{"GLOBAL_CAPABILITIES": map[string]any{"permissions": map[string]any{
			"runAs": allow, "streamEvents": allow,
		}}},
		"remove": map[string]any{"refs/*": map[string]any{"permissions": map[string]any{
			"abandon":        map[string]any{"rules": map[string]any{admins: map[string]any{}}},
			"toggleWipState": map[string]any{"rules": map[string]any{admins: map[string]any{}}},
		}}},
	}, nil); err != nil {
		return err
	}
	// The bridge never matches administrators to GitHub logins
	// (identity.never_groups), so it must see who they are: Gerrit hides
	// Administrators from non-members otherwise.
	if err := s.Admin.Do(ctx, http.MethodPut, "groups/Administrators/options", map[string]any{"visible_to_all": true}, nil); err != nil {
		return fmt.Errorf("making Administrators visible: %w", err)
	}
	err = s.Admin.Do(ctx, http.MethodDelete, "groups/"+url.PathEscape("Service Users")+"/members/github-bridge", nil, nil)
	if ge := (*gerrit.Error)(nil); err != nil && !(errors.As(err, &ge) && ge.Status == http.StatusNotFound) {
		return fmt.Errorf("leaving Service Users: %w", err)
	}
	// Administrators may abandon anyone's change through Administrate
	// Server, which Gerrit does not apply to a user the bridge acts as
	// (Run-As): closing a PR on GitHub, which abandons its change as the
	// closer, needs the explicit grant. AOS needs it too. The same for
	// toggling work in progress (a PR's draft state). Only on the bridged
	// project's branches: whoever the bridge acts as has them.
	return s.Admin.Do(ctx, http.MethodPost, "projects/"+url.PathEscape(project)+"/access", map[string]any{
		"add": map[string]any{"refs/heads/*": map[string]any{"permissions": map[string]any{
			"abandon":        map[string]any{"rules": map[string]any{admins: map[string]any{"action": "ALLOW"}}},
			"toggleWipState": map[string]any{"rules": map[string]any{admins: map[string]any{"action": "ALLOW"}}},
		}}},
	}, nil)
}

// GrantGitHubOwned sets project up for a bridge that follows GitHub's
// branches (design §3.1, setup checklist): on its refs/heads/*, the
// bridge's group may push with force, forge author and committer, push
// merge commits, abandon and rebase (on the uploader's behalf, for the
// chain above a merge without stacks: docs/no-stacks.md), and nobody may
// submit; and the bridge's group has Maintain Server, for marking
// changes merged whose merge commit lost its Change-Id. It is idempotent.
func (s *Server) GrantGitHubOwned(ctx context.Context, project, group string) error {
	bridge, err := s.groupID(ctx, group)
	if err != nil {
		return err
	}
	shared, err := s.groupID(ctx, BridgeGroup)
	if err != nil {
		return err
	}
	allow := map[string]any{"rules": map[string]any{bridge: map[string]any{"action": "ALLOW"}}}
	in := map[string]any{
		"add": map[string]any{"GLOBAL_CAPABILITIES": map[string]any{"permissions": map[string]any{"maintainServer": allow}}},
	}
	if shared != bridge {
		// Not the Gerrit-owned bridges' group, which had it once.
		in["remove"] = map[string]any{"GLOBAL_CAPABILITIES": map[string]any{"permissions": map[string]any{
			"maintainServer": map[string]any{"rules": map[string]any{shared: map[string]any{}}}}}}
	}
	if err := s.Admin.Do(ctx, http.MethodPost, "projects/All-Projects/access", in, nil); err != nil {
		return fmt.Errorf("Maintain Server: %w", err)
	}
	return s.Admin.Do(ctx, http.MethodPost, "projects/"+url.PathEscape(project)+"/access", map[string]any{
		"add": map[string]any{"refs/heads/*": map[string]any{"permissions": map[string]any{
			"push":           map[string]any{"rules": map[string]any{bridge: map[string]any{"action": "ALLOW", "force": true}}},
			"forgeAuthor":    allow,
			"forgeCommitter": allow,
			"pushMerge":      allow,
			"abandon":        allow,
			"rebase":         allow,
			"submit":         map[string]any{"rules": map[string]any{"global:Registered-Users": map[string]any{"action": "BLOCK"}}},
		}}},
	}, nil)
}

// ProjectExists reports whether project exists.
func (s *Server) ProjectExists(ctx context.Context, project string) (bool, error) {
	err := s.Admin.Do(ctx, http.MethodGet, "projects/"+url.PathEscape(project), nil, nil)
	var ge *gerrit.Error
	if errors.As(err, &ge) && ge.Status == http.StatusNotFound {
		return false, nil
	}
	return err == nil, err
}

// MirrorProject creates project, configured for the bridge, with the
// branch of a GitHub repository as its main: the starting point of a site
// that owns that repository's main from then on.
func (s *Server) MirrorProject(ctx context.Context, project, repoURL, token, branch string) error {
	if err := s.Admin.Do(ctx, http.MethodPut, "projects/"+url.PathEscape(project), map[string]any{"create_empty_commit": false}, nil); err != nil {
		return fmt.Errorf("project %s: %w", project, err)
	}
	if err := s.ConfigureProject(ctx, project); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(s.Site), "seed-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	git := func(env []string, args ...string) error {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = tmp
		cmd.Env = append(append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"), env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %w: %s", args[0], err, out)
		}
		return nil
	}
	cfgGH, envGH := gitmirror.HTTPCredentials("https://github.com", "x-access-token", token)
	cfgG, envG := gitmirror.HTTPCredentials(s.URL, "admin", s.Admin.Password)
	if err := git(nil, "init", "-q", "--bare"); err != nil {
		return err
	}
	if err := git(envGH, "-c", cfgGH[0], "fetch", "-q", repoURL, "+refs/heads/"+branch+":refs/heads/"+branch); err != nil {
		return err
	}
	return git(envG, "-c", cfgG[0], "push", "-q", s.URL+"/a/"+project, "refs/heads/"+branch+":refs/heads/"+branch)
}

// EditProjectConfig changes project.config on refs/meta/config the way an
// administrator would: each edit is the arguments to
// `git config -f project.config`. Unchanged configs are not pushed.
func (s *Server) EditProjectConfig(ctx context.Context, project, message string, edits [][]string) error {
	tmp, err := os.MkdirTemp(filepath.Dir(s.Site), "meta-config-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	helper, env := gitmirror.HTTPCredentials(s.URL, "admin", s.Admin.Password)
	git := func(args ...string) error {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", helper[0]}, args...)...)
		cmd.Dir = tmp
		cmd.Env = append(append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
			"GIT_AUTHOR_NAME=Administrator", "GIT_AUTHOR_EMAIL=admin@example.com",
			"GIT_COMMITTER_NAME=Administrator", "GIT_COMMITTER_EMAIL=admin@example.com"), env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %w: %s", args[0], err, out)
		}
		return nil
	}
	remote := s.URL + "/a/" + project
	if err := git("init", "-q"); err != nil {
		return err
	}
	if err := git("fetch", "-q", remote, "refs/meta/config"); err != nil {
		return err
	}
	if err := git("checkout", "-q", "FETCH_HEAD"); err != nil {
		return err
	}
	for _, e := range edits {
		err := git(append([]string{"config", "-f", "project.config"}, e...)...)
		if err != nil && !(len(e) > 0 && e[0] == "--unset-all") { // unsetting nothing is fine
			return err
		}
	}
	if err := git("diff", "--quiet"); err == nil {
		return nil
	}
	if err := git("commit", "-q", "-am", message); err != nil {
		return err
	}
	return git("push", "-q", remote, "HEAD:refs/meta/config")
}

// AddEmail gives username another (confirmed) email address, so commits
// with it may be pushed as that user. Existing addresses are fine.
func (s *Server) AddEmail(ctx context.Context, username, email string) error {
	// Gerrit decodes "+" in a path as a space, so escape it too.
	escaped := strings.ReplaceAll(url.PathEscape(email), "+", "%2B")
	err := s.Admin.Do(ctx, http.MethodPut, "accounts/"+url.PathEscape(username)+"/emails/"+escaped,
		map[string]any{"no_confirmation": true}, nil)
	var ge *gerrit.Error
	if errors.As(err, &ge) && ge.Status == http.StatusConflict {
		return nil
	}
	return err
}

// ReindexOpenChanges recomputes the stored submit requirement results of
// project's open changes, after its config changed.
func (s *Server) ReindexOpenChanges(ctx context.Context, project string) error {
	cs, err := s.Admin.QueryChanges(ctx, "project:"+gerrit.QueryString(project)+" status:open")
	if err != nil {
		return err
	}
	for _, c := range cs {
		if err := s.Admin.Do(ctx, http.MethodPost, fmt.Sprintf("changes/%d/index", c.Number), nil, nil); err != nil {
			return err
		}
	}
	return nil
}

func tokenCommand(user string) string {
	if user == "" {
		return "gh, auth, token"
	}
	return "gh, auth, token, --user, " + user
}

// GitHubUser is a Gerrit account the way Gerrit's github plugin creates
// them: username = GitHub login, email = the person's address.
type GitHubUser struct {
	Login, Email string
	Trusted      bool // in Verified Users, so CI builds their uploads
}

// EnsureGitHubUser creates u's account if it does not exist, makes Email
// its preferred address (taking it from any other account first, since an
// address can belong to only one), and returns the new credentials, or nil
// if the account already existed.
func (s *Server) EnsureGitHubUser(ctx context.Context, u GitHubUser) (*User, error) {
	var created *User
	err := s.Admin.Do(ctx, http.MethodGet, "accounts/"+url.PathEscape(u.Login), nil, nil)
	var ge *gerrit.Error
	if errors.As(err, &ge) && ge.Status == http.StatusNotFound {
		groups := []string{}
		if u.Trusted {
			groups = append(groups, TrustedGroup, SubmitGroup)
		}
		if created, err = s.CreateUser(ctx, u.Login, u.Login, groups...); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	if u.Email == "" {
		return created, nil
	}
	escaped := strings.ReplaceAll(url.PathEscape(u.Email), "+", "%2B")
	owners, err := s.Admin.QueryAccounts(ctx, "email:"+gerrit.QueryString(u.Email))
	if err != nil {
		return nil, err
	}
	for _, o := range owners {
		if !strings.EqualFold(o.Username, u.Login) {
			if err := s.Admin.Do(ctx, http.MethodDelete, fmt.Sprintf("accounts/%d/emails/%s", o.AccountID, escaped), nil, nil); err != nil {
				return nil, fmt.Errorf("taking %s from %s: %w", u.Email, o.Username, err)
			}
		}
	}
	if err := s.AddEmail(ctx, u.Login, u.Email); err != nil {
		return nil, err
	}
	err = s.Admin.Do(ctx, http.MethodPut, "accounts/"+url.PathEscape(u.Login)+"/emails/"+escaped+"/preferred", nil, nil)
	return created, err
}

// SetPreferredEmail adds email to username (confirmed) and makes it the
// preferred address.
func (s *Server) SetPreferredEmail(ctx context.Context, username, email string) error {
	if err := s.AddEmail(ctx, username, email); err != nil {
		return err
	}
	escaped := strings.ReplaceAll(url.PathEscape(email), "+", "%2B")
	return s.Admin.Do(ctx, http.MethodPut, "accounts/"+url.PathEscape(username)+"/emails/"+escaped+"/preferred", nil, nil)
}

// SetUpLoginUser finishes an account the github plugin created: adds it to
// groups and, if passwordFile does not exist, generates an HTTP password
// and writes it there. It reports false if the account does not exist yet.
func (s *Server) SetUpLoginUser(ctx context.Context, username string, groups []string, passwordFile string) (bool, error) {
	accts, err := s.Admin.QueryAccounts(ctx, "username:"+gerrit.QueryString(username))
	if err != nil || len(accts) == 0 {
		return false, err
	}
	id := fmt.Sprint(accts[0].AccountID)
	for _, g := range groups {
		if err := s.Admin.Do(ctx, http.MethodPut, "groups/"+url.PathEscape(g)+"/members/"+id, nil, nil); err != nil {
			return false, fmt.Errorf("adding to %s: %w", g, err)
		}
	}
	if _, err := os.Stat(passwordFile); err == nil {
		return true, nil
	}
	var pw string
	if err := s.Admin.Do(ctx, http.MethodPut, "accounts/"+id+"/password.http", map[string]any{"generate": true}, &pw); err != nil {
		return false, fmt.Errorf("HTTP password: %w", err)
	}
	return true, os.WriteFile(passwordFile, []byte(pw+"\n"), 0o600)
}
