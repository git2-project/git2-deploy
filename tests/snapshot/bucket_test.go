package snapshot_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"gocloud.dev/blob"
	"gocloud.dev/blob/memblob"

	"github.com/git2-project/git2-deploy/internal/backup"
	"github.com/git2-project/git2-deploy/internal/snapshot"
)

// published writes the fixture's snapshot and publishes it to b.
func published(t *testing.T, f *fixture, b *blob.Bucket) string {
	t.Helper()
	ctx := context.Background()
	if _, err := snapshot.Write(ctx, f.root, f.in); err != nil {
		t.Fatal(err)
	}
	name := snapshot.DirName(createdAt, snapID)
	if err := snapshot.Publish(ctx, b, f.root, name); err != nil {
		t.Fatalf("publish: %v", err)
	}
	return name
}

func exists(t *testing.T, b *blob.Bucket, key string) bool {
	t.Helper()
	ok, err := b.Exists(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// The acceptance of #31 in miniature: what goes into the bucket comes back
// and passes the manifest check.
func TestPublishFetchVerify(t *testing.T) {
	f := newFixture(t)
	b := memblob.OpenBucket(nil)
	name := published(t, f, b)
	ctx := context.Background()

	latest, err := snapshot.Latest(ctx, b)
	if err != nil || latest != name {
		t.Fatalf("latest = %q, %v; want %q", latest, err, name)
	}
	dir, err := snapshot.Fetch(ctx, b, latest, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m, err := snapshot.Verify(dir, f.id)
	if err != nil {
		t.Fatalf("verify the copy read back: %v", err)
	}
	if m.ID != snapID || len(m.Files) != 5 {
		t.Errorf("manifest %+v", m)
	}
}

// snapshot.json only after the archive, latest only after snapshot.json: a
// failed upload leaves neither, removes what it wrote, and keeps the old
// latest.
func TestFailedPublishLeavesLatestAlone(t *testing.T) {
	ctx := context.Background()
	b := memblob.OpenBucket(nil)
	const oldLatest = "20261122T020000Z_0193a5f0-7c2e-7b3a-9d41-000000000000\n"
	if err := b.WriteAll(ctx, snapshot.Prefix+snapshot.LatestName, []byte(oldLatest), nil); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	if _, err := snapshot.Write(ctx, f.root, f.in); err != nil {
		t.Fatal(err)
	}
	name := snapshot.DirName(createdAt, snapID)
	// The archive uploads; snapshot.json then fails.
	if err := os.Remove(filepath.Join(f.dir(), snapshot.IndexName)); err != nil {
		t.Fatal(err)
	}
	if err := snapshot.Publish(ctx, b, f.root, name); err == nil {
		t.Fatal("publish without snapshot.json succeeded")
	}
	key := snapshot.Prefix + name + "/"
	if exists(t, b, key+snapshot.ArchiveName) || exists(t, b, key+snapshot.IndexName) {
		t.Error("a failed publish left objects of its snapshot in the bucket")
	}
	got, err := b.ReadAll(ctx, snapshot.Prefix+snapshot.LatestName)
	if err != nil || string(got) != oldLatest {
		t.Errorf("latest = %q, %v; want the old %q", got, err, oldLatest)
	}
}

func TestFetchRefusesDamage(t *testing.T) {
	ctx := context.Background()
	cases := map[string]func(t *testing.T, b *blob.Bucket, key string){
		"flipped byte": func(t *testing.T, b *blob.Bucket, key string) {
			raw, err := b.ReadAll(ctx, key+snapshot.ArchiveName)
			if err != nil {
				t.Fatal(err)
			}
			raw[len(raw)/2] ^= 0xff
			if err := b.WriteAll(ctx, key+snapshot.ArchiveName, raw, nil); err != nil {
				t.Fatal(err)
			}
		},
		"archive swapped for a larger one": func(t *testing.T, b *blob.Bucket, key string) {
			raw, err := b.ReadAll(ctx, key+snapshot.ArchiveName)
			if err != nil {
				t.Fatal(err)
			}
			big := append(raw, bytes.Repeat([]byte{0}, 1<<20)...)
			if err := b.WriteAll(ctx, key+snapshot.ArchiveName, big, nil); err != nil {
				t.Fatal(err)
			}
		},
		"no snapshot.json": func(t *testing.T, b *blob.Bucket, key string) {
			if err := b.Delete(ctx, key+snapshot.IndexName); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, damage := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			b := memblob.OpenBucket(nil)
			dirName := published(t, f, b)
			damage(t, b, snapshot.Prefix+dirName+"/")
			dst := t.TempDir()
			dir, err := snapshot.Fetch(ctx, b, dirName, dst)
			if err == nil {
				_, err = snapshot.Verify(dir, f.id)
			}
			if !errors.Is(err, snapshot.ErrDamaged) {
				t.Fatalf("err = %v, want ErrDamaged", err)
			}
			if fi, err := os.Stat(filepath.Join(dst, dirName, snapshot.ArchiveName)); err == nil && fi.Size() > f.archiveSize(t)+1 {
				t.Errorf("fetched %d bytes, more than the index announced plus one", fi.Size())
			}
		})
	}
}

func (f *fixture) archiveSize(t *testing.T) int64 {
	fi, err := os.Stat(filepath.Join(f.dir(), snapshot.ArchiveName))
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// latest is read from the bucket: it must not steer Fetch outside backups/
// or outside the destination directory.
func TestLatestMustNameASnapshot(t *testing.T) {
	ctx := context.Background()
	for _, body := range []string{"../../etc", "20261123T020000Z_../x", "x_" + snapID, "", "20261123T020000Z_not-a-uuid"} {
		b := memblob.OpenBucket(nil)
		if err := b.WriteAll(ctx, snapshot.Prefix+snapshot.LatestName, []byte(body), nil); err != nil {
			t.Fatal(err)
		}
		if _, err := snapshot.Latest(ctx, b); !errors.Is(err, snapshot.ErrDamaged) {
			t.Errorf("latest %q: err = %v, want ErrDamaged", body, err)
		}
		if _, err := snapshot.Fetch(ctx, b, body, t.TempDir()); err == nil {
			t.Errorf("Fetch(%q) succeeded", body)
		}
	}
}

// A file target holds the same layout as the bucket, so Verify (and the
// restore) can read it in place; the directories are private and no
// .attrs sidecar files appear.
func TestFileTargetLayout(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "backups-disk")
	b, err := backup.Open(ctx, backup.Target{Kind: backup.KindFile, Path: root}, backup.Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	f := newFixture(t)
	name := published(t, f, b)
	dir := filepath.Join(root, "backups", name)
	if _, err := snapshot.Verify(dir, f.id); err != nil {
		t.Fatalf("verify in place: %v", err)
	}
	err = filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if filepath.Ext(p) == ".attrs" {
			t.Errorf("sidecar file %s", p)
		}
		if fi.IsDir() && fi.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s is %v, want no access for group and others", p, fi.Mode().Perm())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
