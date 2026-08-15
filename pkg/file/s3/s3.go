package s3

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/s3"
)

// BucketLayout controls how a logical file path is mapped to S3.
type BucketLayout string

const (
	// PerBucketLayout preserves the legacy /bucket/key layout.
	PerBucketLayout BucketLayout = "per_bucket"
	// SharedBucketPrefixLayout stores /bucket/key as key bucket/key in one bucket.
	SharedBucketPrefixLayout BucketLayout = "shared_bucket_prefix"
)

// S3FileClientOptions configures an S3-compatible file client.
type S3FileClientOptions struct {
	AccessKey        string
	SecretKey        string
	Region           string
	Endpoint         string
	DisableSSL       bool
	ForcePathStyle   bool
	Layout           BucketLayout
	PhysicalBucket   string
	AutoCreateBucket bool
}

// S3Client implements file.File operations for S3-compatible object stores.
type S3Client struct {
	AccessKey        string           `json:"access_key"`
	SecretKey        string           `json:"secret_key"`
	EndPoint         string           `json:"end_point"`
	DisableSsl       bool             `json:"disable_ssl"`
	Region           string           `json:"region"`
	Layout           BucketLayout     `json:"layout"`
	PhysicalBucket   string           `json:"physical_bucket"`
	AutoCreateBucket bool             `json:"auto_create_bucket"`
	Session          *session.Session `json:"session"`
}

const defaultRegion = "us-east-1"

// NewS3FileClient preserves the legacy per-bucket behavior used by MinIO.
func NewS3FileClient(accessKey, secretKey, region, endpoint string, disableSSL bool) (*S3Client, error) {
	return NewS3FileClientWithOptions(S3FileClientOptions{
		AccessKey:        accessKey,
		SecretKey:        secretKey,
		Region:           region,
		Endpoint:         endpoint,
		DisableSSL:       disableSSL,
		ForcePathStyle:   true,
		Layout:           PerBucketLayout,
		AutoCreateBucket: true,
	})
}

// NewS3FileClientWithOptions creates an explicitly configured S3-compatible client.
func NewS3FileClientWithOptions(options S3FileClientOptions) (*S3Client, error) {
	if strings.TrimSpace(options.Endpoint) == "" {
		return nil, fmt.Errorf("s3 endpoint is required")
	}
	if options.Region == "" {
		options.Region = defaultRegion
	}
	if options.Layout == "" {
		options.Layout = PerBucketLayout
	}
	if options.Layout != PerBucketLayout && options.Layout != SharedBucketPrefixLayout {
		return nil, fmt.Errorf("unsupported s3 bucket layout %q", options.Layout)
	}
	if options.Layout == SharedBucketPrefixLayout && strings.TrimSpace(options.PhysicalBucket) == "" {
		return nil, fmt.Errorf("physical bucket is required for shared bucket layout")
	}

	sess, err := session.NewSession(&aws.Config{
		Credentials:      credentials.NewStaticCredentials(options.AccessKey, options.SecretKey, ""),
		Endpoint:         aws.String(options.Endpoint),
		Region:           aws.String(options.Region),
		DisableSSL:       aws.Bool(options.DisableSSL),
		S3ForcePathStyle: aws.Bool(options.ForcePathStyle),
	})
	if err != nil {
		return nil, fmt.Errorf("create s3 session: %w", err)
	}

	return &S3Client{
		AccessKey:        options.AccessKey,
		SecretKey:        options.SecretKey,
		EndPoint:         options.Endpoint,
		DisableSsl:       options.DisableSSL,
		Region:           options.Region,
		Layout:           options.Layout,
		PhysicalBucket:   options.PhysicalBucket,
		AutoCreateBucket: options.AutoCreateBucket,
		Session:          sess,
	}, nil
}

type objectLocation struct {
	bucket string
	key    string
}

