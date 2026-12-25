package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The examples from AWS's documentation of Signature Version 4 for S3.
func TestS3SignatureMatchesAWSExamples(t *testing.T) {
	c := &S3{Region: "us-east-1", KeyID: "AKIAIOSFODNN7EXAMPLE", Secret: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		now: func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) }}
	for _, ex := range []struct{ url, rng, want string }{
		{"https://examplebucket.s3.amazonaws.com/test.txt", "bytes=0-9", "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"},
		{"https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J", "", "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"},
	} {
		req, _ := http.NewRequest("GET", ex.url, nil)
		if ex.rng != "" {
			req.Header.Set("Range", ex.rng)
		}
		c.sign(req, emptySHA256)
		if got := req.Header.Get("Authorization"); !strings.HasSuffix(got, "Signature="+ex.want) {
			t.Errorf("%s:\n%s", ex.url, got)
		}
	}
}

// fakeS3 is a bucket in memory behind an http.RoundTripper, so tests never
// touch the network. It checks every request is signed and that each body
// matches the hash it was signed with.
type fakeS3 struct {
	mu      sync.Mutex
	bucket  string
	objects map[string][]byte
	uploads map[string]map[int][]byte
	page    int // list this many keys at a time
	fail    func(r *http.Request) *http.Response
	puts    int
	gets    int
	peak    int // the most the bucket ever held, uploads in progress included
}

// notePeak records how full the bucket is now, if that's the fullest yet.
func (f *fakeS3) notePeak() {
	n := 0
	for _, b := range f.objects {
		n += len(b)
	}
	for _, parts := range f.uploads {
		for _, b := range parts {
			n += len(b)
		}
	}
	f.peak = max(f.peak, n)
}

func newFakeS3(bucket string) *fakeS3 {
	return &fakeS3{bucket: bucket, objects: map[string][]byte{}, uploads: map[string]map[int][]byte{}, page: 1000}
}

func xmlResponse(code int, v any) *http.Response {
	b, _ := xml.Marshal(v)
	return &http.Response{StatusCode: code, Status: http.StatusText(code), Body: io.NopCloser(bytes.NewReader(b)), Header: http.Header{}, ContentLength: int64(len(b))}
}

func s3Fail(code int, c, msg string) *http.Response {
	return xmlResponse(code, struct {
		XMLName xml.Name `xml:"Error"`
		Code    string   `xml:"Code"`
		Message string   `xml:"Message"`
	}{Code: c, Message: msg})
}

