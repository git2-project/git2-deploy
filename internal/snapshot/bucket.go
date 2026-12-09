package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"gocloud.dev/blob"
	"gocloud.dev/gcerrors"
)

// Prefix is backup-svc's part of the instance bucket (snapshot-format.md).
// Other lanes keep their own prefixes and never write here.
const Prefix = "backups/"

// maxIndex bounds snapshot.json and latest, read into memory.
const maxIndex = 1 << 20

// Publish uploads the snapshot that Write left in root/dirName to the
// bucket, under Prefix, in the order the format requires: the archive,
// then snapshot.json, then latest. A blob becomes readable only once its
// write has finished (gocloud.dev/blob Bucket.NewWriter), so no reader can
// see snapshot.json before the whole archive, or latest before
// snapshot.json. If the archive or snapshot.json fails, what was written of
// this snapshot is deleted and latest is left alone. Once snapshot.json is
// up the snapshot is complete, so a failed latest keeps it: it is listed,
// and an older latest still names a whole snapshot.
//
// The archive goes to Upload as the *os.File itself: s3blob's multipart
// upload sizes its parts from a seekable reader, which keeps a large archive
// under S3's 10,000-part limit. Do not wrap it.
func Publish(ctx context.Context, b *blob.Bucket, root, dirName string) (err error) {
	if !validDirName(dirName) {
		return fmt.Errorf("snapshot directory %q is not <time>_<uuid>", dirName)
	}
	dir := filepath.Join(root, dirName)
	written := []string{}
	defer func() {
		if err == nil {
			return
		}
		// A fresh context: ctx may be the reason for the failure.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		for _, key := range written {
			if derr := b.Delete(cleanup, key); derr != nil {
				err = errors.Join(err, fmt.Errorf("remove the partial %s: %w", path.Base(key), derr))
			}
		}
	}()
	for _, o := range []struct{ name, contentType string }{
		{ArchiveName, "application/octet-stream"},
		{IndexName, "application/json"},
	} {
		key := Prefix + dirName + "/" + o.name
		if err := uploadFile(ctx, b, key, filepath.Join(dir, o.name), o.contentType); err != nil {
			return fmt.Errorf("upload %s: %w", o.name, err)
		}
		written = append(written, key)
	}
	written = nil // complete from here on: never deleted
	opts := &blob.WriterOptions{ContentType: "text/plain"}
	if err := b.WriteAll(ctx, Prefix+LatestName, []byte(dirName+"\n"), opts); err != nil {
		return fmt.Errorf("upload %s: %w", LatestName, err)
	}
	return nil
}

func uploadFile(ctx context.Context, b *blob.Bucket, key, file, contentType string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	return b.Upload(ctx, key, f, &blob.WriterOptions{ContentType: contentType})
}

// Latest returns the directory name that latest points at.
func Latest(ctx context.Context, b *blob.Bucket) (string, error) {
	raw, err := readSmall(ctx, b, Prefix+LatestName)
	if err != nil {
		return "", err
	}
	name := strings.TrimSpace(string(raw))
	if !validDirName(name) {
		return "", fmt.Errorf("%w: %s names %q", ErrDamaged, LatestName, name)
	}
	return name, nil
}

// Fetch downloads snapshot dirName from the bucket into dst/dirName and
// returns that directory, for Verify. Everything in the bucket is untrusted,
// snapshot.json included, so the caller sets the ceiling: an archive that
// snapshot.json or the bucket says is larger than maxArchive is refused
// before a byte is written, and no more than snapshot.json announces is ever
// downloaded. On error dst/dirName is removed.
func Fetch(ctx context.Context, b *blob.Bucket, dirName, dst string, maxArchive int64) (_ string, err error) {
	if !validDirName(dirName) {
		return "", fmt.Errorf("snapshot directory %q is not <time>_<uuid>", dirName)
	}
	key := Prefix + dirName + "/"
	rawIndex, err := readSmall(ctx, b, key+IndexName)
	if err != nil {
		return "", err
	}
	idx, err := parseIndex(rawIndex)
	if err != nil {
		return "", err
	}
	if idx.Archive.Size <= 0 || idx.Archive.Size > maxArchive {
		return "", fmt.Errorf("%w: archive of %d bytes, the limit is %d", ErrDamaged, idx.Archive.Size, maxArchive)
	}
	dir := filepath.Join(dst, dirName)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()
	if err := os.WriteFile(filepath.Join(dir, IndexName), rawIndex, 0o600); err != nil {
		return "", err
	}
	if err := download(ctx, b, key+ArchiveName, filepath.Join(dir, ArchiveName), idx.Archive.Size); err != nil {
		return "", err
	}
	return dir, nil
}

// download refuses an object whose size differs from limit before reading
// it, and copies at most limit+1 bytes in case the size changes mid-read:
// one byte more is enough for Verify's size check to fail.
func download(ctx context.Context, b *blob.Bucket, key, file string, limit int64) error {
	r, err := b.NewReader(ctx, key, nil)
	if err != nil {
		return notFound(err, key)
	}
	defer r.Close()
	if r.Size() != limit {
		return fmt.Errorf("%w: %s is %d bytes, %s says %d", ErrDamaged, path.Base(key), r.Size(), IndexName, limit)
	}
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, io.LimitReader(r, limit+1)); err != nil {
		f.Close()
		return fmt.Errorf("download %s: %w", key, err)
	}
	return f.Close()
}

func readSmall(ctx context.Context, b *blob.Bucket, key string) ([]byte, error) {
	r, err := b.NewReader(ctx, key, nil)
	if err != nil {
		return nil, notFound(err, key)
	}
	defer r.Close()
	raw, err := io.ReadAll(io.LimitReader(r, maxIndex+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxIndex {
		return nil, fmt.Errorf("%w: %s is too large", ErrDamaged, key)
	}
	return raw, nil
}

// notFound turns a missing object into ErrDamaged: a snapshot without its
// snapshot.json did not finish and is never restored.
func notFound(err error, key string) error {
	if gcerrors.Code(err) == gcerrors.NotFound {
		return fmt.Errorf("%w: %s is not in the bucket", ErrDamaged, key)
	}
	return err
}

// validDirName accepts only what DirName writes, so a name read from latest
// cannot point outside Prefix or outside dst.
func validDirName(name string) bool {
	ts, id, ok := strings.Cut(name, "_")
	if !ok {
		return false
	}
	if _, err := time.Parse(dirTimeLayout, ts); err != nil {
		return false
	}
	u, err := uuid.Parse(id)
	return err == nil && u.String() == id
}