func splitBucketNameAndFileName(fullPathFileName string) (string, string, error) {
	if fullPathFileName == "" || !strings.HasPrefix(fullPathFileName, "/") {
		return "", "", fmt.Errorf("file path %q must start with /", fullPathFileName)
	}
	parts := strings.SplitN(strings.TrimPrefix(fullPathFileName, "/"), "/", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || parts[1] == "" {
		return "", "", fmt.Errorf("file path %q must be /<bucket>/<key>", fullPathFileName)
	}
	return parts[0], parts[1], nil
}

func (s *S3Client) resolvePath(fileName string) (objectLocation, error) {
	logicalBucket, key, err := splitBucketNameAndFileName(fileName)
	if err != nil {
		return objectLocation{}, err
	}
	if s.Layout != SharedBucketPrefixLayout {
		return objectLocation{bucket: logicalBucket, key: key}, nil
	}
	if strings.TrimSpace(s.PhysicalBucket) == "" {
		return objectLocation{}, fmt.Errorf("physical bucket is required for shared bucket layout")
	}
	return objectLocation{
		bucket: s.PhysicalBucket,
		key:    logicalBucket + "/" + key,
	}, nil
}

func (s *S3Client) resolveLogicalPrefix(logicalBucket, prefix string) (string, string, error) {
	if strings.TrimSpace(logicalBucket) == "" {
		return "", "", fmt.Errorf("logical bucket is required")
	}
	prefix = strings.TrimLeft(prefix, "/")
	if s.Layout == SharedBucketPrefixLayout {
		if strings.TrimSpace(s.PhysicalBucket) == "" {
			return "", "", fmt.Errorf("physical bucket is required for shared bucket layout")
		}
		return s.PhysicalBucket, logicalBucket + "/" + prefix, nil
	}
	return logicalBucket, prefix, nil
}

func (s *S3Client) logicalKey(physicalKey, logicalBucket string) (string, error) {
	if s.Layout != SharedBucketPrefixLayout {
		return physicalKey, nil
	}
	prefix := logicalBucket + "/"
	if !strings.HasPrefix(physicalKey, prefix) {
		return "", fmt.Errorf("object key %q is outside logical bucket %q", physicalKey, logicalBucket)
	}
	return strings.TrimPrefix(physicalKey, prefix), nil
}

func (s *S3Client) ensureBucket(ctx context.Context, svc *s3.S3, bucket, fileName string) error {
	_, err := svc.HeadBucketWithContext(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket)})
	if err == nil {
		return nil
	}
	if !isMissingBucketError(err) {
		return fmt.Errorf("check bucket %s for %s: %w", bucket, fileName, err)
	}
	if !s.AutoCreateBucket {
		return fmt.Errorf("bucket %s does not exist for %s", bucket, fileName)
	}
	if _, err := svc.CreateBucketWithContext(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		return fmt.Errorf("create bucket %s for %s: %w", bucket, fileName, err)
	}
	return nil
}

// HealthCheck verifies access to the configured physical bucket.
func (s *S3Client) HealthCheck(ctx context.Context) error {
	bucket := s.PhysicalBucket
	if s.Layout == PerBucketLayout {
		return fmt.Errorf("health check requires a physical bucket in shared bucket mode")
	}
	if bucket == "" {
		return fmt.Errorf("physical bucket is empty")
	}
	_, err := s3.New(s.Session).HeadBucketWithContext(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket)})
	if err != nil {
		return fmt.Errorf("health check bucket %s: %w", bucket, err)
	}
	return nil
}

// Upload stores reader at the logical file path.
func (s *S3Client) Upload(ctx context.Context, fileName string, reader io.ReadSeekCloser) error {
	if reader == nil {
		return fmt.Errorf("upload %s: reader is nil", fileName)
	}
	defer func() {
		if closeErr := reader.Close(); closeErr != nil {
			slog.Default().Error("s3 upload reader close failed", "logical_path", fileName, "error", closeErr)
		}
	}()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("upload %s: %w", fileName, err)
	}
	location, err := s.resolvePath(fileName)
	if err != nil {
		return fmt.Errorf("upload %s: %w", fileName, err)
	}
	svc := s3.New(s.Session)
	if err := s.ensureBucket(ctx, svc, location.bucket, fileName); err != nil {
		return err
	}
	slog.Default().Info("s3 upload", "logical_path", fileName, "physical_bucket", location.bucket, "physical_key", location.key)
	_, err = svc.PutObjectWithContext(ctx, &s3.PutObjectInput{
		Bucket: aws.String(location.bucket),
		Key:    aws.String(location.key),
		Body:   reader,
	})
	if err != nil {
		return fmt.Errorf("upload %s to %s/%s: %w", fileName, location.bucket, location.key, err)
	}
	return nil
}

