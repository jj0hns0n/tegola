package ducklake

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/s3"
)

// A remote file is read in blocks of this size, and a file keeps this many.
const (
	blockSize = 1 << 20
	maxBlocks = 32
)

// blockReader is an io.ReaderAt over range requests. It keeps the blocks used
// most recently, because a Parquet reader asks for many small ranges that are
// close together.
type blockReader struct {
	size  int64
	fetch func(off, n int64) ([]byte, error)

	mu     sync.Mutex
	tick   int64
	blocks map[int64]*block
}

type block struct {
	data []byte
	used int64
}

func (r *blockReader) Close() error { return nil }

func (r *blockReader) block(i int64) ([]byte, error) {
	r.mu.Lock()
	r.tick++
	if b := r.blocks[i]; b != nil {
		b.used = r.tick
		r.mu.Unlock()
		return b.data, nil
	}
	r.mu.Unlock()

	off := i * blockSize
	n := min(int64(blockSize), r.size-off)
	data, err := r.fetch(off, n)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != n {
		return nil, fmt.Errorf("asked for %d bytes at %d and got %d", n, off, len(data))
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.blocks[i] = &block{data: data, used: r.tick}
	for len(r.blocks) > maxBlocks {
		old, at := int64(-1), int64(0)
		for k, b := range r.blocks {
			if k != i && (old < 0 || b.used < at) {
				old, at = k, b.used
			}
		}
		if old < 0 {
			break
		}
		delete(r.blocks, old)
	}
	return data, nil
}

func (r *blockReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("negative offset")
	}
	done := 0
	for done < len(p) {
		at := off + int64(done)
		if at >= r.size {
			return done, io.EOF
		}
		data, err := r.block(at / blockSize)
		if err != nil {
			return done, err
		}
		done += copy(p[done:], data[at%blockSize:])
	}
	return done, nil
}

var httpClient = &http.Client{Timeout: 2 * time.Minute}

// openRemote opens a file that is not on local disk: http, https or s3.
func openRemote(path string) (io.ReaderAt, int64, io.Closer, error) {
	var r *blockReader
	var err error
	switch {
	case strings.HasPrefix(path, "http://"), strings.HasPrefix(path, "https://"):
		r, err = openHTTP(path)
	case strings.HasPrefix(path, "s3://"), strings.HasPrefix(path, "s3a://"):
		r, err = openS3(path)
	default:
		err = fmt.Errorf("files at this kind of address are not read (http, https and s3 are)")
	}
	if err != nil {
		return nil, 0, nil, err
	}
	r.blocks = map[int64]*block{}
	return r, r.size, r, nil
}

func openHTTP(addr string) (*blockReader, error) {
	// A request for the first byte gives the size in Content-Range, and shows that ranges are served.
	req, err := http.NewRequest(http.MethodGet, addr, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", "bytes=0-0")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		if resp.StatusCode == http.StatusOK {
			return nil, fmt.Errorf("the server does not answer range requests")
		}
		return nil, fmt.Errorf("the server answered %s", resp.Status)
	}
	cr := resp.Header.Get("Content-Range") // bytes 0-0/12345
	size, err := strconv.ParseInt(cr[strings.LastIndex(cr, "/")+1:], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("the server's Content-Range %q gives no size", cr)
	}
	return &blockReader{size: size, fetch: func(off, n int64) ([]byte, error) {
		req, err := http.NewRequest(http.MethodGet, addr, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+n-1))
		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusPartialContent {
			return nil, fmt.Errorf("the server answered %s to a range request", resp.Status)
		}
		return io.ReadAll(io.LimitReader(resp.Body, n))
	}}, nil
}

var (
	s3Once   sync.Once
	s3Client *s3.S3
	s3Err    error
)

// s3API makes the client from the usual AWS environment: credentials from the
// environment, the shared files or the instance role, the region from
// AWS_REGION, and AWS_ENDPOINT_URL for a store that is not AWS.
func s3API() (*s3.S3, error) {
	s3Once.Do(func() {
		cfg := aws.NewConfig()
		if ep := os.Getenv("AWS_ENDPOINT_URL"); ep != "" {
			cfg = cfg.WithEndpoint(ep).WithS3ForcePathStyle(true)
		}
		if os.Getenv("AWS_REGION") == "" && os.Getenv("AWS_DEFAULT_REGION") == "" {
			cfg = cfg.WithRegion("us-east-1")
		} else if os.Getenv("AWS_REGION") == "" {
			cfg = cfg.WithRegion(os.Getenv("AWS_DEFAULT_REGION"))
		}
		sess, err := session.NewSessionWithOptions(session.Options{Config: *cfg, SharedConfigState: session.SharedConfigEnable})
		if err != nil {
			s3Err = err
			return
		}
		s3Client = s3.New(sess)
	})
	return s3Client, s3Err
}

func openS3(addr string) (*blockReader, error) {
	u, err := url.Parse(addr)
	if err != nil {
		return nil, err
	}
	bucket, key := u.Host, strings.TrimPrefix(u.Path, "/")
	api, err := s3API()
	if err != nil {
		return nil, err
	}
	head, err := api.HeadObject(&s3.HeadObjectInput{Bucket: &bucket, Key: &key})
	if err != nil {
		return nil, err
	}
	return &blockReader{size: aws.Int64Value(head.ContentLength), fetch: func(off, n int64) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		out, err := api.GetObjectWithContext(ctx, &s3.GetObjectInput{
			Bucket: &bucket, Key: &key, Range: aws.String(fmt.Sprintf("bytes=%d-%d", off, off+n-1)),
		})
		if err != nil {
			return nil, err
		}
		defer out.Body.Close()
		return io.ReadAll(io.LimitReader(out.Body, n))
	}}, nil
}
