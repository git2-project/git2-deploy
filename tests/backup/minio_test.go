//go:build bucket

// The acceptance of git2-deploy#31 against a real S3 server: a scheduled
// snapshot lands in MinIO and in a local directory, and the copy read back
// from each passes the manifest check. Run with `make test-bucket`, which
// starts MinIO, sets GIT2_TEST_S3_*, and stops it afterwards.
package backup_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"gocloud.dev/blob"

	"github.com/git2-project/git2-deploy/internal/backup"
	"github.com/git2-project/git2-deploy/internal/snapshot"
)

const repoID = "11111111-1111-4111-8111-111111111111"

type oneRepo struct{}

func (oneRepo) RepositoryIDs(context.Context) ([]string, error) { return []string{repoID}, nil }
func (oneRepo) WriteBundle(_ context.Context, _ string, w io.Writer) error {
	_, err := io.WriteString(w, "# v2 git bundle\nA")
	return err
}

// minioTarget reads the server make test-bucket started. Without it the
// test fails: a skipped acceptance test would look like a passing one.
func minioTarget(t *testing.T) (backup.Target, backup.Credentials) {
	t.Helper()
	env := func(k string) string {
		v := os.Getenv(k)
		if v == "" {
			t.Fatalf("%s is not set: run this test with `make test-bucket`", k)
		}
		return v
	}
	tg := backup.Target{Kind: backup.KindS3, Endpoint: env("GIT2_TEST_S3_ENDPOINT"), Bucket: env("GIT2_TEST_S3_BUCKET"),
		Prefix: "git2/", Region: "us-east-1", PathStyle: true}
	creds := backup.Credentials{AccessKeyID: env("GIT2_TEST_S3_ACCESS_KEY"), SecretAccessKey: env("GIT2_TEST_S3_SECRET_KEY")}
	createBucket(t, tg, creds)
	return tg, creds
}

func createBucket(t *testing.T, tg backup.Target, creds backup.Credentials) {
	t.Helper()
	client := s3.New(s3.Options{
		Region: tg.Region, BaseEndpoint: aws.String(tg.Endpoint), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider(creds.AccessKeyID, creds.SecretAccessKey, ""),
	})
	_, err := client.CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: aws.String(tg.Bucket)})
	var owned *types.BucketAlreadyOwnedByYou
	if err != nil && !errors.As(err, &owned) {
		t.Fatalf("create bucket: %v", err)
	}
}

func input(t *testing.T, recipient string, now time.Time) snapshot.Input {
	t.Helper()
	cfg := filepath.Join(t.TempDir(), "git2.yaml")
	if err := os.WriteFile(cfg, []byte("version: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return snapshot.Input{
		ID: "0193a5f0-7c2e-7b3a-9d41-" + now.Format("150405") + "000000", CreatedAt: now, Git2Version: "1.0.0-test",
		Recipient: recipient, Repositories: oneRepo{}, Config: cfg,
		Database: func(_ context.Context, w io.Writer) error { _, err := io.WriteString(w, "PGDMP"); return err },
	}
}

func TestScheduledSnapshotLandsInMinIOAndOnDisk(t *testing.T) {
	ctx := context.Background()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	minioT, minioCreds := minioTarget(t)
	fileT := backup.Target{Kind: backup.KindFile, Path: filepath.Join(t.TempDir(), "disk")}
	targets := map[string]*blob.Bucket{}
	for name, tc := range map[string]struct {
		t backup.Target
		c backup.Credentials
	}{"minio": {minioT, minioCreds}, "disk": {fileT, backup.Credentials{}}} {
		b, err := backup.Open(ctx, tc.t, tc.c)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer b.Close()
		targets[name] = b
	}

	// One scheduled run, on a clock that jumps to the next minute.
	clock := &fakeClock{now: time.Now().UTC().Truncate(time.Second)}
	runCtx, cancel := context.WithCancel(ctx)
	staging := t.TempDir()
	var jobErr error
	var published string
	s := &backup.Scheduler{
		Schedule: func() string { return "* * * * *" },
		Now:      clock.Now, After: clock.After,
		Job: func(ctx context.Context) error {
			defer func() { clock.stop(); cancel() }()
			in := input(t, id.Recipient().String(), clock.Now())
			if _, jobErr = snapshot.Write(ctx, staging, in); jobErr != nil {
				return jobErr
			}
			published = snapshot.DirName(in.CreatedAt, in.ID)
			for _, b := range targets {
				if jobErr = snapshot.Publish(ctx, b, staging, published); jobErr != nil {
					return jobErr
				}
			}
			return nil
		},
	}
	if err := s.Run(runCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v", err)
	}
	if jobErr != nil || published == "" {
		t.Fatalf("scheduled job: %v (published %q)", jobErr, published)
	}

	for name, b := range targets {
		latest, err := snapshot.Latest(ctx, b)
		if err != nil || latest != published {
			t.Fatalf("%s: latest = %q, %v; want %q", name, latest, err, published)
		}
		dir, err := snapshot.Fetch(ctx, b, latest, t.TempDir())
		if err != nil {
			t.Fatalf("%s: fetch: %v", name, err)
		}
		if _, err := snapshot.Verify(dir, id); err != nil {
			t.Fatalf("%s: the copy read back fails the manifest check: %v", name, err)
		}
	}
}

// A wrong key fails the upload with an error that does not carry it, and
// leaves nothing in the bucket.
func TestWrongKeyFailsCleanly(t *testing.T) {
	ctx := context.Background()
	tg, creds := minioTarget(t)
	tg.Prefix = "wrong-key/"
	wrong := backup.Credentials{AccessKeyID: creds.AccessKeyID, SecretAccessKey: "wrong-" + creds.SecretAccessKey}
	b, err := backup.Open(ctx, tg, wrong)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	staging := t.TempDir()
	in := input(t, id.Recipient().String(), time.Now().UTC().Truncate(time.Second))
	if _, err := snapshot.Write(ctx, staging, in); err != nil {
		t.Fatal(err)
	}
	err = snapshot.Publish(ctx, b, staging, snapshot.DirName(in.CreatedAt, in.ID))
	if err == nil {
		t.Fatal("publish with a wrong key succeeded")
	}
	if strings.Contains(err.Error(), wrong.SecretAccessKey) || strings.Contains(err.Error(), creds.SecretAccessKey) {
		t.Errorf("error carries the secret key: %v", err)
	}
	right, err := backup.Open(ctx, tg, creds)
	if err != nil {
		t.Fatal(err)
	}
	defer right.Close()
	if obj, _ := right.List(&blob.ListOptions{}).Next(ctx); obj != nil {
		t.Errorf("the bucket holds %s after a failed publish", obj.Key)
	}
}
