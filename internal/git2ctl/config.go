// Package git2ctl installs and runs git2 on one Docker host (WBS-13.2,
// UC-01). It writes the embedded Compose files and an operator-facing
// git2.yaml into one directory and drives `docker compose` there.
package git2ctl

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/git2-project/git2-deploy/internal/backup"
)

// ConfigVersion is the git2.yaml format this git2ctl writes and reads.
const ConfigVersion = 1

// Default sources until the image pipeline (WBS-13.4) publishes images:
// Compose builds from these Git URLs.
// Codeplane v0.4.0 is the first with what ci-svc calls (CommitService.GetArchive)
// and with the outbox relay that delivers pushes to it.
const (
	DefaultGit2Src      = "https://github.com/git2-project/git2.git#dev/main"
	DefaultCodeplaneSrc = "https://github.com/git2-project/git2-codeplane.git#v0.4.0"
)

// DefaultCISvcImage is git2-runner's published ci-svc (git2-runner#60), at
// its first release tag. 0.5.0 is built from 78c4460, whose code is that of
// sha-95e6ae8 (only docs changed in between).
const DefaultCISvcImage = "ghcr.io/git2-project/ci-svc:0.5.0"

// previousDefaultCISvcImages are images git2ctl once wrote into git2.yaml as
// the default. They meant "the default", so Upgrade moves them to
// DefaultCISvcImage; any other image was the operator's choice and stays.
var previousDefaultCISvcImages = []string{"ghcr.io/git2-project/ci-svc:sha-95e6ae8"}

// legacyDefaultRunnerSrc is what git2ctl before #35 wrote into every
// git2.yaml as source.runner. It meant "where ci-svc comes from", not "build
// it", so Upgrade drops it and the instance moves to DefaultCISvcImage.
const legacyDefaultRunnerSrc = "https://github.com/git2-project/git2-runner.git#main"

// errBuildOrPull: ci-svc is either built from a source or pulled, never both.
var errBuildOrPull = errors.New("give --runner-src (build ci-svc) or --ci-image (pull it), not both")

func checkCISvcSource(runnerSrc, image string) error {
	if runnerSrc != "" && image != "" {
		return errBuildOrPull
	}
	return nil
}

// ciEventSinks makes git-svc deliver every push to ci-svc's internal port
// (git2-codeplane ADR 0014), which starts the pipelines.
const ciEventSinks = "ci-svc:9090=git.v1.RepositoryPushed"

// Config is git2.yaml: everything an instance needs, in the one file the
// operator edits and the backup keeps (FR-70). It holds the secrets, so it
// is written 0600.
type Config struct {
	Version     int    `yaml:"version"`
	ExternalURL string `yaml:"external_url"` // what users type
	// TLSDir holds fullchain.pem and privkey.pem. Empty: plain HTTP, which
	// is allowed only on loopback (NFR-04).
	TLSDir     string `yaml:"tls_dir,omitempty"`
	HTTPPort   int    `yaml:"http_port"`            // plain HTTP; with TLS only the redirect
	HTTPSPort  int    `yaml:"https_port,omitempty"` // with TLS
	WithGitSvc bool   `yaml:"with_git_svc"`
	// WithCI runs ci-svc (the `ci` Compose profile). Runners run elsewhere.
	WithCI bool   `yaml:"with_ci"`
	Source Source `yaml:"source"`
	// Backup is where backup-svc writes snapshots (WBS-12.2). Unset: no
	// target, and CreateSnapshot answers FAILED_PRECONDITION.
	Backup  *backup.Config `yaml:"backup,omitempty"`
	Secrets Secrets        `yaml:"secrets"`
}

type Source struct {
	Git2      string `yaml:"git2"`
	Codeplane string `yaml:"codeplane"`
	// Runner, when set, builds ci-svc from this git2-runner source
	// (compose.ci-build.yaml) instead of pulling CISvcImage.
	Runner     string `yaml:"runner,omitempty"`
	CISvcImage string `yaml:"ci_svc_image,omitempty"`
}

type Secrets struct {
	PostgresPassword string `yaml:"postgres_password"`
	JWTSecret        string `yaml:"jwt_secret"`
	// CISecretsKey encrypts every CI secret (git2-runner A-05). It is
	// generated even without CI, so git2.yaml, and so every backup, has it
	// before the first secret is stored. Empty only in a git2.yaml written
	// before CI existed; Upgrade fills it in.
	CISecretsKey string `yaml:"ci_secrets_key,omitempty"`
	// Backup is the S3 access key of an s3 backup target.
	Backup backup.Credentials `yaml:"backup,omitempty"`
}

// InstallOptions are what the operator chooses on the command line.
type InstallOptions struct {
	ExternalURL string
	TLSDir      string
	HTTPPort    int // 0: 80 with TLS, the URL's port without
	WithGitSvc  bool
	// WithCI nil: CI runs whenever git-svc does (the default). Set: as
	// asked, and true without git-svc is refused.
	WithCI       *bool
	Git2Src      string
	CodeplaneSrc string
	RunnerSrc    string
	CISvcImage   string
}

