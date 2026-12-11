package backup

import (
	"context"
	"os"
	"path/filepath"

	"gocloud.dev/blob"

	"github.com/git2-project/git2-deploy/internal/snapshot"
)

// Take is one snapshot from start to bucket: Write builds it under staging,
// Publish uploads it, and the staging copy is removed either way, so a file
// target never holds the snapshot twice and the plain-text spool never
// outlives the run.
func Take(ctx context.Context, b *blob.Bucket, staging string, in snapshot.Input) (*snapshot.Index, error) {
	idx, err := snapshot.Write(ctx, staging, in)
	if err != nil {
		return nil, err
	}
	dirName := snapshot.DirName(idx.CreatedAt, idx.ID)
	defer func() { _ = os.RemoveAll(filepath.Join(staging, dirName)) }()
	if err := snapshot.Publish(ctx, b, staging, dirName); err != nil {
		return nil, err
	}
	return idx, nil
}
