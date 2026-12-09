package snapshot_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"gocloud.dev/blob"
	"gocloud.dev/blob/memblob"

	"github.com/git2-project/git2-deploy/internal/backup"
	"github.com/git2-project/git2-deploy/internal/snapshot"
)

// maxArchive is the ceiling the tests pass to Fetch.
const maxArchive = 1 << 20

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
	dir, err := snapshot.Fetch(ctx, b, latest, t.TempDir(), maxArchive)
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
		"snapshot.json announces a huge archive": func(t *testing.T, b *blob.Bucket, key string) {
			raw, err := b.ReadAll(ctx, key+snapshot.IndexName)
			if err != nil {
				t.Fatal(err)
			}
			var idx snapshot.Index
			if err := json.Unmarshal(raw, &idx); err != nil {
				t.Fatal(err)
			}
			idx.Archive.Size = 1 << 40
			forged, _ := json.Marshal(idx)
			if err := b.WriteAll(ctx, key+snapshot.IndexName, forged, nil); err != nil {
				t.Fatal(err)
			}
			if err := b.WriteAll(ctx, key+snapshot.ArchiveName, bytes.Repeat([]byte{1}, 4<<20), nil); err != nil {
				t.Fatal(err)
			}
		},
		"snapshot.json over 1 MiB": func(t *testing.T, b *blob.Bucket, key string) {
			raw, err := b.ReadAll(ctx, key+snapshot.IndexName)
			if err != nil {
				t.Fatal(err)
			}
			// Still valid JSON: only the size cap can refuse it.
			padded := append(bytes.Repeat([]byte(" "), 1<<20), raw...)
			if err := b.WriteAll(ctx, key+snapshot.IndexName, padded, nil); err != nil {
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
			dir, err := snapshot.Fetch(ctx, b, dirName, dst, maxArchive)
			if err == nil && name != "flipped byte" {
				t.Fatal("Fetch accepted it; only Verify can catch a flipped byte")
			}
			if err == nil {
				_, err = snapshot.Verify(dir, f.id)
			}
			if !errors.Is(err, snapshot.ErrDamaged) {
				t.Fatalf("err = %v, want ErrDamaged", err)
			}
			if err == nil || dir == "" {
				// Fetch itself refused: it leaves nothing behind.
				if _, serr := os.Stat(filepath.Join(dst, dirName)); serr == nil {
					t.Error("a failed Fetch left its directory")
				}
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

// The caller's ceiling holds even for an honest snapshot that is too big.
func TestFetchCeiling(t *testing.T) {
	f := newFixture(t)
	b := memblob.OpenBucket(nil)
	name := published(t, f, b)
	dst := t.TempDir()
	if _, err := snapshot.Fetch(context.Background(), b, name, dst, f.archiveSize(t)-1); !errors.Is(err, snapshot.ErrDamaged) {
		t.Fatalf("err = %v, want ErrDamaged", err)
	}
	if entries, _ := os.ReadDir(dst); len(entries) != 0 {
		t.Errorf("Fetch over the ceiling wrote %d entries", len(entries))
	}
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
		if _, err := snapshot.Fetch(ctx, b, body, t.TempDir(), maxArchive); err == nil {
			t.Errorf("Fetch(%q) succeeded", body)
		}
	}
}

// A file target holds the same layout as the bucket, so Verify (and the
// restore) can read it in place; the directories are private and no
// .attrs sidecar files appear. fileblob creates the files themselves 0666
// minus the umask, with no option to change it: the 0700 directories keep
// them private.
func TestFileTargetLayout(t *testing.T) {
	ctx := context.Background()
	// An existing, world-readable directory such as /var/backups: what
	// backup-svc creates inside it is still private.
	root := filepath.Join(t.TempDir(), "backups-disk")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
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
	err = filepath.Walk(filepath.Join(root, "backups"), func(p string, fi os.FileInfo, err error) error {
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

// fifo replaces a staged file with a named pipe, so Publish blocks while it
// uploads that file; feed then writes the original bytes into it.
func fifo(t *testing.T, path string) (feed func()) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("no named pipes here: %v", err)
	}
	return func() {
		w, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = w.Write(body)
		_ = w.Close()
	}
}

func staged(t *testing.T) (*fixture, string) {
	t.Helper()
	f := newFixture(t)
	if _, err := snapshot.Write(context.Background(), f.root, f.in); err != nil {
		t.Fatal(err)
	}
	return f, snapshot.DirName(createdAt, snapID)
}

// The archive is complete in the bucket before snapshot.json starts: while
// the archive is still uploading, there is no snapshot.json to restore from.
func TestArchiveBeforeIndex(t *testing.T) {
	f, name := staged(t)
	feed := fifo(t, filepath.Join(f.dir(), snapshot.ArchiveName))
	b := memblob.OpenBucket(nil)
	done := make(chan error, 1)
	go func() { done <- snapshot.Publish(context.Background(), b, f.root, name) }()
	time.Sleep(100 * time.Millisecond) // Publish is now blocked on the archive
	if exists(t, b, snapshot.Prefix+name+"/"+snapshot.IndexName) {
		t.Fatal("snapshot.json is in the bucket before the archive")
	}
	feed()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A job cancelled after the archive went up (shutdown, timeout) still
// removes it. memblob ignores the context of Delete, so this does not prove
// the cleanup's own context; TestCancelledPublishCleansUpOnS3 (MinIO) does.
func TestCancelledPublishRemovesTheArchive(t *testing.T) {
	f, name := staged(t)
	feed := fifo(t, filepath.Join(f.dir(), snapshot.IndexName))
	b := memblob.OpenBucket(nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- snapshot.Publish(ctx, b, f.root, name) }()
	time.Sleep(100 * time.Millisecond) // the archive is up, snapshot.json blocked
	cancel()
	feed()
	if err := <-done; err == nil {
		t.Fatal("a cancelled publish succeeded")
	}
	key := snapshot.Prefix + name + "/"
	if exists(t, b, key+snapshot.ArchiveName) || exists(t, b, key+snapshot.IndexName) {
		t.Error("the cancelled snapshot's objects are still in the bucket")
	}
}

// A snapshot with its snapshot.json is complete: a failed latest keeps it.
func TestFailedLatestKeepsTheSnapshot(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	b, err := backup.Open(ctx, backup.Target{Kind: backup.KindFile, Path: root}, backup.Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	// A directory where latest goes: the rename onto it fails.
	if err := os.MkdirAll(filepath.Join(root, "backups", snapshot.LatestName, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	f, name := staged(t)
	if err := snapshot.Publish(ctx, b, f.root, name); err == nil {
		t.Fatal("publish succeeded with latest unwritable")
	}
	key := snapshot.Prefix + name + "/"
	if !exists(t, b, key+snapshot.ArchiveName) || !exists(t, b, key+snapshot.IndexName) {
		t.Error("a complete snapshot was deleted because latest failed")
	}
}

// backup.Take removes its staging copy whether the upload worked or not.
func TestTakeRemovesStaging(t *testing.T) {
	ctx := context.Background()
	for name, b := range map[string]*blob.Bucket{"ok": memblob.OpenBucket(nil), "closed bucket": closedBucket()} {
		f := newFixture(t)
		_, err := backup.Take(ctx, b, f.root, f.in)
		if (err == nil) != (name == "ok") {
			t.Fatalf("%s: err = %v", name, err)
		}
		if _, err := os.Stat(f.dir()); !os.IsNotExist(err) {
			t.Errorf("%s: staging copy left at %s", name, f.dir())
		}
	}
}

func closedBucket() *blob.Bucket {
	b := memblob.OpenBucket(nil)
	_ = b.Close()
	return b
}
