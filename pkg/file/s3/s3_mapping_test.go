package s3

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSplitBucketNameAndFileName(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		wantBucket string
		wantKey    string
		wantErr    bool
	}{
		{name: "nested key", path: "/default/a/b.xlsx", wantBucket: "default", wantKey: "a/b.xlsx"},
		{name: "unicode key", path: "/testreportassets/EQ_BILL/中文.png", wantBucket: "testreportassets", wantKey: "EQ_BILL/中文.png"},
		{name: "missing leading slash", path: "default/a.xlsx", wantErr: true},
		{name: "missing key", path: "/default/", wantErr: true},
		{name: "missing bucket", path: "//a.xlsx", wantErr: true},
		{name: "missing separator", path: "/default", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bucket, key, err := splitBucketNameAndFileName(tt.path)
			if (err != nil) != tt.wantErr {
				t.Fatalf("splitBucketNameAndFileName(%q) error = %v, wantErr %v", tt.path, err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if bucket != tt.wantBucket || key != tt.wantKey {
				t.Fatalf("splitBucketNameAndFileName(%q) = %q, %q, want %q, %q", tt.path, bucket, key, tt.wantBucket, tt.wantKey)
			}
		})
	}
}

func TestResolvePathSharedBucketPrefix(t *testing.T) {
	client := &S3Client{
		Layout:         SharedBucketPrefixLayout,
		PhysicalBucket: "mmppro",
	}

	tests := []struct {
		path       string
		wantBucket string
		wantKey    string
	}{
		{path: "/default/a.xlsx", wantBucket: "mmppro", wantKey: "default/a.xlsx"},
		{path: "/testreportassets/EQ_BILL/0_0.png", wantBucket: "mmppro", wantKey: "testreportassets/EQ_BILL/0_0.png"},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			got, err := client.resolvePath(tt.path)
			if err != nil {
				t.Fatalf("resolvePath(%q) error: %v", tt.path, err)
			}
			if got.bucket != tt.wantBucket || got.key != tt.wantKey {
				t.Fatalf("resolvePath(%q) = %q/%q, want %q/%q", tt.path, got.bucket, got.key, tt.wantBucket, tt.wantKey)
			}
		})
	}
}

func TestResolvePathPerBucketPreservesLegacyLayout(t *testing.T) {
	client := &S3Client{Layout: PerBucketLayout}
	got, err := client.resolvePath("/default/a.xlsx")
	if err != nil {
		t.Fatalf("resolvePath returned error: %v", err)
	}
	if got.bucket != "default" || got.key != "a.xlsx" {
		t.Fatalf("resolvePath = %q/%q, want default/a.xlsx", got.bucket, got.key)
	}
}

func TestNewS3FileClientWithOptionsValidatesSharedBucket(t *testing.T) {
	_, err := NewS3FileClientWithOptions(S3FileClientOptions{
		Endpoint: "https://oss-cn-shanghai-internal.aliyuncs.com",
		Layout:   SharedBucketPrefixLayout,
	})
	if err == nil {
		t.Fatal("expected missing physical bucket error")
	}
}

func TestSharedBucketUploadUsesPhysicalBucketAndPrefixedKey(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client, err := NewS3FileClientWithOptions(S3FileClientOptions{
		AccessKey:        "access",
		SecretKey:        "secret",
		Endpoint:         server.URL,
		Region:           "cn-shanghai",
		ForcePathStyle:   true,
		Layout:           SharedBucketPrefixLayout,
		PhysicalBucket:   "mmppro",
		AutoCreateBucket: false,
	})
	if err != nil {
		t.Fatalf("create client: %v", err)
	}

	reader := &readSeekCloser{Reader: strings.NewReader("payload")}
	if err := client.Upload(context.Background(), "/default/a.xlsx", reader); err != nil {
		t.Fatalf("upload: %v", err)
	}
	want := []string{"HEAD /mmppro", "PUT /mmppro/default/a.xlsx"}
	if strings.Join(requests, "|") != strings.Join(want, "|") {
		t.Fatalf("requests = %v, want %v", requests, want)
	}
}

func TestSharedBucketListAndDeleteUsePhysicalPrefix(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read %s body: %v", r.Method, err)
		}
		requests = append(requests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery+" "+string(body))
		w.Header().Set("Content-Type", "application/xml")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><IsTruncated>false</IsTruncated><Contents><Key>testreportassets/EQ_BILL/0_0.png</Key></Contents></ListBucketResult>`)
			return
		}
		_, _ = io.WriteString(w, `<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></DeleteResult>`)
	}))
	defer server.Close()

	client, err := NewS3FileClientWithOptions(S3FileClientOptions{
		AccessKey:      "access",
		SecretKey:      "secret",
		Endpoint:       server.URL,
		Region:         "cn-shanghai",
		ForcePathStyle: true,
		Layout:         SharedBucketPrefixLayout,
		PhysicalBucket: "mmppro",
	})
	if err != nil {
		t.Fatalf("create client: %v", err)
	}

	keys, next, truncated, err := client.ListObjects(context.Background(), "testreportassets", "EQ_BILL/", "")
	if err != nil {
		t.Fatalf("list objects: %v", err)
	}
	if next != "" || truncated || strings.Join(keys, "|") != "EQ_BILL/0_0.png" {
		t.Fatalf("list result = keys %v, next %q, truncated %v", keys, next, truncated)
	}
	if err := client.DeleteObjects(context.Background(), "testreportassets", keys); err != nil {
		t.Fatalf("delete objects: %v", err)
	}
	if len(requests) != 2 {
		t.Fatalf("requests = %v, want list and delete", requests)
	}
	if !strings.Contains(requests[0], "GET /mmppro?") || !strings.Contains(requests[0], "prefix=testreportassets%2FEQ_BILL%2F") {
		t.Fatalf("list request = %q", requests[0])
	}
	if !strings.Contains(requests[1], "POST /mmppro?") || !strings.Contains(requests[1], "<Key>testreportassets/EQ_BILL/0_0.png</Key>") {
		t.Fatalf("delete request = %q", requests[1])
	}
}

type readSeekCloser struct {
	*strings.Reader
}

func (r *readSeekCloser) Close() error { return nil }

var _ io.ReadSeekCloser = (*readSeekCloser)(nil)
