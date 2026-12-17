package canvas

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func TestR2Requests(t *testing.T) {
	var putCondition string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bucket/canvas/song/abc.mp4" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		switch r.Method {
		case "PUT":
			putCondition = r.Header.Get("If-None-Match")
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = io.WriteString(w, "<Error><Code>PreconditionFailed</Code></Error>")
		case "HEAD":
			w.Header().Set("ETag", `"etag"`)
			w.Header().Set("Content-Length", "3")
			w.Header().Set("x-amz-meta-canvas-title", "VHJhY2s")
		case "GET":
			if r.Header.Get("Range") != "bytes=0-2" {
				t.Errorf("range missing")
			}
			w.Header().Set("Content-Range", "bytes 0-2/10")
			w.Header().Set("Content-Length", "3")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "abc")
		}
	}))
	defer server.Close()
	cfg := aws.Config{Region: "auto", Credentials: credentials.NewStaticCredentialsProvider("key", "secret", ""),
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.BaseEndpoint = aws.String(server.URL); o.UsePathStyle = true })
	store := &r2Store{client: client, bucket: "bucket"}
	ctx := context.Background()
	key := "canvas/song/abc.mp4"
	if err := store.Put(ctx, key, []byte("abc"), nil, true, ""); err != errConflict || putCondition != "*" {
		t.Fatalf("conditional create: %v %q", err, putCondition)
	}
	head, err := store.Head(ctx, key)
	if err != nil || head.ETag != `"etag"` || head.Metadata["canvas-title"] != "VHJhY2s" {
		t.Fatalf("head: %+v %v", head, err)
	}
	obj, err := store.Get(ctx, key, "bytes=0-2", "")
	if err != nil {
		t.Fatal(err)
	}
	defer obj.Body.Close()
	body, err := io.ReadAll(obj.Body)
	if err != nil || string(body) != "abc" || obj.ContentRange != "bytes 0-2/10" {
		t.Fatalf("range: %+v %s %v", obj, body, err)
	}
}
