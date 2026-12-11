// Tests for internal/backup (WBS-12.2, git2-deploy#31). They live under
// tests/ by the course rule.
package backup_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"filippo.io/age"
	"go.yaml.in/yaml/v3"

	"github.com/git2-project/git2-deploy/internal/backup"
)

const (
	keyID     = "AKIAEXAMPLEKEYID0001"
	secretKey = "s3-secret-4f9c2a7e1b3d5f60aa"
)

var s3Creds = backup.Credentials{AccessKeyID: keyID, SecretAccessKey: secretKey}

func recipient(t *testing.T) string {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	return id.Recipient().String()
}

func str(s string) *string { return &s }

func s3Target() backup.Target {
	return backup.Target{Kind: backup.KindS3, Bucket: "acme-git2", Prefix: "git2/", Region: "eu-central-1"}
}

func TestValidate(t *testing.T) {
	rcpt := recipient(t)
	file := backup.Target{Kind: backup.KindFile, Path: "/var/backups/git2"}
	type tc struct {
		cfg   backup.Config
		creds backup.Credentials
		ok    bool
	}
	with := func(edit func(*backup.Target)) backup.Target { tg := s3Target(); edit(&tg); return tg }
	cases := map[string]tc{
		"file target":                {backup.Config{Target: file, Recipient: rcpt, Schedule: str(backup.DefaultSchedule)}, backup.Credentials{}, true},
		"s3 target on AWS":           {backup.Config{Target: s3Target(), Recipient: rcpt}, s3Creds, true},
		"MinIO on this machine":      {backup.Config{Target: with(func(t *backup.Target) { t.Endpoint = "http://127.0.0.1:9000"; t.PathStyle = true }), Recipient: rcpt}, s3Creds, true},
		"https endpoint":             {backup.Config{Target: with(func(t *backup.Target) { t.Endpoint = "https://s3.example.test" }), Recipient: rcpt}, s3Creds, true},
		"plain http to another host": {backup.Config{Target: with(func(t *backup.Target) { t.Endpoint = "http://minio.internal:9000" }), Recipient: rcpt}, s3Creds, false},
		"key in the endpoint URL":    {backup.Config{Target: with(func(t *backup.Target) { t.Endpoint = "https://" + keyID + ":" + secretKey + "@s3.example.test" }), Recipient: rcpt}, s3Creds, false},
		"s3 without credentials":     {backup.Config{Target: s3Target(), Recipient: rcpt}, backup.Credentials{}, false},
		"s3 without region":          {backup.Config{Target: with(func(t *backup.Target) { t.Region = "" }), Recipient: rcpt}, s3Creds, false},
		"prefix without slash":       {backup.Config{Target: with(func(t *backup.Target) { t.Prefix = "git2" }), Recipient: rcpt}, s3Creds, false},
		"prefix leaving the bucket":  {backup.Config{Target: with(func(t *backup.Target) { t.Prefix = "../x/" }), Recipient: rcpt}, s3Creds, false},
		"relative file path":         {backup.Config{Target: backup.Target{Kind: backup.KindFile, Path: "backups"}, Recipient: rcpt}, backup.Credentials{}, false},
		"file target with a key":     {backup.Config{Target: file, Recipient: rcpt}, s3Creds, false},
		"unknown kind":               {backup.Config{Target: backup.Target{Kind: "gcs"}, Recipient: rcpt}, backup.Credentials{}, false},
		"no recipient":               {backup.Config{Target: file}, backup.Credentials{}, false},
		"bad schedule":               {backup.Config{Target: file, Recipient: rcpt, Schedule: str("every night")}, backup.Credentials{}, false},
		"schedule with a zone":       {backup.Config{Target: file, Recipient: rcpt, Schedule: str("CRON_TZ=Europe/Istanbul 0 2 * * *")}, backup.Credentials{}, false},
		"never-matching schedule":    {backup.Config{Target: file, Recipient: rcpt, Schedule: str("0 0 31 2 *")}, backup.Credentials{}, false},
		"schedule turned off":        {backup.Config{Target: file, Recipient: rcpt, Schedule: str("")}, backup.Credentials{}, true},
		"file target with a prefix":  {backup.Config{Target: backup.Target{Kind: backup.KindFile, Path: "/var/backups/git2", Prefix: "x/"}, Recipient: rcpt}, backup.Credentials{}, false},
		"descriptor schedule":        {backup.Config{Target: file, Recipient: rcpt, Schedule: str("@daily")}, backup.Credentials{}, false},
	}
	for name, c := range cases {
		err := c.cfg.Validate(c.creds)
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", name, err, c.ok)
		}
		if err != nil && (strings.Contains(err.Error(), secretKey) || strings.Contains(err.Error(), keyID)) {
			t.Errorf("%s: error carries the key: %v", name, err)
		}
	}
}

