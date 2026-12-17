package canvas

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

var (
	errMissing     = errors.New("canvas not found")
	errConflict    = errors.New("canvas changed")
	errNotModified = errors.New("canvas not modified")
	errRange       = errors.New("invalid range")
)

type object struct {
	ETag, ContentRange string
	Size               int64
	Modified           time.Time
	Metadata           map[string]string
	Body               io.ReadCloser
}

type page struct {
	Keys []string
	Next string
}

type store interface {
	Put(context.Context, string, []byte, map[string]string, bool, string) error
	Head(context.Context, string) (object, error)
	Get(context.Context, string, string, string) (object, error)
	List(context.Context, string, string, int32) (page, error)
}

type r2Store struct {
	client *s3.Client
	bucket string
}

func newR2Store() store {
	account := strings.TrimSpace(os.Getenv("CANVAS_R2_ACCOUNT_ID"))
	bucket := strings.TrimSpace(os.Getenv("CANVAS_R2_BUCKET"))
	key := strings.TrimSpace(os.Getenv("CANVAS_R2_ACCESS_KEY_ID"))
	secret := os.Getenv("CANVAS_R2_SECRET_ACCESS_KEY")
	if account == "" || bucket == "" || key == "" || secret == "" {
		return nil
	}
	// Account IDs are hex. Reject URL characters before constructing an endpoint.
	if len(account) != 32 || strings.Trim(account, "0123456789abcdefABCDEF") != "" {
		return nil
	}
	cfg := aws.Config{
		Region:                     "auto",
		Credentials:                credentials.NewStaticCredentialsProvider(key, secret, ""),
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(fmt.Sprintf("https://%s.r2.cloudflarestorage.com", account))
		o.UsePathStyle = true
	})
	return &r2Store{client: client, bucket: bucket}
}

func storageError(err error) error {
	if err == nil {
		return nil
	}
	var response *smithyhttp.ResponseError
	if errors.As(err, &response) {
		switch response.HTTPStatusCode() {
		case 404:
			return errMissing
		case 412, 409:
			return errConflict
		case 304:
			return errNotModified
		case 416:
			return errRange
		}
	}
	return err
}

func (s *r2Store) Put(ctx context.Context, key string, data []byte, metadata map[string]string, create bool, etag string) error {
	in := &s3.PutObjectInput{
		Bucket: aws.String(s.bucket), Key: aws.String(key), Body: bytes.NewReader(data),
		ContentType: aws.String("video/mp4"), Metadata: metadata,
	}
	if create {
		in.IfNoneMatch = aws.String("*")
	} else {
		in.IfMatch = aws.String(etag)
	}
	_, err := s.client.PutObject(ctx, in)
	return storageError(err)
}

func (s *r2Store) Head(ctx context.Context, key string) (object, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		return object{}, storageError(err)
	}
	return object{ETag: aws.ToString(out.ETag), Size: aws.ToInt64(out.ContentLength),
		Modified: aws.ToTime(out.LastModified), Metadata: out.Metadata}, nil
}

func (s *r2Store) Get(ctx context.Context, key, byteRange, noneMatch string) (object, error) {
	in := &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)}
	if byteRange != "" {
		in.Range = aws.String(byteRange)
	}
	if noneMatch != "" {
		in.IfNoneMatch = aws.String(noneMatch)
	}
	out, err := s.client.GetObject(ctx, in)
	if err != nil {
		return object{}, storageError(err)
	}
	return object{ETag: aws.ToString(out.ETag), Size: aws.ToInt64(out.ContentLength),
		Modified: aws.ToTime(out.LastModified), ContentRange: aws.ToString(out.ContentRange), Body: out.Body}, nil
}

func (s *r2Store) List(ctx context.Context, prefix, cursor string, limit int32) (page, error) {
	in := &s3.ListObjectsV2Input{Bucket: aws.String(s.bucket), Prefix: aws.String(prefix), MaxKeys: aws.Int32(limit)}
	if cursor != "" {
		in.ContinuationToken = aws.String(cursor)
	}
	out, err := s.client.ListObjectsV2(ctx, in)
	if err != nil {
		return page{}, storageError(err)
	}
	p := page{Next: aws.ToString(out.NextContinuationToken)}
	for _, entry := range out.Contents {
		p.Keys = append(p.Keys, aws.ToString(entry.Key))
	}
	return p, nil
}