func (f *fakeS3) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		if res := f.fail(r); res != nil {
			return res, nil
		}
	}
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=") || r.Header.Get("X-Amz-Date") == "" {
		return s3Fail(403, "AccessDenied", "unsigned"), nil
	}
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	sum := sha256.Sum256(body)
	if r.Header.Get("X-Amz-Content-Sha256") != hex.EncodeToString(sum[:]) {
		return s3Fail(400, "XAmzContentSHA256Mismatch", "the body doesn't match its hash"), nil
	}
	path, _ := url.PathUnescape(r.URL.EscapedPath())
	bucket, key, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if bucket != f.bucket {
		return s3Fail(404, "NoSuchBucket", "The specified bucket does not exist"), nil
	}
	q := r.URL.Query()
	switch {
	case r.Method == "GET" && key == "":
		var keys []string
		for k := range f.objects {
			if strings.HasPrefix(k, q.Get("prefix")) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		start := 0
		if tok := q.Get("continuation-token"); tok != "" {
			start, _ = strconv.Atoi(tok)
		}
		type obj struct {
			Key  string `xml:"Key"`
			Size int64  `xml:"Size"`
		}
		res := struct {
			XMLName   xml.Name `xml:"ListBucketResult"`
			Contents  []obj    `xml:"Contents"`
			Truncated bool     `xml:"IsTruncated"`
			Next      string   `xml:"NextContinuationToken,omitempty"`
		}{}
		end := min(start+f.page, len(keys))
		for _, k := range keys[start:end] {
			res.Contents = append(res.Contents, obj{k, int64(len(f.objects[k]))})
		}
		if end < len(keys) {
			res.Truncated, res.Next = true, strconv.Itoa(end)
		}
		return xmlResponse(200, res), nil
	case r.Method == "PUT" && q.Get("uploadId") != "":
		parts := f.uploads[q.Get("uploadId")]
		if parts == nil {
			return s3Fail(404, "NoSuchUpload", ""), nil
		}
		n, _ := strconv.Atoi(q.Get("partNumber"))
		parts[n] = body
		f.notePeak()
		res := xmlResponse(200, struct{}{})
		res.Header.Set("ETag", fmt.Sprintf(`"etag-%d"`, n))
		return res, nil
	case r.Method == "PUT":
		f.objects[key] = body
		f.puts++
		f.notePeak()
		return xmlResponse(200, struct{}{}), nil
	case r.Method == "POST" && q.Has("uploads"):
		id := fmt.Sprintf("up%d", len(f.uploads)+1)
		f.uploads[id] = map[int][]byte{}
		return xmlResponse(200, struct {
			XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
			UploadID string   `xml:"UploadId"`
		}{UploadID: id}), nil
	case r.Method == "POST" && q.Get("uploadId") != "":
		parts := f.uploads[q.Get("uploadId")]
		var done struct {
			Parts []struct {
				Number int    `xml:"PartNumber"`
				ETag   string `xml:"ETag"`
			} `xml:"Part"`
		}
		xml.Unmarshal(body, &done)
		var all []byte
		for i, p := range done.Parts {
			if p.Number != i+1 || p.ETag != fmt.Sprintf(`"etag-%d"`, p.Number) {
				return s3Fail(400, "InvalidPart", ""), nil
			}
			all = append(all, parts[p.Number]...)
		}
		f.objects[key] = all
		f.puts++
		f.notePeak()
		delete(f.uploads, q.Get("uploadId"))
		return xmlResponse(200, struct{}{}), nil
	case r.Method == "DELETE" && q.Get("uploadId") != "":
		delete(f.uploads, q.Get("uploadId"))
		return &http.Response{StatusCode: 204, Body: http.NoBody, Header: http.Header{}}, nil
	case r.Method == "DELETE":
		delete(f.objects, key)
		return &http.Response{StatusCode: 204, Body: http.NoBody, Header: http.Header{}}, nil
	case r.Method == "GET":
		f.gets++
		b, ok := f.objects[key]
		if !ok {
			return s3Fail(404, "NoSuchKey", "The specified key does not exist."), nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b)), Header: http.Header{}, ContentLength: int64(len(b))}, nil
	}
	return s3Fail(400, "NotImplemented", r.Method), nil
}

func testS3(f *fakeS3) *S3 {
	return &S3{Endpoint: "https://s3.example.com", Region: "us-west-004", Bucket: f.bucket, KeyID: "keyid123", Secret: "secret123456",
		client: &http.Client{Transport: f}}
}