func TestDisplayNameHasNoSecrets(t *testing.T) {
	tg := s3Target()
	tg.Endpoint = "https://s3.example.test"
	if got := tg.DisplayName(); got != "s3://acme-git2/git2/backups/" {
		t.Errorf("display name = %q", got)
	}
	file := backup.Target{Kind: backup.KindFile, Path: "/var/backups/git2"}
	if got := file.DisplayName(); got != "file:///var/backups/git2/backups/" {
		t.Errorf("display name = %q", got)
	}
}

// The key never reaches a log line or an error message, whatever prints it;
// git2.yaml (YAML) is the one place it is written.
func TestCredentialsAreRedacted(t *testing.T) {
	wrapped := struct {
		Target backup.Target
		Creds  backup.Credentials
	}{s3Target(), s3Creds}
	var out bytes.Buffer
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		fmt.Fprintf(&out, verb+"\n", s3Creds)
		fmt.Fprintf(&out, verb+"\n", wrapped)
	}
	slog.New(slog.NewTextHandler(&out, nil)).Info("t", "creds", s3Creds, "wrapped", wrapped)
	slog.New(slog.NewJSONHandler(&out, nil)).Info("t", "creds", s3Creds, "wrapped", wrapped)
	j, err := json.Marshal(wrapped)
	if err != nil {
		t.Fatal(err)
	}
	out.Write(j)
	for _, leak := range []string{secretKey, keyID} {
		if strings.Contains(out.String(), leak) {
			t.Errorf("output carries %q:\n%s", leak, out.String())
		}
	}
	y, err := yaml.Marshal(s3Creds)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(y), secretKey) {
		t.Errorf("git2.yaml would lose the key: %s", y)
	}
}

// A private key pasted where the public key belongs is named as such and
// never echoed back.
func TestRecipientErrorNeverEchoes(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	file := backup.Target{Kind: backup.KindFile, Path: "/var/backups/git2"}
	for _, bad := range []string{id.String(), "age1" + strings.Repeat("q", 20) + secretKey} {
		err := backup.Config{Target: file, Recipient: bad}.Validate(backup.Credentials{})
		if err == nil {
			t.Fatalf("recipient %q accepted", bad[:12])
		}
		if strings.Contains(err.Error(), bad) || strings.Contains(err.Error(), secretKey) {
			t.Errorf("error echoes the input: %v", err)
		}
	}
	err = backup.Config{Target: file, Recipient: id.String()}.Validate(backup.Credentials{})
	if !strings.Contains(err.Error(), "private key") {
		t.Errorf("error does not name the mistake: %v", err)
	}
}

// git2.yaml without a schedule key backs up nightly; an explicit "" is off.
func TestScheduleDefault(t *testing.T) {
	for body, want := range map[string]string{
		"recipient: x\n":                 backup.DefaultSchedule,
		"recipient: x\nschedule: \"\"\n": "",
		"schedule: \"30 3 * * *\"\n":     "30 3 * * *",
	} {
		var c backup.Config
		if err := yaml.Unmarshal([]byte(body), &c); err != nil {
			t.Fatal(err)
		}
		if got := c.EffectiveSchedule(); got != want {
			t.Errorf("%q: schedule %q, want %q", body, got, want)
		}
	}
}
