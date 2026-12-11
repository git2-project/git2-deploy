package git2ctl_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	deploy "github.com/git2-project/git2-deploy"
	"github.com/git2-project/git2-deploy/internal/git2ctl"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// fakeDocker answers docker commands from a table and records every call.
type fakeDocker struct {
	arch, compose string
	infoErr       bool
	upErr         bool
	// containers and volumes answer the project-label queries.
	containers, volumes string
	// ciHealth answers `compose ps --format {{.Health}} ci-svc`.
	ciHealth string
	// ciContainer answers `compose ps -a -q ci-svc`; pendingPushes the
	// outbox count asked through psql.
	ciContainer, pendingPushes string
	calls                      [][]string
}

func (f *fakeDocker) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, append([]string{name}, args...))
	switch {
	case slices.Equal(args, []string{"info", "--format", "{{.Architecture}}"}):
		if f.infoErr {
			return []byte("Cannot connect to the Docker daemon"), errors.New("exit 1")
		}
		return []byte(f.arch + "\n"), nil
	case slices.Equal(args, []string{"compose", "version", "--short"}):
		return []byte(f.compose + "\n"), nil
	case slices.Equal(args, []string{"ps", "-aq", "--filter", "label=com.docker.compose.project=git2"}):
		return []byte(f.containers), nil
	case slices.Equal(args, []string{"volume", "ls", "-q", "--filter", "label=com.docker.compose.project=git2"}):
		return []byte(f.volumes), nil
	case slices.Contains(args, "psql"):
		return []byte(f.pendingPushes + "\n"), nil
	case slices.Contains(args, "ps") && slices.Contains(args, "-q") && slices.Contains(args, "ci-svc"):
		return []byte(f.ciContainer), nil
	case slices.Contains(args, "ps") && slices.Contains(args, "ci-svc"):
		return []byte(f.ciHealth + "\n"), nil
	case slices.Contains(args, "up"):
		if f.upErr {
			return []byte("pull access denied"), errors.New("exit 1")
		}
		return nil, nil
	}
	return nil, nil
}

func (f *fakeDocker) composeCall(verb string) []string {
	for _, c := range f.calls {
		if len(c) > 1 && c[1] == "compose" && slices.Contains(c, verb) {
			return c
		}
	}
	return nil
}

func okDocker() *fakeDocker { return &fakeDocker{arch: "aarch64", compose: "2.29.1"} }

