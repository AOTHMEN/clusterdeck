package backup

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Object is a stored snapshot.
type Object struct {
	Key  string    `json:"key"`
	Size int64     `json:"size"`
	Time time.Time `json:"time"`
}

// Store keeps the snapshots.
type Store interface {
	Put(ctx context.Context, key string, f *os.File, size int64, sha256hex string) error
	Get(ctx context.Context, key string) (io.ReadCloser, int64, error)
	List(ctx context.Context, prefix string) ([]Object, error)
	Delete(ctx context.Context, key string) error
	Describe() string
}

var ErrNotFound = errors.New("snapshot not found")

// ---------------- directory (a PersistentVolume mounted in the hub, or a local folder) ----------------

type DirStore struct{ Dir string }

func (d *DirStore) Describe() string { return "directory " + d.Dir }

func (d *DirStore) path(key string) (string, error) {
	p := filepath.Join(d.Dir, filepath.FromSlash(key))
	if !strings.HasPrefix(p, filepath.Clean(d.Dir)+string(filepath.Separator)) {
		return "", errors.New("invalid key")
	}
	return p, nil
}

func (d *DirStore) Put(_ context.Context, key string, f *os.File, _ int64, _ string) error {
	p, err := d.path(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := p + ".part"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		out.Close()
		return err
	}
	if _, err := io.Copy(out, f); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (d *DirStore) Get(_ context.Context, key string) (io.ReadCloser, int64, error) {
	p, err := d.path(key)
	if err != nil {
		return nil, 0, err
	}
	f, err := os.Open(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, ErrNotFound
	} else if err != nil {
		return nil, 0, err
	}
	st, _ := f.Stat()
	return f, st.Size(), nil
}

func (d *DirStore) List(_ context.Context, prefix string) ([]Object, error) {
	var out []Object
	root, err := d.path(prefix + "x")
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(root)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	} else if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".db") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, Object{Key: prefix + e.Name(), Size: info.Size(), Time: info.ModTime().UTC()})
	}
	return out, nil
}

func (d *DirStore) Delete(_ context.Context, key string) error {
	p, err := d.path(key)
	if err != nil {
		return err
	}
	if err := os.Remove(p); errors.Is(err, os.ErrNotExist) {
		return ErrNotFound
	} else {
		return err
	}
}

// ---------------- S3 (AWS S3 or any S3-compatible storage: MinIO, Ceph RGW, Scaleway, OVH…) ----------------

// S3Store talks to an S3 bucket with path-style URLs and AWS Signature Version 4.
type S3Store struct {
	Endpoint  string // https://s3.eu-west-3.amazonaws.com, http://minio.minio:9000…
	Region    string
	Bucket    string
	AccessKey string
	SecretKey string
	Client    *http.Client
	now       func() time.Time
}

func (s *S3Store) Describe() string { return "S3 bucket " + s.Bucket + " (" + hostOf(s.Endpoint) + ")" }

func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		return u.Host
	}
	return raw
}

func (s *S3Store) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	return &http.Client{Timeout: 30 * time.Minute}
}