// NewConfig checks the options and generates the secrets.
func NewConfig(o InstallOptions) (*Config, error) {
	u, err := url.Parse(o.ExternalURL)
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return nil, fmt.Errorf("--url must be scheme://host[:port], got %q", o.ExternalURL)
	}
	// Compose resolves a relative path against the install directory, not
	// where git2ctl ran, so the TLS directory is stored absolute.
	if o.TLSDir != "" {
		if o.TLSDir, err = filepath.Abs(o.TLSDir); err != nil {
			return nil, err
		}
	}
	if err := checkCISvcSource(o.RunnerSrc, o.CISvcImage); err != nil {
		return nil, err
	}
	withCI := o.WithGitSvc
	if o.WithCI != nil {
		withCI = *o.WithCI
	}
	c := &Config{
		Version:     ConfigVersion,
		ExternalURL: u.Scheme + "://" + u.Host,
		TLSDir:      o.TLSDir,
		WithGitSvc:  o.WithGitSvc,
		WithCI:      withCI,
		Source: Source{Git2: or(o.Git2Src, DefaultGit2Src), Codeplane: or(o.CodeplaneSrc, DefaultCodeplaneSrc),
			Runner: o.RunnerSrc, CISvcImage: or(o.CISvcImage, DefaultCISvcImage)},
	}
	// ci-svc reads .git2-ci.yml and each job's files from git-svc: without
	// it no pipeline can ever start.
	if withCI && !o.WithGitSvc {
		return nil, fmt.Errorf("--with-ci needs --with-git-svc: ci-svc reads the pipelines from git-svc")
	}
	switch u.Scheme {
	case "https":
		if o.TLSDir == "" {
			return nil, fmt.Errorf("an https URL needs --tls-dir with fullchain.pem and privkey.pem")
		}
		if c.HTTPSPort, err = port(u, 443); err != nil {
			return nil, err
		}
		c.HTTPPort = o.HTTPPort
		if c.HTTPPort == 0 {
			c.HTTPPort = 80
		}
	case "http":
		// NFR-04: no UI or API over plain HTTP, except on this machine.
		if !isLoopback(u.Hostname()) {
			return nil, fmt.Errorf("plain HTTP is for this machine only (127.0.0.1 or localhost); use an https URL with --tls-dir")
		}
		if o.TLSDir != "" {
			return nil, fmt.Errorf("--tls-dir needs an https URL")
		}
		if c.HTTPPort, err = port(u, 80); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("--url must start with https:// (or http:// for 127.0.0.1)")
	}
	if c.Secrets.PostgresPassword, err = randomHex(24); err != nil {
		return nil, err
	}
	if c.Secrets.JWTSecret, err = randomHex(32); err != nil {
		return nil, err
	}
	if c.Secrets.CISecretsKey, err = newCIKey(); err != nil {
		return nil, err
	}
	return c, nil
}

// TLS reports whether the gateway terminates TLS.
func (c *Config) TLS() bool { return c.TLSDir != "" }

// RunnerPort is ci-svc's runner port on loopback (compose.yaml's default).
const RunnerPort = 9091

// Ports are the host ports the instance publishes.
func (c *Config) Ports() []int {
	ports := []int{c.HTTPPort}
	if c.TLS() {
		ports = []int{c.HTTPSPort, c.HTTPPort}
	}
	if c.WithCI {
		ports = append(ports, RunnerPort)
	}
	return ports
}

// bind is the host address the gateway listens on: every interface with
// TLS, loopback without.
func (c *Config) bind() string {
	if c.TLS() {
		return "0.0.0.0"
	}
	return "127.0.0.1"
}

// YAML is git2.yaml's content.
func (c *Config) YAML() ([]byte, error) {
	body, err := yaml.Marshal(c)
	if err != nil {
		return nil, err
	}
	header := "# git2.yaml: written by `git2ctl install`. Holds the instance's secrets:\n" +
		"# keep it private (0600) and in the backup. Docs: git2-deploy docs/api/git2ctl.md\n"
	return append([]byte(header), body...), nil
}

// Env is the .env Compose reads, derived from git2.yaml. Values are hex,
// URLs and paths; a newline in any of them is refused so no line can add a
// variable.
func (c *Config) Env() ([]byte, error) {
	vars := [][2]string{
		{"POSTGRES_PASSWORD", c.Secrets.PostgresPassword},
		{"JWT_SECRET", c.Secrets.JWTSecret},
		{"GIT2_BIND", c.bind()},
		// git2 core builds clone URLs from it and needs it in prod.
		{"GIT2_EXTERNAL_URL", c.ExternalURL},
		{"GIT2_HTTP_PORT", strconv.Itoa(c.HTTPPort)},
		{"GIT2_CI_SECRETS_KEY", c.Secrets.CISecretsKey},
		{"GIT2_SRC", c.Source.Git2},
		{"CODEPLANE_SRC", c.Source.Codeplane},
		{"GIT2_CISVC_IMAGE", c.Source.CISvcImage},
	}
	if c.Source.Runner != "" {
		vars = append(vars, [2]string{"RUNNER_SRC", c.Source.Runner})
	}
	if c.WithCI {
		vars = append(vars, [2]string{"GIT2_GITSVC_EVENT_SINKS", ciEventSinks})
	}
	if c.TLS() {
		vars = append(vars,
			[2]string{"GIT2_TLS_DIR", c.TLSDir},
			[2]string{"GIT2_HTTPS_PORT", strconv.Itoa(c.HTTPSPort)})
	}
	var b strings.Builder
	b.WriteString("# Generated by git2ctl from git2.yaml. Edit git2.yaml, not this file.\n")
	for _, kv := range vars {
		if strings.ContainsAny(kv[1], "\r\n") {
			return nil, fmt.Errorf("%s contains a line break", kv[0])
		}
		fmt.Fprintf(&b, "%s=%s\n", kv[0], kv[1])
	}
	return []byte(b.String()), nil
}

func port(u *url.URL, fallback int) (int, error) {
	if u.Port() == "" {
		return fallback, nil
	}
	p, err := strconv.Atoi(u.Port())
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("bad port in --url: %q", u.Port())
	}
	return p, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate secret: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// newCIKey is what ci-svc wants in GIT2_CI_SECRETS_KEY: 32 random bytes in
// standard base64 (git2-runner docs/api/config.md).
func newCIKey() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate secret: %w", err)
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

func or(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}