// freePort returns a port nothing listens on right now.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func plainConfig(t *testing.T) *git2ctl.Config {
	t.Helper()
	c, err := git2ctl.NewConfig(git2ctl.InstallOptions{ExternalURL: "http://127.0.0.1:" + strconv.Itoa(freePort(t))})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func tlsDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	for _, f := range []string{"fullchain.pem", "privkey.pem"} {
		if err := os.WriteFile(filepath.Join(d, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

// bindOf is the host address the gateway listens on, read from the .env
// git2ctl renders: every interface with TLS, loopback without.
func bindOf(t *testing.T, c *git2ctl.Config) string {
	t.Helper()
	env, err := c.Env()
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(env), "\n") {
		if v, ok := strings.CutPrefix(line, "GIT2_BIND="); ok {
			return v
		}
	}
	return ""
}

func TestNewConfig(t *testing.T) {
	tls := tlsDir(t)
	cases := []struct {
		name    string
		o       git2ctl.InstallOptions
		wantErr string
		check   func(*testing.T, *git2ctl.Config)
	}{
		{name: "https with TLS", o: git2ctl.InstallOptions{ExternalURL: "https://git.example.test", TLSDir: tls},
			check: func(t *testing.T, c *git2ctl.Config) {
				if c.HTTPSPort != 443 || c.HTTPPort != 80 || !c.TLS() || bindOf(t, c) != "0.0.0.0" {
					t.Errorf("ports %d/%d tls %v bind %s", c.HTTPSPort, c.HTTPPort, c.TLS(), bindOf(t, c))
				}
			}},
		{name: "https on another port", o: git2ctl.InstallOptions{ExternalURL: "https://git.example.test:8443/", TLSDir: tls, HTTPPort: 8080},
			check: func(t *testing.T, c *git2ctl.Config) {
				if c.HTTPSPort != 8443 || c.HTTPPort != 8080 || c.ExternalURL != "https://git.example.test:8443" {
					t.Errorf("got %+v", c)
				}
			}},
		{name: "plain HTTP on loopback", o: git2ctl.InstallOptions{ExternalURL: "http://127.0.0.1:8080"},
			check: func(t *testing.T, c *git2ctl.Config) {
				if c.HTTPPort != 8080 || c.TLS() || bindOf(t, c) != "127.0.0.1" {
					t.Errorf("got %+v", c)
				}
			}},
		{name: "https without TLS files", o: git2ctl.InstallOptions{ExternalURL: "https://git.example.test"}, wantErr: "--tls-dir"},
		{name: "plain HTTP for other machines", o: git2ctl.InstallOptions{ExternalURL: "http://git.example.test"}, wantErr: "this machine only"},
		{name: "plain HTTP on all interfaces", o: git2ctl.InstallOptions{ExternalURL: "http://0.0.0.0:8080"}, wantErr: "this machine only"},
		{name: "TLS files with plain HTTP", o: git2ctl.InstallOptions{ExternalURL: "http://127.0.0.1", TLSDir: tls}, wantErr: "https URL"},
		{name: "a path", o: git2ctl.InstallOptions{ExternalURL: "https://git.example.test/git2", TLSDir: tls}, wantErr: "scheme://host"},
		{name: "another scheme", o: git2ctl.InstallOptions{ExternalURL: "ftp://git.example.test"}, wantErr: "https://"},
		{name: "bad port", o: git2ctl.InstallOptions{ExternalURL: "https://git.example.test:99999", TLSDir: tls}, wantErr: "port"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := git2ctl.NewConfig(c.o)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want one mentioning %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			c.check(t, cfg)
		})
	}
}

func TestSecretsAreFreshAndLongEnough(t *testing.T) {
	a, b := plainConfig(t), plainConfig(t)
	if len(a.Secrets.JWTSecret) < 32 || len(a.Secrets.PostgresPassword) < 32 {
		t.Fatalf("secrets too short: %d, %d", len(a.Secrets.JWTSecret), len(a.Secrets.PostgresPassword))
	}
	if a.Secrets.JWTSecret == b.Secrets.JWTSecret || a.Secrets.PostgresPassword == b.Secrets.PostgresPassword {
		t.Fatal("two installs got the same secret")
	}
}

func TestEnvHasTLSSettingsOnlyWithTLS(t *testing.T) {
	plain, _ := plainConfig(t).Env()
	if bytes.Contains(plain, []byte("GIT2_TLS_DIR")) || !bytes.Contains(plain, []byte("GIT2_BIND=127.0.0.1\n")) {
		t.Errorf("plain env:\n%s", plain)
	}
	c, err := git2ctl.NewConfig(git2ctl.InstallOptions{ExternalURL: "https://git.example.test", TLSDir: tlsDir(t)})
	if err != nil {
		t.Fatal(err)
	}
	env, _ := c.Env()
	for _, want := range []string{"GIT2_EXTERNAL_URL=https://git.example.test\n", "GIT2_HTTPS_PORT=443\n", "GIT2_HTTP_PORT=80\n", "GIT2_BIND=0.0.0.0\n", "GIT2_TLS_DIR=/"} {
		if !bytes.Contains(env, []byte(want)) {
			t.Errorf("TLS env lacks %q:\n%s", want, env)
		}
	}
}

func TestEnvRefusesLineBreaks(t *testing.T) {
	c := plainConfig(t)
	c.Source.Git2 = "../../git2\nJWT_SECRET=attacker"
	if _, err := c.Env(); err == nil {
		t.Fatal("a value with a line break could add a variable to .env")
	}
}

func TestPreflightNamesWhatIsMissing(t *testing.T) {
	cases := []struct {
		name    string
		docker  *fakeDocker
		setup   func(t *testing.T, dir string, c *git2ctl.Config)
		wantErr string
	}{
		{"docker not running", &fakeDocker{infoErr: true}, nil, "Docker daemon is not running"},
		{"unsupported architecture", &fakeDocker{arch: "s390x", compose: "2.29.1"}, nil, `"s390x" is not supported`},
		{"compose too old", &fakeDocker{arch: "x86_64", compose: "2.24.3"}, nil, "2.24.3 is too old"},
		{"compose version unreadable", &fakeDocker{arch: "x86_64", compose: "dev"}, nil, "too old"},
		{"port taken", okDocker(), func(t *testing.T, _ string, c *git2ctl.Config) {
			l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(c.HTTPPort))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { l.Close() })
		}, "in use"},
		{"already installed", okDocker(), func(t *testing.T, dir string, _ *git2ctl.Config) {
			if err := os.WriteFile(filepath.Join(dir, git2ctl.ConfigFile), []byte("version: 1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "already installed"},
		// A reinstall must not meet the old database volume: Postgres keeps
		// the password it was created with and refuses the new one.
		{"old volumes left", &fakeDocker{arch: "x86_64", compose: "2.29.1", volumes: "git2_postgres-data\ngit2_repositories\n"}, nil, "down -v"},
		{"old containers left", &fakeDocker{arch: "x86_64", compose: "2.29.1", containers: "3f2a9c1d\n"}, nil, "--project"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir, cfg := t.TempDir(), plainConfig(t)
			if c.setup != nil {
				c.setup(t, dir, cfg)
			}
			err := git2ctl.Preflight(context.Background(), c.docker, dir, "git2", cfg)
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("err = %v, want one mentioning %q", err, c.wantErr)
			}
		})
	}
	if err := git2ctl.Preflight(context.Background(), okDocker(), t.TempDir(), "git2", plainConfig(t)); err != nil {
		t.Fatalf("a good host failed preflight: %v", err)
	}
}

func TestPreflightNeedsTheTLSFiles(t *testing.T) {
	d := t.TempDir()
	c, err := git2ctl.NewConfig(git2ctl.InstallOptions{ExternalURL: "https://git.example.test:" + strconv.Itoa(freePort(t)), TLSDir: d, HTTPPort: freePort(t)})
	if err != nil {
		t.Fatal(err)
	}
	if err := git2ctl.Preflight(context.Background(), okDocker(), t.TempDir(), "git2", c); err == nil || !strings.Contains(err.Error(), "fullchain.pem") {
		t.Fatalf("err = %v, want the missing fullchain.pem named", err)
	}
}

// Compose 2.24.4 is the oldest that reads compose.tls.yaml's !override.
// Preflight refuses anything older, or a version it cannot read.
func TestComposeVersions(t *testing.T) {
	for v, ok := range map[string]bool{
		"2.24.4": true, "2.24.3": false, "2.25.0": true, "v2.29.1-desktop.1": true,
		"5.5.0": true, "2.24": false, "1.29.2": false, "": false, "x.y.z": false,
	} {
		d := &fakeDocker{arch: "x86_64", compose: v}
		err := git2ctl.Preflight(context.Background(), d, t.TempDir(), "git2", plainConfig(t))
		if ok != (err == nil) {
			t.Errorf("compose %q: err = %v, want ok = %v", v, err, ok)
		}
		if !ok && (err == nil || !strings.Contains(err.Error(), "too old")) {
			t.Errorf("compose %q: err = %v, want a too-old error", v, err)
		}
	}
}

func installer(t *testing.T, d *fakeDocker, probe git2ctl.Prober) (*git2ctl.Installer, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "git2")
	return &git2ctl.Installer{Dir: dir, Project: "git2-test", Run: d, Out: io.Discard,
		ReadyTimeout: time.Second, PollEvery: 5 * time.Millisecond, Probe: probe}, dir
}

