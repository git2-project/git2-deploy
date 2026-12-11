package backup

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"gocloud.dev/blob"
	"gocloud.dev/blob/fileblob"
	"gocloud.dev/blob/s3blob"
)

const responseHeaderTimeout = time.Minute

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
	// A server that accepts the connection and never answers would hold
	// the nightly run forever: bound the wait for each response's headers.
	// Parts are 8 MiB, so a minute is generous.
	cfg.HTTPClient = awshttp.NewBuildableClient().WithTransportOptions(func(tr *http.Transport) {
		tr.ResponseHeaderTimeout = responseHeaderTimeout
	})
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if t.Endpoint != "" {
			o.BaseEndpoint = aws.String(t.Endpoint)
		}
		// Virtual-host style would send http://<bucket>.localhost to DNS or a
		// proxy, off this machine: plain http is always path style. The
		// scheme is read the way checkEndpoint reads it, so "HTTP://" counts.
		o.UsePathStyle = t.PathStyle || isPlainHTTP(t.Endpoint)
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
