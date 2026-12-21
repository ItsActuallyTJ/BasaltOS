package main

// A small S3 client: just what cloud backups need, written against the
// standard library so the image builds without fetching modules. It speaks
// to any S3-compatible storage (Backblaze B2, Cloudflare R2, Wasabi, AWS,
// MinIO) with path-style addresses, which all of them accept.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// S3 uploads in parts of this size: big enough for few requests, small
// enough that a failed part is cheap to send again. 10,000 parts, S3's
// limit, is over 600 GB.
var s3PartSize int64 = 64 << 20

type S3 struct {
	Endpoint string // https://host[:port], no path
	Region   string
	Bucket   string
	KeyID    string
	Secret   string
	client   *http.Client
	now      func() time.Time
}

type s3Object struct {
	Key          string    `xml:"Key"`
	Size         int64     `xml:"Size"`
	LastModified time.Time `xml:"LastModified"`
}

// s3Error is what the storage said went wrong.
type s3Error struct {
	Status  int
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

func (e *s3Error) Error() string {
	switch {
	case e.Code == "NoSuchBucket":
		return "the storage has no bucket by that name"
	case e.Code == "InvalidAccessKeyId" || e.Code == "SignatureDoesNotMatch" || e.Status == 401:
		return "the storage didn't accept the key ID and secret"
	case e.Code == "AccessDenied" || e.Status == 403:
		return "the key isn't allowed to use that bucket"
	case e.Message != "":
		return "the storage said: " + clipText(e.Message, 200)
	case e.Code != "":
		return "the storage said: " + clipText(e.Code, 80)
	}
	return fmt.Sprintf("the storage answered %d %s", e.Status, http.StatusText(e.Status))
}

func notFound(err error) bool {
	var e *s3Error
	return errors.As(err, &e) && (e.Status == 404 || e.Code == "NoSuchKey")
}

var (
	bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	regionName = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
	keyIDText  = regexp.MustCompile(`^[A-Za-z0-9+/=._-]{4,128}$`)
)

// checkS3 makes sure the settings are usable before anything is sent.
func checkS3(c *S3) error {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(c.Endpoint), "/"))
	switch {
	case err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "":
		return errors.New("The endpoint should look like https://s3.us-west-004.backblazeb2.com, with nothing after the name.")
	case !bucketName.MatchString(c.Bucket):
		return errors.New("Bucket names are 3 to 63 lowercase letters, numbers, dots and dashes.")
	case !regionName.MatchString(c.Region):
		return errors.New("Type the region your storage shows, such as us-west-004, or auto for Cloudflare R2.")
	case !keyIDText.MatchString(c.KeyID):
		return errors.New("That key ID doesn't look right. Copy it again from your storage's website.")
	case len(c.Secret) < 8 || len(c.Secret) > 256 || strings.ContainsAny(c.Secret, " \t\r\n"):
		return errors.New("That secret doesn't look right. Copy it again from your storage's website.")
	}
	c.Endpoint = u.Scheme + "://" + u.Host
	return nil
}

// cloudClient talks to the person's storage. It has no overall time limit,
// since a 64 MB part can take minutes on a slow upload, but it gives up on
// a server that won't answer. The endpoint is typed by the person, so it may
// not reach this machine itself or the link-local range, where cloud
// metadata services and other machines' setup pages live. The check runs
// on the address actually dialled, after DNS, so a name can't be pointed
// there later. Private networks stay allowed for storage run at home.
var cloudClient = &http.Client{Transport: &http.Transport{
	DialContext: (&net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   func(_, address string, _ syscall.RawConn) error { return storageAddress(address) },
	}).DialContext,
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          4,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   30 * time.Second,
	ResponseHeaderTimeout: 5 * time.Minute,
}}

func storageAddress(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return err
	}
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return errors.New("that address is this machine or a link-local one, not storage")
	}
	return nil
}

