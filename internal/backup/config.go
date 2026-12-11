// Package backup holds what backup-svc needs around a snapshot (WBS-12.2,
// FR-70): the bucket it writes to, opened from git2.yaml, and the nightly
// schedule. The snapshot itself is internal/snapshot.
package backup

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"path/filepath"
	"strings"

	"filippo.io/age"

	"github.com/git2-project/git2-deploy/internal/snapshot"
)

// Target kinds in git2.yaml. They match backup.v1 BackupTarget.Kind.
const (
	KindFile = "file"
	KindS3   = "s3"
)

// DefaultSchedule applies when git2.yaml's backup section has no schedule
// key: 02:00 UTC every night. backup-svc's backup_settings (#40) takes over
// once an admin changes it in the Console.
const DefaultSchedule = "0 2 * * *"

// Config is the backup section of git2.yaml. The target and the recipient
// live only here, never in the database, so admin-api can never read the
// bucket credentials and a restore needs only the bucket and the private key
// (Software Design Report, backup-svc). The credentials are in git2.yaml's
// secrets section (Credentials).
type Config struct {
	Target Target `yaml:"target"`
	// Recipient is the operator's age X25519 public key ("age1...").
	Recipient string `yaml:"recipient"`
	// Schedule is a five-field cron expression in UTC. Missing means
	// DefaultSchedule; an explicit "" turns scheduled snapshots off.
	Schedule *string `yaml:"schedule,omitempty"`
}

// EffectiveSchedule is the cron expression scheduled snapshots follow.
func (c Config) EffectiveSchedule() string {
	if c.Schedule == nil {
		return DefaultSchedule
	}
	return *c.Schedule
}

// Target is where snapshots go: a directory on this server, or an
// S3-compatible bucket (AWS S3, R2, MinIO, Garage, Ceph ...).
type Target struct {
	Kind string `yaml:"kind"`
	// Path is the directory of a file target, absolute.
	Path string `yaml:"path,omitempty"`
	// Bucket and Prefix name an s3 target. Prefix, if set, ends in "/";
	// backup-svc writes under Prefix + "backups/".
	Bucket string `yaml:"bucket,omitempty"`
	Prefix string `yaml:"prefix,omitempty"`
	// Endpoint is the S3 API's base URL; empty means AWS itself. It must be
	// https, except on this machine (127.0.0.1 or localhost).
	Endpoint string `yaml:"endpoint,omitempty"`
	Region   string `yaml:"region,omitempty"`
	// PathStyle puts the bucket in the URL path (MinIO and most
	// self-hosted servers) instead of the host name.
	PathStyle bool `yaml:"path_style,omitempty"`
}

// Credentials are an S3 access key. They come only from git2.yaml, never
// from the server's environment or an instance role, so the key in use is
// always the one the operator wrote down. They print as "[redacted]" in
// every fmt verb, in slog and in JSON, so an error or a log line cannot
// carry them; only YAML (git2.yaml itself) writes the values.
type Credentials struct {
	AccessKeyID     string `yaml:"access_key_id"`
	SecretAccessKey string `yaml:"secret_access_key"`
}

const redacted = "[redacted]"

// Format covers every verb (%d, %x ... included), not only %v and %s.
func (Credentials) Format(f fmt.State, _ rune)   { _, _ = io.WriteString(f, redacted) }
func (Credentials) String() string               { return redacted }
func (Credentials) GoString() string             { return redacted }
func (Credentials) LogValue() slog.Value         { return slog.StringValue(redacted) }
func (Credentials) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }

// Validate checks the section as git2ctl reads git2.yaml, so a mistake is
// found when the operator saves it, not at 02:00.
func (c Config) Validate(creds Credentials) error {
	// The input is never echoed: an operator who pastes the private key
	// here would see it in the error.
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(c.Recipient)), "AGE-SECRET-KEY-") {
		return errors.New("backup.recipient holds an age private key: put the public key (age1...) here and keep the private key off this server")
	}
	if _, err := age.ParseX25519Recipient(c.Recipient); err != nil {
		return errors.New("backup.recipient must be an age public key (age1...)")
	}
	if _, err := ParseSchedule(c.EffectiveSchedule()); err != nil {
		return err
	}
	return c.Target.validate(creds)
}

func (t Target) validate(creds Credentials) error {
	switch t.Kind {
	case KindFile:
		if !filepath.IsAbs(t.Path) {
			return errors.New("backup.target.path must be an absolute directory")
		}
		if t != (Target{Kind: KindFile, Path: t.Path}) || creds != (Credentials{}) {
			return errors.New("a file target takes only backup.target.path, and no key in secrets.backup")
		}
		return nil
	case KindS3:
		if t.Bucket == "" || t.Region == "" {
			return errors.New("an s3 target needs backup.target.bucket and backup.target.region")
		}
		if t.Prefix != "" && (!strings.HasSuffix(t.Prefix, "/") || strings.HasPrefix(t.Prefix, "/") || strings.Contains(t.Prefix, "..")) {
			return errors.New("backup.target.prefix must be relative and end in \"/\", for example \"git2/\"")
		}
		if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
			return errors.New("an s3 target needs secrets.backup.access_key_id and secret_access_key")
		}
		return checkEndpoint(t.Endpoint)
	default:
		return fmt.Errorf("backup.target.kind must be %q or %q", KindFile, KindS3)
	}
}

// checkEndpoint allows https anywhere and plain http only on this machine,
// like git2's own URL (NFR-04). SigV4 never sends the secret key, but plain
// HTTP would still show who reads and writes which object.
func checkEndpoint(endpoint string) error {
	if endpoint == "" {
		return nil
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return errors.New("backup.target.endpoint must be scheme://host[:port]")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if host == "localhost" || net.ParseIP(host).IsLoopback() {
			return nil
		}
	}
	return errors.New("backup.target.endpoint must be https (plain http only for 127.0.0.1 or localhost)")
}

func isPlainHTTP(endpoint string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && u.Scheme == "http"
}

// DisplayName is the target for people to read (backup.v1
// BackupTarget.display_name): where the snapshots are, as in the
// contract's "s3://acme-git2/backups/", so <display_name>latest is the
// pointer git2ctl restore reads. No credentials, no endpoint, no query.
func (t Target) DisplayName() string {
	if t.Kind == KindFile {
		return "file://" + filepath.ToSlash(t.Path) + "/" + snapshot.Prefix
	}
	return "s3://" + t.Bucket + "/" + t.Prefix + snapshot.Prefix
}
