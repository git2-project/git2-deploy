package git2ctl_test

import (
	"context"
	"errors"
	"github.com/git2-project/git2-deploy/internal/git2ctl"
	"os"
	"path/filepath"
	"slices"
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
	if after.Source.Runner == "" {
		t.Fatal("upgrade left the runner source empty")
	}
}