// s3Escape encodes a path or query part the way AWS's signature expects:
// everything but letters, digits and -_.~ is escaped, and / too unless it
// separates path segments.
func s3Escape(s string, path bool) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && path:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// canonQuery is the query string as signed, which is also how it is sent, so
// a space is %20 both times.
func canonQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var query []string
	for _, k := range keys {
		vs := append([]string{}, q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			query = append(query, s3Escape(k, false)+"="+s3Escape(v, false))
		}
	}
	return strings.Join(query, "&")
}

func hmacSHA256(key []byte, s string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(s))
	return m.Sum(nil)
}

var emptySHA256 = hex.EncodeToString(sha256.New().Sum(nil))

// sign adds AWS Signature Version 4 to a request whose body hashes to
// payload.
func (c *S3) sign(req *http.Request, payload string) {
	t := time.Now().UTC()
	if c.now != nil {
		t = c.now().UTC()
	}
	amzDate, day := t.Format("20060102T150405Z"), t.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payload)

	var names []string
	values := map[string]string{"host": req.URL.Host}
	for k, v := range req.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-") || lk == "range" || lk == "content-type" || lk == "content-md5" {
			values[lk] = strings.Join(strings.Fields(strings.Join(v, ",")), " ")
		}
	}
	for k := range values {
		names = append(names, k)
	}
	sort.Strings(names)
	var headers strings.Builder
	for _, k := range names {
		headers.WriteString(k + ":" + values[k] + "\n")
	}
	signed := strings.Join(names, ";")

	canonical := strings.Join([]string{req.Method, req.URL.EscapedPath(), canonQuery(req.URL.Query()), headers.String(), signed, payload}, "\n")
	scope := day + "/" + c.Region + "/s3/aws4_request"
	sum := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	key := hmacSHA256(hmacSHA256(hmacSHA256(hmacSHA256([]byte("AWS4"+c.Secret), day), c.Region), "s3"), "aws4_request")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+c.KeyID+"/"+scope+
		", SignedHeaders="+signed+", Signature="+hex.EncodeToString(hmacSHA256(key, toSign)))
}