func readyProbe(_ context.Context, path string) (int, error) {
	if path == "/api/auth/me" {
		return http.StatusUnauthorized, nil
	}
	return http.StatusOK, nil
}

func TestInstallWritesPrivateFilesAndStartsCompose(t *testing.T) {
	d := okDocker()
	in, dir := installer(t, d, readyProbe)
	c := plainConfig(t)
	if err := in.Install(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]os.FileMode{git2ctl.ConfigFile: 0o600, git2ctl.EnvFile: 0o600, "compose/compose.yaml": 0o644,
		"compose/compose.tls.yaml": 0o644, "images/gateway/Dockerfile": 0o644} {
		st, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if st.Mode().Perm() != want {
			t.Errorf("%s mode %v, want %v", name, st.Mode().Perm(), want)
		}
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o700 {
		t.Errorf("install dir mode %v, want 0700", st.Mode().Perm())
	}
	raw, _ := os.ReadFile(filepath.Join(dir, git2ctl.ConfigFile))
	var back git2ctl.Config
	if err := yaml.Unmarshal(raw, &back); err != nil || back.Secrets.JWTSecret != c.Secrets.JWTSecret || back.Version != git2ctl.ConfigVersion {
		t.Fatalf("git2.yaml does not read back: %v", err)
	}
	up := d.composeCall("up")
	if up == nil || !slices.Contains(up, "--build") || slices.Contains(up, "--profile") ||
		slices.Contains(up, filepath.Join(dir, "compose", "compose.tls.yaml")) {
		t.Fatalf("compose up = %v", up)
	}
	if !slices.Contains(up, "git2-test") || !slices.Contains(up, filepath.Join(dir, git2ctl.EnvFile)) {
		t.Fatalf("compose up does not use the project and the env file: %v", up)
	}
}

func TestInstallWithTLSAndGitSvc(t *testing.T) {
	d := okDocker()
	var probed []string
	in, dir := installer(t, d, func(ctx context.Context, path string) (int, error) {
		probed = append(probed, path)
		return readyProbe(ctx, path)
	})
	c, err := git2ctl.NewConfig(git2ctl.InstallOptions{ExternalURL: "https://git.example.test:" + strconv.Itoa(freePort(t)), TLSDir: tlsDir(t),
		HTTPPort: freePort(t), WithGitSvc: true, WithCI: ptr(false)})
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Install(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	up := d.composeCall("up")
	if !slices.Contains(up, filepath.Join(dir, "compose", "compose.tls.yaml")) || !slices.Contains(up, "git-svc") {
		t.Fatalf("compose up = %v, want compose.tls.yaml and the git-svc profile", up)
	}
	if !slices.Contains(probed, "/readyz") {
		t.Fatalf("probed %v, want /readyz checked when git-svc runs", probed)
	}
}

func TestInstallWritesNothingWhenPreflightFails(t *testing.T) {
	d := &fakeDocker{infoErr: true}
	in, dir := installer(t, d, readyProbe)
	if err := in.Install(context.Background(), plainConfig(t)); err == nil {
		t.Fatal("install went on without Docker")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the install directory was created: %v", err)
	}
	if d.composeCall("up") != nil {
		t.Fatal("compose up ran after a failed preflight")
	}
}

func TestInstallReportsAFailedStart(t *testing.T) {
	t.Run("compose up fails", func(t *testing.T) {
		d := okDocker()
		d.upErr = true
		in, _ := installer(t, d, readyProbe)
		err := in.Install(context.Background(), plainConfig(t))
		if err == nil || !strings.Contains(err.Error(), "pull access denied") {
			t.Fatalf("err = %v, want compose's message", err)
		}
	})
	t.Run("never ready", func(t *testing.T) {
		d := okDocker()
		in, _ := installer(t, d, func(context.Context, string) (int, error) { return http.StatusServiceUnavailable, nil })
		err := in.Install(context.Background(), plainConfig(t))
		if err == nil || !strings.Contains(err.Error(), "did not become ready") || !strings.Contains(err.Error(), "logs") {
			t.Fatalf("err = %v, want a timeout that points at the logs", err)
		}
		if d.composeCall("ps") == nil {
			t.Fatal("no `compose ps` to show which service failed")
		}
		if d.composeCall("down") != nil {
			t.Fatal("the containers were removed; E3 leaves them running for the logs")
		}
	})
}

// listenFake answers port checks with a fixed error, through the Listener
// seam Preflight uses when the Runner implements it.
type listenFake struct {
	*fakeDocker
	err error
}

func (l listenFake) Listen(string, string) (net.Listener, error) { return nil, l.err }

// A non-root operator cannot bind 443 itself; Docker can. That is not "in use".
func TestPortCheckIgnoresAPermissionError(t *testing.T) {
	bindErr := func(errno syscall.Errno) error {
		return &net.OpError{Op: "listen", Err: os.NewSyscallError("bind", errno)}
	}
	c := plainConfig(t)
	if err := git2ctl.Preflight(context.Background(), listenFake{okDocker(), bindErr(syscall.EACCES)}, t.TempDir(), "git2", c); err != nil {
		t.Fatalf("permission denied was reported as %v", err)
	}
	err := git2ctl.Preflight(context.Background(), listenFake{okDocker(), bindErr(syscall.EADDRINUSE)}, t.TempDir(), "git2", c)
	if err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("a port in use: err = %v", err)
	}
}

func TestTheCIKeyIs32RandomBytesInBase64(t *testing.T) {
	a, b := plainConfig(t), plainConfig(t)
	key, err := base64.StdEncoding.DecodeString(a.Secrets.CISecretsKey)
	if err != nil || len(key) != 32 {
		t.Fatalf("ci_secrets_key %q: %d bytes, %v; ci-svc wants 32 in base64", a.Secrets.CISecretsKey, len(key), err)
	}
	if a.Secrets.CISecretsKey == b.Secrets.CISecretsKey {
		t.Fatal("two installs got the same CI key")
	}
}

func TestEnvHasTheCIKeyAlwaysAndTheEventSinkOnlyWithCI(t *testing.T) {
	without, _ := plainConfig(t).Env()
	if !bytes.Contains(without, []byte("GIT2_CI_SECRETS_KEY=")) || !bytes.Contains(without, []byte("GIT2_CISVC_IMAGE=")) {
		t.Errorf("env lacks the CI key or the runner source:\n%s", without)
	}
	if bytes.Contains(without, []byte("GIT2_GITSVC_EVENT_SINKS")) {
		t.Errorf("git-svc sends pushes to ci-svc although CI is off:\n%s", without)
	}
	c, err := git2ctl.NewConfig(git2ctl.InstallOptions{ExternalURL: "http://127.0.0.1:8080", WithGitSvc: true})
	if err != nil {
		t.Fatal(err)
	}
	env, _ := c.Env()
	if !bytes.Contains(env, []byte("GIT2_GITSVC_EVENT_SINKS=ci-svc:9090=git.v1.RepositoryPushed\n")) {
		t.Errorf("with CI, git-svc must deliver pushes to ci-svc:\n%s", env)
	}
}

func TestCINeedsGitSvc(t *testing.T) {
	_, err := git2ctl.NewConfig(git2ctl.InstallOptions{ExternalURL: "http://127.0.0.1:8080", WithCI: ptr(true)})
	if err == nil || !strings.Contains(err.Error(), "--with-git-svc") {
		t.Fatalf("err = %v; ci-svc without git-svc can never start a pipeline", err)
	}
}

func ciConfig(t *testing.T) *git2ctl.Config {
	t.Helper()
	c, err := git2ctl.NewConfig(git2ctl.InstallOptions{ExternalURL: "http://127.0.0.1:" + strconv.Itoa(freePort(t)),
		WithGitSvc: true})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestInstallWithCIStartsTheProfileAndWaitsForCISvc(t *testing.T) {
	d := okDocker()
	d.ciHealth = "healthy"
	in, _ := installer(t, d, readyProbe)
	if err := in.Install(context.Background(), ciConfig(t)); err != nil {
		t.Fatal(err)
	}
	up := d.composeCall("up")
	if i := slices.Index(up, "ci"); i < 1 || up[i-1] != "--profile" {
		t.Fatalf("compose up = %v, want --profile ci", up)
	}
	if d.composeCall("ps") == nil {
		t.Fatal("install never asked whether ci-svc is healthy")
	}
}

func TestInstallFailsWhenCISvcNeverGetsHealthy(t *testing.T) {
	d := okDocker()
	d.ciHealth = "unhealthy"
	in, _ := installer(t, d, readyProbe)
	err := in.Install(context.Background(), ciConfig(t))
	if err == nil || !strings.Contains(err.Error(), "ci-svc") {
		t.Fatalf("err = %v, want a failure naming ci-svc", err)
	}
}

func TestCIPublishesTheRunnerPort(t *testing.T) {
	if !slices.Contains(ciConfig(t).Ports(), git2ctl.RunnerPort) {
		t.Fatal("preflight would not see a busy runner port")
	}
	if slices.Contains(plainConfig(t).Ports(), git2ctl.RunnerPort) {
		t.Fatal("an instance without CI checks the runner port")
	}
}

// git2 core needs the address users type for clone URLs, and refuses to
// start in prod without it (git2 a0892ab, dash-api).
func TestEnvAlwaysHasTheExternalURL(t *testing.T) {
	c, err := git2ctl.NewConfig(git2ctl.InstallOptions{ExternalURL: "http://localhost:8080"})
	if err != nil {
		t.Fatal(err)
	}
	env, _ := c.Env()
	if !bytes.Contains(env, []byte("GIT2_EXTERNAL_URL=http://localhost:8080\n")) {
		t.Fatalf("plain-HTTP env lacks GIT2_EXTERNAL_URL:\n%s", env)
	}
}

// #35 item 2: ci-svc comes from git2-runner's published image unless the
// operator asks to build it from a source.
func TestCISvcIsPulledUnlessARunnerSourceIsGiven(t *testing.T) {
	d := okDocker()
	d.ciHealth = "healthy"
	in, dir := installer(t, d, readyProbe)
	if err := in.Install(context.Background(), ciConfig(t)); err != nil {
		t.Fatal(err)
	}
	env, err := os.ReadFile(filepath.Join(dir, git2ctl.EnvFile))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(env, []byte("GIT2_CISVC_IMAGE="+git2ctl.DefaultCISvcImage+"\n")) || bytes.Contains(env, []byte("RUNNER_SRC=")) {
		t.Fatalf("want the published image and no runner source:\n%s", env)
	}
	for _, a := range d.composeCall("up") {
		if strings.HasSuffix(a, "compose.ci-build.yaml") {
			t.Fatalf("compose up = %v builds ci-svc although no source was given", d.composeCall("up"))
		}
	}
}

func TestARunnerSourceBuildsCISvc(t *testing.T) {
	const src = "https://github.com/git2-project/git2-runner.git#main"
	c, err := git2ctl.NewConfig(git2ctl.InstallOptions{ExternalURL: "http://127.0.0.1:" + strconv.Itoa(freePort(t)),
		WithGitSvc: true, RunnerSrc: src})
	if err != nil {
		t.Fatal(err)
	}
	d := okDocker()
	d.ciHealth = "healthy"
	in, dir := installer(t, d, readyProbe)
	if err := in.Install(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	env, _ := os.ReadFile(filepath.Join(dir, git2ctl.EnvFile))
	if !bytes.Contains(env, []byte("RUNNER_SRC="+src+"\n")) {
		t.Fatalf(".env has no RUNNER_SRC:\n%s", env)
	}
	if !slices.ContainsFunc(d.composeCall("up"), func(a string) bool { return strings.HasSuffix(a, "compose.ci-build.yaml") }) {
		t.Fatalf("compose up = %v, want compose.ci-build.yaml", d.composeCall("up"))
	}
	if _, err := os.Stat(filepath.Join(dir, "compose", "compose.ci-build.yaml")); err != nil {
		t.Fatalf("the build overlay was not written: %v", err)
	}
}

// git2-runner deploy.md §5: until the console has a runners screen, the
// operator needs the command that makes the first registration token.
func TestInstallWithCIPrintsHowToAddARunner(t *testing.T) {
	d := okDocker()
	d.ciHealth = "healthy"
	in, _ := installer(t, d, readyProbe)
	var out bytes.Buffer
	in.Out = &out
	if err := in.Install(context.Background(), ciConfig(t)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "exec ci-svc /usr/local/bin/ci-svc registration-token") {
		t.Fatalf("no registration-token hint in:\n%s", out.String())
	}
	out.Reset()
	in2, _ := installer(t, okDocker(), readyProbe)
	in2.Out = &out
	if err := in2.Install(context.Background(), plainConfig(t)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "registration-token") {
		t.Fatalf("a hint about runners on an instance without CI:\n%s", out.String())
	}
}

func ptr[T any](v T) *T { return &v }

// #35 item 4: CI is on by default, follows git-svc when not asked for, and
// an explicit --with-ci without git-svc is refused.
func TestCIDefaultsToOnWithGitSvc(t *testing.T) {
	cases := []struct {
		name    string
		gitSvc  bool
		ci      *bool
		want    bool
		wantErr bool
	}{
		{name: "default", gitSvc: true, want: true},
		{name: "no git-svc, CI not asked", gitSvc: false, want: false},
		{name: "CI off", gitSvc: true, ci: ptr(false), want: false},
		{name: "CI asked without git-svc", gitSvc: false, ci: ptr(true), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := git2ctl.NewConfig(git2ctl.InstallOptions{ExternalURL: "http://127.0.0.1:8080", WithGitSvc: tc.gitSvc, WithCI: tc.ci})
			if tc.wantErr {
				if err == nil {
					t.Fatal("accepted CI without git-svc")
				}
				return
			}
			if err != nil || c.WithCI != tc.want {
				t.Fatalf("with_ci = %v, %v; want %v", c != nil && c.WithCI, err, tc.want)
			}
		})
	}
}

func TestInstallRefusesBothARunnerSourceAndAnImage(t *testing.T) {
	_, err := git2ctl.NewConfig(git2ctl.InstallOptions{ExternalURL: "http://127.0.0.1:8080", WithGitSvc: true,
		RunnerSrc: "../../git2-runner", CISvcImage: "ghcr.io/git2-project/ci-svc:0.5.0"})
	if err == nil {
		t.Fatal("both a runner source and an image were accepted")
	}
}

// Plain Compose and git2ctl must run the same ci-svc by default.
func TestComposeAndGit2ctlPinTheSameCISvcImage(t *testing.T) {
	raw, err := deploy.Stack.ReadFile("compose/compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("${GIT2_CISVC_IMAGE:-"+git2ctl.DefaultCISvcImage+"}")) {
		t.Fatalf("compose.yaml's default ci-svc image differs from git2ctl's %s", git2ctl.DefaultCISvcImage)
	}
}