func TestS3PutListGetDelete(t *testing.T) {
	old := s3PartSize
	s3PartSize = 1024
	t.Cleanup(func() { s3PartSize = old })
	f := newFakeS3("worlds")
	f.page = 2
	c := testS3(f)
	ctx := context.Background()

	small := []byte("hello")
	big := bytes.Repeat([]byte("0123456789abcdef"), 230) // 3680 bytes: 4 parts
	var heard []int64
	for key, data := range map[string][]byte{"BasaltOS Backups/a b/small.bin": small, "BasaltOS Backups/a b/big+1.bin": big} {
		if err := c.Put(ctx, key, bytes.NewReader(data), int64(len(data)), func(n int64) { heard = append(heard, n) }); err != nil {
			t.Fatalf("%s: %v", key, err)
		}
	}
	if !bytes.Equal(f.objects["BasaltOS Backups/a b/big+1.bin"], big) || !bytes.Equal(f.objects["BasaltOS Backups/a b/small.bin"], small) {
		t.Fatal("stored objects differ from what was sent")
	}
	if len(f.uploads) != 0 {
		t.Error("a multipart upload was left open")
	}
	if heard[len(heard)-1] != int64(len(big)) && heard[len(heard)-1] != int64(len(small)) {
		t.Errorf("progress: %v", heard)
	}
	c.Put(ctx, "other/x", bytes.NewReader(small), 5, nil)
	c.Put(ctx, "BasaltOS Backups/a b/third", bytes.NewReader(small), 5, nil)
	list, err := c.List(ctx, "BasaltOS Backups/")
	if err != nil || len(list) != 3 {
		t.Fatalf("list across pages: %v %v", list, err)
	}
	r, n, err := c.Get(ctx, "BasaltOS Backups/a b/big+1.bin")
	if err != nil || n != int64(len(big)) {
		t.Fatal(err, n)
	}
	got, _ := io.ReadAll(r)
	r.Close()
	if !bytes.Equal(got, big) {
		t.Error("get returned something else")
	}
	if err := c.Delete(ctx, "BasaltOS Backups/a b/small.bin"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Get(ctx, "BasaltOS Backups/a b/small.bin"); !notFound(err) {
		t.Errorf("deleted object: %v", err)
	}
}

func TestS3MultipartFailureIsAborted(t *testing.T) {
	old := s3PartSize
	s3PartSize = 1024
	t.Cleanup(func() { s3PartSize = old })
	f := newFakeS3("worlds")
	f.fail = func(r *http.Request) *http.Response {
		if r.URL.Query().Get("partNumber") == "2" {
			return s3Fail(403, "AccessDenied", "no")
		}
		return nil
	}
	c := testS3(f)
	err := c.Put(context.Background(), "k", bytes.NewReader(make([]byte, 3000)), 3000, nil)
	if err == nil || !strings.Contains(err.Error(), "isn't allowed") {
		t.Errorf("err %v", err)
	}
	if len(f.uploads) != 0 {
		t.Error("the failed upload wasn't aborted, so its parts would cost storage")
	}
	if _, ok := f.objects["k"]; ok {
		t.Error("a half upload became an object")
	}
}

func TestS3Errors(t *testing.T) {
	f := newFakeS3("worlds")
	c := testS3(f)
	c.Bucket = "missing"
	if _, err := c.List(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "no bucket by that name") {
		t.Errorf("missing bucket: %v", err)
	}
	f.fail = func(*http.Request) *http.Response { return s3Fail(403, "InvalidAccessKeyId", "x") }
	if _, err := c.List(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "didn't accept the key") {
		t.Errorf("bad key: %v", err)
	}
	for _, bad := range []S3{
		{Endpoint: "http://s3.example.com", Region: "us", Bucket: "worlds", KeyID: "keyid", Secret: "secret123"},
		{Endpoint: "https://s3.example.com/path", Region: "us", Bucket: "worlds", KeyID: "keyid", Secret: "secret123"},
		{Endpoint: "https://user:pw@s3.example.com", Region: "us", Bucket: "worlds", KeyID: "keyid", Secret: "secret123"},
		{Endpoint: "https://s3.example.com", Region: "us", Bucket: "Worlds", KeyID: "keyid", Secret: "secret123"},
		{Endpoint: "https://s3.example.com", Region: "us east", Bucket: "worlds", KeyID: "keyid", Secret: "secret123"},
		{Endpoint: "https://s3.example.com", Region: "us", Bucket: "worlds", KeyID: "key id", Secret: "secret123"},
		{Endpoint: "https://s3.example.com", Region: "us", Bucket: "worlds", KeyID: "keyid", Secret: "short"},
	} {
		if err := checkS3(&bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	good := S3{Endpoint: " https://abc123.r2.cloudflarestorage.com/ ", Region: "auto", Bucket: "my-worlds", KeyID: "abcd1234", Secret: "secret123456"}
	if err := checkS3(&good); err != nil || good.Endpoint != "https://abc123.r2.cloudflarestorage.com" {
		t.Errorf("good settings: %v %q", err, good.Endpoint)
	}
}

func TestStorageAddress(t *testing.T) {
	for addr, ok := range map[string]bool{
		"203.0.113.7:443":       true,
		"192.168.1.20:443":      true, // storage run at home
		"[2001:db8::1]:443":     true,
		"127.0.0.1:443":         false,
		"[::1]:443":             false,
		"0.0.0.0:443":           false,
		"169.254.169.254:80":    false,
		"[fe80::1]:443":         false,
		"[::ffff:127.0.0.1]:80": false,
	} {
		if err := storageAddress(addr); (err == nil) != ok {
			t.Errorf("%s: got %v, want allowed=%v", addr, err, ok)
		}
	}
}