const emptySHA = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// uriEncode: RFC 3986 encoding of a path or query component, '/' kept in paths.
func uriEncode(v string, path bool) string {
	var b strings.Builder
	for _, c := range []byte(v) {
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

func hmacSHA(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

// request builds a signed request. query: already decoded values.
func (s *S3Store) request(ctx context.Context, method, key string, query map[string]string, body io.Reader, size int64, payloadSHA string) (*http.Request, error) {
	base, err := url.Parse(strings.TrimSuffix(s.Endpoint, "/"))
	if err != nil {
		return nil, err
	}
	path := base.Path + "/" + s.Bucket
	if key != "" {
		path += "/" + key
	}
	keys := make([]string, 0, len(query))
	for k := range query {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var qs []string
	for _, k := range keys {
		qs = append(qs, uriEncode(k, false)+"="+uriEncode(query[k], false))
	}
	canonicalQuery := strings.Join(qs, "&")
	u := *base
	u.Path, u.RawPath, u.RawQuery = path, uriEncode(path, true), canonicalQuery
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.ContentLength = size
	}
	now := time.Now
	if s.now != nil {
		now = s.now
	}
	t := now().UTC()
	amzDate, day := t.Format("20060102T150405Z"), t.Format("20060102")
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadSHA)
	canonical := strings.Join([]string{method, uriEncode(path, true), canonicalQuery,
		"host:" + u.Host + "\nx-amz-content-sha256:" + payloadSHA + "\nx-amz-date:" + amzDate + "\n",
		"host;x-amz-content-sha256;x-amz-date", payloadSHA}, "\n")
	scope := day + "/" + s.Region + "/s3/aws4_request"
	h := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(h[:])
	k := hmacSHA([]byte("AWS4"+s.SecretKey), day)
	k = hmacSHA(k, s.Region)
	k = hmacSHA(k, "s3")
	k = hmacSHA(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA(k, toSign))
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=%s", s.AccessKey, scope, sig))
	return req, nil
}

func s3Error(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var e struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if xml.Unmarshal(b, &e) == nil && e.Code != "" {
		return fmt.Errorf("S3: %s: %s", e.Code, e.Message)
	}
	return fmt.Errorf("S3: %s", resp.Status)
}

func (s *S3Store) do(req *http.Request) (*http.Response, error) {
	resp, err := s.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("S3 %s unreachable: %w", hostOf(s.Endpoint), err)
	}
	return resp, nil
}

func (s *S3Store) Put(ctx context.Context, key string, f *os.File, size int64, sha256hex string) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	req, err := s.request(ctx, http.MethodPut, key, nil, f, size, sha256hex)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := s.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return s3Error(resp)
	}
	return nil
}

func (s *S3Store) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	req, err := s.request(ctx, http.MethodGet, key, nil, nil, 0, emptySHA)
	if err != nil {
		return nil, 0, err
	}
	resp, err := s.do(req)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil, 0, ErrNotFound
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, 0, s3Error(resp)
	}
	return resp.Body, resp.ContentLength, nil
}

func (s *S3Store) List(ctx context.Context, prefix string) ([]Object, error) {
	var out []Object
	token := ""
	for {
		q := map[string]string{"list-type": "2", "prefix": prefix}
		if token != "" {
			q["continuation-token"] = token
		}
		req, err := s.request(ctx, http.MethodGet, "", q, nil, 0, emptySHA)
		if err != nil {
			return nil, err
		}
		resp, err := s.do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode/100 != 2 {
			err := s3Error(resp)
			resp.Body.Close()
			return nil, err
		}
		var r struct {
			Contents []struct {
				Key          string    `xml:"Key"`
				Size         int64     `xml:"Size"`
				LastModified time.Time `xml:"LastModified"`
			} `xml:"Contents"`
			IsTruncated           bool   `xml:"IsTruncated"`
			NextContinuationToken string `xml:"NextContinuationToken"`
		}
		err = xml.NewDecoder(resp.Body).Decode(&r)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		for _, c := range r.Contents {
			if strings.HasSuffix(c.Key, ".db") && !strings.Contains(strings.TrimPrefix(c.Key, prefix), "/") {
				out = append(out, Object{Key: c.Key, Size: c.Size, Time: c.LastModified.UTC()})
			}
		}
		if !r.IsTruncated || r.NextContinuationToken == "" {
			return out, nil
		}
		token = r.NextContinuationToken
	}
}

func (s *S3Store) Delete(ctx context.Context, key string) error {
	req, err := s.request(ctx, http.MethodDelete, key, nil, nil, 0, emptySHA)
	if err != nil {
		return err
	}
	resp, err := s.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return s3Error(resp)
	}
	return nil
}