// Download reads the object at the logical file path.
func (s *S3Client) Download(ctx context.Context, fileName string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("download %s: %w", fileName, err)
	}
	location, err := s.resolvePath(fileName)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", fileName, err)
	}
	slog.Default().Info("s3 download", "logical_path", fileName, "physical_bucket", location.bucket, "physical_key", location.key)
	object, err := s3.New(s.Session).GetObjectWithContext(ctx, &s3.GetObjectInput{
		Bucket: aws.String(location.bucket),
		Key:    aws.String(location.key),
	})
	if err != nil {
		return nil, fmt.Errorf("download %s from %s/%s: %w", fileName, location.bucket, location.key, err)
	}
	return object.Body, nil
}

// Delete removes the object at the logical file path.
func (s *S3Client) Delete(ctx context.Context, fileName string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("delete %s: %w", fileName, err)
	}
	location, err := s.resolvePath(fileName)
	if err != nil {
		return fmt.Errorf("delete %s: %w", fileName, err)
	}
	slog.Default().Info("s3 delete", "logical_path", fileName, "physical_bucket", location.bucket, "physical_key", location.key)
	if _, err := s3.New(s.Session).DeleteObjectWithContext(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(location.bucket),
		Key:    aws.String(location.key),
	}); err != nil {
		return fmt.Errorf("delete %s from %s/%s: %w", fileName, location.bucket, location.key, err)
	}
	return nil
}

// ListObjects lists keys relative to a logical bucket prefix.
func (s *S3Client) ListObjects(ctx context.Context, logicalBucket, prefix, token string) ([]string, string, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", false, fmt.Errorf("list objects %s/%s: %w", logicalBucket, prefix, err)
	}
	bucket, physicalPrefix, err := s.resolveLogicalPrefix(logicalBucket, prefix)
	if err != nil {
		return nil, "", false, err
	}
	input := &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(physicalPrefix),
	}
	if token != "" {
		input.ContinuationToken = aws.String(token)
	}
	out, err := s3.New(s.Session).ListObjectsV2WithContext(ctx, input)
	if err != nil {
		return nil, "", false, fmt.Errorf("list objects %s/%s: %w", logicalBucket, prefix, err)
	}
	keys := make([]string, 0, len(out.Contents))
	for _, item := range out.Contents {
		if item.Key == nil {
			continue
		}
		key, err := s.logicalKey(*item.Key, logicalBucket)
		if err != nil {
			return nil, "", false, err
		}
		keys = append(keys, key)
	}
	next := ""
	if out.NextContinuationToken != nil {
		next = *out.NextContinuationToken
	}
	return keys, next, aws.BoolValue(out.IsTruncated), nil
}

// DeleteObjects removes logical keys in batches of at most 1000 objects.
func (s *S3Client) DeleteObjects(ctx context.Context, logicalBucket string, keys []string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("delete objects from %s: %w", logicalBucket, err)
	}
	if strings.TrimSpace(logicalBucket) == "" {
		return fmt.Errorf("logical bucket is required")
	}
	bucket, _, err := s.resolveLogicalPrefix(logicalBucket, "")
	if err != nil {
		return err
	}
	for start := 0; start < len(keys); start += 1000 {
		end := start + 1000
		if end > len(keys) {
			end = len(keys)
		}
		objects := make([]*s3.ObjectIdentifier, 0, end-start)
		for _, key := range keys[start:end] {
			if strings.TrimSpace(key) == "" {
				return fmt.Errorf("logical bucket %s contains an empty object key", logicalBucket)
			}
			physicalKey := key
			if s.Layout == SharedBucketPrefixLayout {
				physicalKey = logicalBucket + "/" + strings.TrimLeft(key, "/")
			}
			objects = append(objects, &s3.ObjectIdentifier{Key: aws.String(physicalKey)})
		}
		if _, err := s3.New(s.Session).DeleteObjectsWithContext(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(bucket),
			Delete: &s3.Delete{Objects: objects, Quiet: aws.Bool(true)},
		}); err != nil {
			return fmt.Errorf("delete objects from %s/%s: %w", logicalBucket, keys[start], err)
		}
	}
	return nil
}

func isMissingBucketError(err error) bool {
	if err == nil {
		return false
	}
	if awsErr, ok := err.(awserr.Error); ok {
		switch awsErr.Code() {
		case s3.ErrCodeNoSuchBucket, "NotFound", "NoSuchKey":
			return true
		}
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "nosuchbucket") ||
		strings.Contains(message, "specified bucket does not exist") ||
		strings.Contains(message, "not found")
}