// request sends one signed request. body may be nil; payload is its SHA-256.
func (c *S3) request(ctx context.Context, method, key string, q url.Values, body io.Reader, size int64, payload string, hdr http.Header) (*http.Response, error) {
	u := c.Endpoint + "/" + s3Escape(c.Bucket, false)
	if key != "" {
		u += "/" + s3Escape(key, true)
	}
	if len(q) > 0 {
		u += "?" + canonQuery(q)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	// Keep the escaping exactly as signed.
	req.URL.RawPath = req.URL.EscapedPath()
	if body != nil {
		req.ContentLength = size
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	req.Header.Set("User-Agent", userAgent)
	if payload == "" {
		payload = emptySHA256
	}
	c.sign(req, payload)
	client := c.client
	if client == nil {
		client = cloudClient
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("couldn't reach the storage (%s)", strings.TrimPrefix(err.Error(), method+" "))
	}
	if res.StatusCode/100 != 2 {
		defer res.Body.Close()
		e := &s3Error{Status: res.StatusCode}
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		xml.Unmarshal(b, e)
		return nil, e
	}
	return res, nil
}

func drain(res *http.Response) {
	io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
	res.Body.Close()
}

// hashSection reads part of r once to sign it; it is read again to send.
func hashSection(r io.ReaderAt, off, n int64) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(r, off, n)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// List returns every object whose name starts with prefix.
func (c *S3) List(ctx context.Context, prefix string) ([]s3Object, error) {
	var out []s3Object
	token := ""
	for page := 0; page < 1000; page++ {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		res, err := c.request(ctx, "GET", "", q, nil, 0, "", nil)
		if err != nil {
			return nil, err
		}
		var r struct {
			Contents  []s3Object `xml:"Contents"`
			Truncated bool       `xml:"IsTruncated"`
			Next      string     `xml:"NextContinuationToken"`
		}
		err = xml.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(&r)
		drain(res)
		if err != nil {
			return nil, errors.New("the storage's list of files couldn't be read")
		}
		out = append(out, r.Contents...)
		if !r.Truncated || r.Next == "" {
			return out, nil
		}
		token = r.Next
	}
	return nil, errors.New("the storage's list of files never ended")
}

// Put uploads size bytes from r as one object, in parts if it is big.
// progress, if set, hears how much has been sent.
func (c *S3) Put(ctx context.Context, key string, r io.ReaderAt, size int64, progress func(int64)) error {
	if size <= s3PartSize {
		sum, err := hashSection(r, 0, size)
		if err != nil {
			return err
		}
		res, err := c.request(ctx, "PUT", key, nil, io.NewSectionReader(r, 0, size), size, sum, nil)
		if err != nil {
			return err
		}
		drain(res)
		if progress != nil {
			progress(size)
		}
		return nil
	}

	res, err := c.request(ctx, "POST", key, url.Values{"uploads": {""}}, nil, 0, "", nil)
	if err != nil {
		return err
	}
	var start struct {
		UploadID string `xml:"UploadId"`
	}
	err = xml.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&start)
	drain(res)
	if err != nil || start.UploadID == "" {
		return errors.New("the storage didn't start the upload")
	}
	abort := func() {
		// Parts of an unfinished upload cost storage until removed.
		actx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if res, err := c.request(actx, "DELETE", key, url.Values{"uploadId": {start.UploadID}}, nil, 0, "", nil); err == nil {
			drain(res)
		}
	}
	type part struct {
		Number int    `xml:"PartNumber"`
		ETag   string `xml:"ETag"`
	}
	var parts []part
	for off, n := int64(0), 1; off < size; off, n = off+s3PartSize, n+1 {
		length := min(s3PartSize, size-off)
		sum, err := hashSection(r, off, length)
		if err != nil {
			abort()
			return err
		}
		var res *http.Response
		for try := 0; ; try++ { // a dropped connection mid-part is worth one more go
			res, err = c.request(ctx, "PUT", key, url.Values{"partNumber": {strconv.Itoa(n)}, "uploadId": {start.UploadID}},
				io.NewSectionReader(r, off, length), length, sum, nil)
			var se *s3Error
			if err == nil || try == 2 || ctx.Err() != nil || errors.As(err, &se) && se.Status < 500 {
				break
			}
			time.Sleep(time.Duration(try+1) * 2 * time.Second)
		}
		if err != nil {
			abort()
			return err
		}
		etag := res.Header.Get("ETag")
		drain(res)
		if etag == "" {
			abort()
			return errors.New("the storage didn't confirm a part of the upload")
		}
		parts = append(parts, part{n, etag})
		if progress != nil {
			progress(off + length)
		}
	}
	body, _ := xml.Marshal(struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Parts   []part   `xml:"Part"`
	}{Parts: parts})
	sum := sha256.Sum256(body)
	res, err = c.request(ctx, "POST", key, url.Values{"uploadId": {start.UploadID}}, bytes.NewReader(body), int64(len(body)),
		hex.EncodeToString(sum[:]), http.Header{"Content-Type": {"application/xml"}})
	if err != nil {
		abort()
		return err
	}
	// S3 can answer 200 and still put an error in the body.
	b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	res.Body.Close()
	if bytes.Contains(b, []byte("<Error>")) {
		e := &s3Error{Status: 500}
		xml.Unmarshal(b, e)
		abort()
		return e
	}
	return nil
}

// Get opens an object for reading. The caller closes it.
func (c *S3) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	res, err := c.request(ctx, "GET", key, nil, nil, 0, "", nil)
	if err != nil {
		return nil, 0, err
	}
	return res.Body, res.ContentLength, nil
}

func (c *S3) Delete(ctx context.Context, key string) error {
	res, err := c.request(ctx, "DELETE", key, nil, nil, 0, "", nil)
	if err != nil {
		return err
	}
	drain(res)
	return nil
}
