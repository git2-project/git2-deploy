package git2ctl_test

import (
	"context"
	"errors"
	"github.com/git2-project/git2-deploy/internal/git2ctl"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"filippo.io/age"
)

// installed runs a real Install against the fake Docker and returns the
// installer, the directory and the config it wrote.
func installed(t *testing.T) (*git2ctl.Installer, *fakeDocker, *git2ctl.Config) {
	t.Helper()
	d := okDocker()
	in, _ := installer(t, d, readyProbe)
	c := plainConfig(t)
	if err := in.Install(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	d.calls = nil
	return in, d, c
}

func TestUpgradeKeepsSecretsAndMovesTheSource(t *testing.T) {
	in, d, before := installed(t)
	const tag = "https://github.com/git2-project/git2-codeplane.git#v0.3.0"
	if err := in.Upgrade(context.Background(), git2ctl.UpgradeOptions{CodeplaneSrc: tag}); err != nil {
		t.Fatal(err)
	}
	after, err := git2ctl.LoadConfig(in.Dir)
	if err != nil {
		t.Fatal(err)
	}
	// New secrets would lock the instance out of its own database.
	if after.Secrets != before.Secrets {
		t.Fatal("upgrade changed the secrets")
	}
	if after.Source.Codeplane != tag || after.Source.Git2 != before.Source.Git2 {
		t.Fatalf("source = %+v, want codeplane moved to %s and git2 kept", after.Source, tag)
	}
	env, err := os.ReadFile(filepath.Join(in.Dir, git2ctl.EnvFile))
	if err != nil || !strings.Contains(string(env), "CODEPLANE_SRC="+tag+"\n") ||
		!strings.Contains(string(env), "POSTGRES_PASSWORD="+before.Secrets.PostgresPassword+"\n") {
		t.Fatalf(".env not re-rendered from git2.yaml: %s %v", env, err)
	}
	up := d.composeCall("up")
	if !slices.Contains(up, "--build") || !slices.Contains(up, "--remove-orphans") || !slices.Contains(up, "git2-test") {
		t.Fatalf("compose up = %v, want a rebuild of project git2-test with --remove-orphans", up)
	}
}

func TestUpgradeNeedsAnInstall(t *testing.T) {
	d := okDocker()
	in, dir := installer(t, d, readyProbe)
	err := in.Upgrade(context.Background(), git2ctl.UpgradeOptions{})
	if !errors.Is(err, git2ctl.ErrNotInstalled) || !strings.Contains(err.Error(), "git2ctl install") {
		t.Fatalf("err = %v, want git2ctl.ErrNotInstalled pointing at install", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("upgrade created the directory")
	}
	if len(d.calls) != 0 {
		t.Fatalf("docker ran: %v", d.calls)
	}
}

// A git2.yaml upgrade cannot read must stay as it is: rewriting it would
// drop the unknown setting, or the secrets.
func TestUpgradeRefusesAConfigItCannotRead(t *testing.T) {
	for name, edit := range map[string]func(string) string{
		"unknown key":   func(s string) string { return s + "backup_target: s3://x\n" },
		"other version": func(s string) string { return strings.Replace(s, "version: 1", "version: 2", 1) },
		"no secrets":    func(s string) string { return s[:strings.Index(s, "\nsecrets:")+1] },
		"backup over plain http": func(s string) string {
			// Complete but for the endpoint, so only the plain-http rule refuses it.
			withKey := strings.Replace(s, "\nsecrets:\n", "\nsecrets:\n    backup: {access_key_id: AKIAEXAMPLE, secret_access_key: s3-secret-key}\n", 1)
			return withKey + "backup:\n  target: {kind: s3, bucket: b, region: r, endpoint: \"http://minio.example.test\"}\n  recipient: " + testRecipient + "\n"
		},
	} {
		t.Run(name, func(t *testing.T) {
			in, d, _ := installed(t)
			path := filepath.Join(in.Dir, git2ctl.ConfigFile)
			raw, _ := os.ReadFile(path)
			changed := edit(string(raw))
			if err := os.WriteFile(path, []byte(changed), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := in.Upgrade(context.Background(), git2ctl.UpgradeOptions{}); err == nil {
				t.Fatal("upgrade accepted the config")
			}
			if now, _ := os.ReadFile(path); string(now) != changed {
				t.Fatal("git2.yaml was rewritten")
			}
			if d.composeCall("up") != nil {
				t.Fatal("compose up ran")
			}
		})
	}
}

// testRecipient is an age public key for git2.yaml's backup section.
var testRecipient = func() string {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		panic(err)
	}
	return id.Recipient().String()
}()

// The backup section and its key survive the rewrite Upgrade does.
func TestUpgradeKeepsTheBackupSection(t *testing.T) {
	in, _, _ := installed(t)
	path := filepath.Join(in.Dir, git2ctl.ConfigFile)
	raw, _ := os.ReadFile(path)
	withBackup := strings.Replace(string(raw), "\nsecrets:\n", "\nsecrets:\n    backup: {access_key_id: AKIAEXAMPLE, secret_access_key: s3-secret-key}\n", 1) +
		"backup:\n  target: {kind: s3, bucket: acme-git2, region: eu-central-1}\n  recipient: " + testRecipient + "\n  schedule: \"30 3 * * *\"\n"
	if err := os.WriteFile(path, []byte(withBackup), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := in.Upgrade(context.Background(), git2ctl.UpgradeOptions{}); err != nil {
		t.Fatal(err)
	}
	c, err := git2ctl.LoadConfig(in.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.Backup == nil || c.Backup.Target.Bucket != "acme-git2" || c.Backup.EffectiveSchedule() != "30 3 * * *" ||
		c.Secrets.Backup.SecretAccessKey != "s3-secret-key" {
		t.Errorf("after upgrade: backup %+v, key kept %v", c.Backup, c.Secrets.Backup.SecretAccessKey == "s3-secret-key")
	}
}

func TestUpgradeWritesNothingWithoutDocker(t *testing.T) {
	in, d, _ := installed(t)
	d.infoErr = true
	path := filepath.Join(in.Dir, git2ctl.ConfigFile)
	before, _ := os.ReadFile(path)
	if err := in.Upgrade(context.Background(), git2ctl.UpgradeOptions{Git2Src: "../elsewhere"}); err == nil {
		t.Fatal("upgrade went on without Docker")
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatal("git2.yaml changed although nothing could run")
	}
}

// An instance installed before CI existed has no CI key in git2.yaml.
// Upgrade adds one and keeps every other secret.
func TestUpgradeAddsAMissingCIKeyAndKeepsTheOtherSecrets(t *testing.T) {
	in, _, before := installed(t)
	path := filepath.Join(in.Dir, git2ctl.ConfigFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var old []string
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.Contains(line, "ci_secrets_key") && !strings.Contains(line, "with_ci") && !strings.Contains(line, "runner:") {
			old = append(old, line)
		}
	}
	if err := os.WriteFile(path, []byte(strings.Join(old, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := git2ctl.LoadConfig(in.Dir); err != nil || c.Secrets.CISecretsKey != "" {
		t.Fatalf("an old git2.yaml must still load, without a CI key: %v", err)
	}
	if err := in.Upgrade(context.Background(), git2ctl.UpgradeOptions{}); err != nil {
		t.Fatal(err)
	}
	after, err := git2ctl.LoadConfig(in.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if after.Secrets.CISecretsKey == "" {
		t.Fatal("upgrade left the instance without a CI key")
	}
	if after.Secrets.PostgresPassword != before.Secrets.PostgresPassword || after.Secrets.JWTSecret != before.Secrets.JWTSecret {
		t.Fatal("upgrade changed a secret the volumes were created with")
	}
	if after.Source.CISvcImage != git2ctl.DefaultCISvcImage {
		t.Fatalf("upgrade left ci_svc_image %q, want the default", after.Source.CISvcImage)
	}
}

// An instance on an image git2ctl once chose by default moves to today's
// default; an image the operator chose stays.
func TestUpgradeMovesAnOldDefaultCISvcImage(t *testing.T) {
	for _, tc := range []struct{ stored, want string }{
		{"ghcr.io/git2-project/ci-svc:sha-95e6ae8", git2ctl.DefaultCISvcImage},
		{"registry.example.com/ci-svc:mine", "registry.example.com/ci-svc:mine"},
	} {
		in, _, _ := installed(t)
		path := filepath.Join(in.Dir, git2ctl.ConfigFile)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		raw = []byte(strings.Replace(string(raw), "ci_svc_image: "+git2ctl.DefaultCISvcImage, "ci_svc_image: "+tc.stored, 1))
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if c, _ := git2ctl.LoadConfig(in.Dir); c.Source.CISvcImage != tc.stored {
			t.Fatalf("setup: ci_svc_image = %q, want %q", c.Source.CISvcImage, tc.stored)
		}
		if err := in.Upgrade(context.Background(), git2ctl.UpgradeOptions{}); err != nil {
			t.Fatal(err)
		}
		if c, _ := git2ctl.LoadConfig(in.Dir); c.Source.CISvcImage != tc.want {
			t.Errorf("stored %s: after upgrade %q, want %q", tc.stored, c.Source.CISvcImage, tc.want)
		}
	}
}

// Moving to a source builds ci-svc; moving to an image stops building it.
func TestUpgradeMovesCISvcBetweenSourceAndImage(t *testing.T) {
	in, _, _ := installed(t)
	const src = "https://github.com/git2-project/git2-runner.git#main"
	if err := in.Upgrade(context.Background(), git2ctl.UpgradeOptions{RunnerSrc: src}); err != nil {
		t.Fatal(err)
	}
	if c, _ := git2ctl.LoadConfig(in.Dir); c.Source.Runner != src {
		t.Fatalf("runner = %q, want %s", c.Source.Runner, src)
	}
	const img = "ghcr.io/git2-project/ci-svc:0.5.0"
	if err := in.Upgrade(context.Background(), git2ctl.UpgradeOptions{CISvcImage: img}); err != nil {
		t.Fatal(err)
	}
	if c, _ := git2ctl.LoadConfig(in.Dir); c.Source.Runner != "" || c.Source.CISvcImage != img {
		t.Fatalf("source = %+v, want image %s and no runner source", c.Source, img)
	}
	err := in.Upgrade(context.Background(), git2ctl.UpgradeOptions{RunnerSrc: src, CISvcImage: img})
	if err == nil {
		t.Fatal("both a runner source and an image were accepted")
	}
}

// git2-runner deploy.md §5: turning CI on replays every push still pending in
// git_svc.outbox, and each with a .git2-ci.yml starts a pipeline.
func TestUpgradeWarnsWhenItTurnsCIOn(t *testing.T) {
	in, d, _ := installed(t)
	c, err := git2ctl.LoadConfig(in.Dir)
	if err != nil {
		t.Fatal(err)
	}
	c.WithCI = true
	raw, err := c.YAML()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(in.Dir, git2ctl.ConfigFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	d.ciHealth, d.pendingPushes = "healthy", "3"
	var out strings.Builder
	in.Out = &out
	if err := in.Upgrade(context.Background(), git2ctl.UpgradeOptions{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "3 pending pushes") {
		t.Fatalf("no outbox warning in:\n%s", out.String())
	}
	d.ciContainer = "0123abcd\n"
	out.Reset()
	if err := in.Upgrade(context.Background(), git2ctl.UpgradeOptions{}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "outbox") {
		t.Fatalf("warned although ci-svc already exists:\n%s", out.String())
	}
}

func TestUpgradeWithoutCIDoesNotAskTheOutbox(t *testing.T) {
	in, d, _ := installed(t)
	var out strings.Builder
	in.Out = &out
	if err := in.Upgrade(context.Background(), git2ctl.UpgradeOptions{}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "outbox") || d.composeCall("psql") != nil {
		t.Fatalf("an instance without CI was asked about its outbox:\n%s", out.String())
	}
}

// A git2.yaml written by git2ctl before #35, verbatim in shape: it has the
// old default source.runner and no ci_svc_image. It must move to the
// pinned image, not keep building ci-svc from git2-runner main.
func TestUpgradeMovesAPre35InstallToTheImage(t *testing.T) {
	in, _, before := installed(t)
	old := "version: 1\n" +
		"external_url: " + before.ExternalURL + "\n" +
		"http_port: " + strconv.Itoa(before.HTTPPort) + "\n" +
		"with_git_svc: false\n" +
		"with_ci: false\n" +
		"source:\n" +
		"  git2: https://github.com/git2-project/git2.git#dev/main\n" +
		"  codeplane: https://github.com/git2-project/git2-codeplane.git#v0.4.0\n" +
		"  runner: https://github.com/git2-project/git2-runner.git#main\n" +
		"secrets:\n" +
		"  postgres_password: " + before.Secrets.PostgresPassword + "\n" +
		"  jwt_secret: " + before.Secrets.JWTSecret + "\n" +
		"  ci_secrets_key: " + before.Secrets.CISecretsKey + "\n"
	if err := os.WriteFile(filepath.Join(in.Dir, git2ctl.ConfigFile), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := in.Upgrade(context.Background(), git2ctl.UpgradeOptions{}); err != nil {
		t.Fatal(err)
	}
	after, err := git2ctl.LoadConfig(in.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if after.Source.Runner != "" || after.Source.CISvcImage != git2ctl.DefaultCISvcImage {
		t.Fatalf("source = %+v, want the default image and no runner source", after.Source)
	}
}

// A build from git2-runner main chosen after #35 is not the legacy default.
// Also when git2.yaml still names the previous default image: moving that
// image must not make the build from main look like a pre-#35 git2.yaml.
func TestUpgradeKeepsADeliberateBuildFromMain(t *testing.T) {
	const src = "https://github.com/git2-project/git2-runner.git#main"
	for _, stored := range []string{git2ctl.DefaultCISvcImage, "ghcr.io/git2-project/ci-svc:sha-95e6ae8"} {
		c, err := git2ctl.NewConfig(git2ctl.InstallOptions{ExternalURL: "http://127.0.0.1:" + strconv.Itoa(freePort(t)),
			WithGitSvc: true, RunnerSrc: src})
		if err != nil {
			t.Fatal(err)
		}
		d := okDocker()
		d.ciHealth, d.ciContainer = "healthy", "0123abcd\n"
		in, _ := installer(t, d, readyProbe)
		if err := in.Install(context.Background(), c); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(in.Dir, git2ctl.ConfigFile)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		raw = []byte(strings.Replace(string(raw), "ci_svc_image: "+git2ctl.DefaultCISvcImage, "ci_svc_image: "+stored, 1))
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := in.Upgrade(context.Background(), git2ctl.UpgradeOptions{}); err != nil {
			t.Fatal(err)
		}
		after, _ := git2ctl.LoadConfig(in.Dir)
		if after.Source.Runner != src {
			t.Fatalf("stored %s: runner = %q, want the chosen %s kept", stored, after.Source.Runner, src)
		}
		if after.Source.CISvcImage != git2ctl.DefaultCISvcImage {
			t.Errorf("stored %s: ci_svc_image = %q, want %s", stored, after.Source.CISvcImage, git2ctl.DefaultCISvcImage)
		}
	}
}
