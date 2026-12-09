package backup

import (
	"context"
	"fmt"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"gocloud.dev/blob"
	"gocloud.dev/blob/fileblob"
	"gocloud.dev/blob/s3blob"
)

// Open opens the target as a bucket (gocloud.dev/blob), rooted at the
// target's prefix. Snapshots go under snapshot.Prefix inside it. The caller
// closes the bucket.
func Open(ctx context.Context, t Target, creds Credentials) (*blob.Bucket, error) {
	if err := t.validate(creds); err != nil {
		return nil, err
	}
	if t.Kind == KindFile {
		return openFile(t.Path)
	}
	return openS3(ctx, t, creds)
}

func openFile(dir string) (*blob.Bucket, error) {
	// The directory may be a mounted disk: temporary files go next to the
	// object (os.Rename cannot cross mounts), directories are private, and no
	// .attrs sidecar files are written.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("backup directory: %w", err)
	}
	return fileblob.OpenBucket(dir, &fileblob.Options{
		DirFileMode: 0o700,
		NoTempDir:   true,
		Metadata:    fileblob.MetadataDontWrite,
	})
}

// openS3 builds the client by hand instead of config.LoadDefaultConfig, so
// nothing is read from the environment, ~/.aws or an instance role: the
// only key is the one in git2.yaml.
func openS3(ctx context.Context, t Target, creds Credentials) (*blob.Bucket, error) {
	cfg := aws.Config{
		Region:      t.Region,
		Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(creds.AccessKeyID, creds.SecretAccessKey, "")),
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if t.Endpoint != "" {
			o.BaseEndpoint = aws.String(t.Endpoint)
		}
		o.UsePathStyle = t.PathStyle
	})
	opts := &s3blob.Options{}
	if t.Endpoint != "" {
		// Many S3-compatible servers reject the SDK's default request
		// checksums (aws-sdk-go-v2 discussion 2960); send them only where
		// the API requires them.
		opts.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
	}
	b, err := s3blob.OpenBucket(ctx, client, t.Bucket, opts)
	if err != nil {
		return nil, err
	}
	if t.Prefix != "" {
		b = blob.PrefixedBucket(b, t.Prefix)
	}
	return b, nil
}
