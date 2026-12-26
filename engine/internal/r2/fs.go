package r2

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	rcloneobject "github.com/rclone/rclone/fs/object"
)

// Directory markers let Finder keep empty folders in an object store.
const directoryMarker = ".lockling-dir"

type Bucket struct {
	client      *s3.Client
	name        string
	credentials *bucketCredentials
}

func (c *Client) OpenBucket(ctx context.Context, account, bucket string) (*Bucket, error) {
	if !accountID.MatchString(account) || !bucketName.MatchString(bucket) {
		return nil, errors.New("invalid Cloudflare account or bucket")
	}
	endpoint := "https://" + account + ".r2.cloudflarestorage.com"
	provider := &bucketCredentials{client: c, account: account, bucket: bucket}
	provider.ready = func(ctx context.Context, creds aws.Credentials) error {
		probe := newBucket(bucket, endpoint, aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return creds, nil
		}))
		return waitForCredential(ctx, func(ctx context.Context) error { return probe.checkAccess(ctx) })
	}
	b := newBucket(bucket, endpoint, provider)
	b.credentials = provider
	if _, err := b.client.Options().Credentials.Retrieve(ctx); err != nil {
		b.Close()
		return nil, err
	}
	provider.pruneExpired(ctx)
	return b, nil
}

// NewStaticBucket opens a bucket at an S3 endpoint with fixed keys. Tests
// use it with a fake server; the app signs in through OpenBucket.
func NewStaticBucket(bucket, endpoint, accessKey, secret string) *Bucket {
	return newBucket(bucket, endpoint, aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: accessKey, SecretAccessKey: secret}, nil
	}))
}

func (b *Bucket) checkAccess(ctx context.Context) error {
	_, err := b.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: &b.name, MaxKeys: aws.Int32(1),
	})
	return err
}

func waitForCredential(ctx context.Context, check func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	for delay := 250 * time.Millisecond; ; delay = min(delay*2, 4*time.Second) {
		err := check(ctx)
		if err == nil {
			return nil
		}
		var failure *smithyhttp.ResponseError
		if !errors.As(err, &failure) ||
			(failure.HTTPStatusCode() != http.StatusUnauthorized && failure.HTTPStatusCode() != http.StatusForbidden) {
			return err
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("Cloudflare did not activate the R2 credential: %w", err)
		}
	}
}

func (b *Bucket) Close() {
	if b.credentials != nil {
		b.credentials.close()
	}
}

func newBucket(bucket, endpoint string, provider aws.CredentialsProvider) *Bucket {
	client := s3.New(s3.Options{
		Region: "auto", UsePathStyle: true, BaseEndpoint: aws.String(endpoint),
		Credentials: aws.NewCredentialsCache(provider, func(o *aws.CredentialsCacheOptions) {
			o.ExpiryWindow = 5 * time.Minute
		}),
		HTTPClient:                 &http.Client{CheckRedirect: refuseRedirect},
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
	return &Bucket{client: client, name: bucket}
}

type filesystem struct {
	bucket   *Bucket
	name     string
	root     string
	features *fs.Features
}

func (b *Bucket) Fs(name, root string) fs.Fs {
	f := &filesystem{bucket: b, name: name, root: root}
	f.features = (&fs.Features{CanHaveEmptyDirectories: true}).Fill(context.Background(), f)
	return f
}

func (f *filesystem) Name() string   { return f.name }
func (f *filesystem) Root() string   { return f.root }
func (f *filesystem) String() string { return "Cloudflare R2: " + f.root }

// Precision: R2 keeps the time of the upload. It can't be set, but it tells
// two versions apart; without it a cached copy of the same size would pass
// for the new version.
func (f *filesystem) Precision() time.Duration { return time.Second }
func (f *filesystem) Hashes() hash.Set         { return hash.Set(hash.MD5) }
func (f *filesystem) Features() *fs.Features   { return f.features }

func (f *filesystem) key(remote string) string { return path.Join(f.root, remote) }

func (f *filesystem) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	prefix := f.key(dir) + "/"
	input := &s3.ListObjectsV2Input{
		Bucket: &f.bucket.name, Prefix: &prefix, Delimiter: aws.String("/"),
	}
	var entries fs.DirEntries
	exists := dir == ""
	for {
		page, err := f.bucket.client.ListObjectsV2(ctx, input)
		if err != nil {
			return nil, err
		}
		for _, group := range page.CommonPrefixes {
			name, ok := strings.CutPrefix(strings.TrimSuffix(aws.ToString(group.Prefix), "/"), prefix)
			if ok && validEntry(name) {
				entries = append(entries, fs.NewDir(path.Join(dir, name), time.Time{}))
				exists = true
			}
		}
		for _, item := range page.Contents {
			name, ok := strings.CutPrefix(aws.ToString(item.Key), prefix)
			if !ok || !validEntry(name) {
				continue
			}
			exists = true
			if name != directoryMarker {
				entries = append(entries, &object{
					f: f, remote: path.Join(dir, name), size: aws.ToInt64(item.Size),
					etag: aws.ToString(item.ETag), modified: aws.ToTime(item.LastModified).Truncate(time.Second),
				})
			}
		}
		if !aws.ToBool(page.IsTruncated) {
			break
		}
		next := aws.ToString(page.NextContinuationToken)
		if next == "" || next == aws.ToString(input.ContinuationToken) {
			return nil, errors.New("Cloudflare R2 returned an invalid listing cursor")
		}
		input.ContinuationToken = page.NextContinuationToken
	}
	if !exists {
		return nil, fs.ErrorDirNotFound
	}
	return entries, nil
}

func validEntry(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.Contains(name, "/")
}

func (f *filesystem) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	out, err := f.bucket.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: &f.bucket.name, Key: aws.String(f.key(remote)),
	})
	if err != nil {
		return nil, objectError(err)
	}
	return &object{f: f, remote: remote, size: aws.ToInt64(out.ContentLength),
		etag: aws.ToString(out.ETag), modified: aws.ToTime(out.LastModified).Truncate(time.Second)}, nil
}

func (f *filesystem) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	o := &object{f: f, remote: src.Remote()}
	if err := o.Update(ctx, in, src, options...); err != nil {
		return nil, err
	}
	return o, nil
}

// Copy keeps the encrypted bytes intact so a VFS rename preserves the vault nonce.
func (f *filesystem) Copy(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	o, ok := src.(*object)
	if !ok || o.f.bucket != f.bucket {
		return nil, fs.ErrorCantCopy
	}
	if o.Size() > 5<<30 {
		reader, err := o.Open(ctx)
		if err != nil {
			return nil, err
		}
		defer reader.Close()
		info := rcloneobject.NewStaticObjectInfo(remote, o.ModTime(ctx), o.Size(), true, nil, f)
		return f.Put(ctx, reader, info)
	}
	source := (&url.URL{Path: f.bucket.name + "/" + o.f.key(o.remote)}).EscapedPath()
	input := &s3.CopyObjectInput{Bucket: &f.bucket.name, Key: aws.String(f.key(remote)), CopySource: &source}
	if o.etag != "" {
		input.CopySourceIfMatch = &o.etag
	}
	out, err := f.bucket.client.CopyObject(ctx, input)
	if err != nil {
		return nil, err
	}
	if out.CopyObjectResult == nil {
		return nil, errors.New("Cloudflare did not confirm the copy")
	}
	return &object{f: f, remote: remote, size: o.Size(), etag: aws.ToString(out.CopyObjectResult.ETag),
		modified: aws.ToTime(out.CopyObjectResult.LastModified).Truncate(time.Second)}, nil
}

func (f *filesystem) Mkdir(ctx context.Context, dir string) error {
	_, err := f.bucket.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &f.bucket.name, Key: aws.String(f.key(path.Join(dir, directoryMarker))),
		Body: strings.NewReader(""),
	})
	return err
}

func (f *filesystem) Rmdir(ctx context.Context, dir string) error {
	entries, err := f.List(ctx, dir)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return fs.ErrorDirectoryNotEmpty
	}
	return f.remove(ctx, path.Join(dir, directoryMarker))
}

func (f *filesystem) remove(ctx context.Context, remote string) error {
	_, err := f.bucket.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: &f.bucket.name, Key: aws.String(f.key(remote)),
	})
	return objectError(err)
}

func objectError(err error) error {
	var failure smithy.APIError
	if errors.As(err, &failure) {
		switch failure.ErrorCode() {
		case "NoSuchKey", "NotFound":
			return fs.ErrorObjectNotFound
		}
	}
	return err
}

type object struct {
	f        *filesystem
	remote   string
	size     int64
	etag     string
	modified time.Time
}

func (o *object) Remote() string                              { return o.remote }
func (o *object) String() string                              { return o.remote }
func (o *object) Fs() fs.Info                                 { return o.f }
func (o *object) Size() int64                                 { return o.size }
func (o *object) ModTime(context.Context) time.Time           { return o.modified }
func (o *object) Storable() bool                              { return true }
func (o *object) SetModTime(context.Context, time.Time) error { return fs.ErrorCantSetModTime }

// ETag is R2's name for this version of the object.
func (o *object) ETag() string { return strings.Trim(o.etag, "\"") }

func (o *object) Hash(_ context.Context, typ hash.Type) (string, error) {
	if typ != hash.MD5 {
		return "", hash.ErrUnsupported
	}
	etag := strings.Trim(o.etag, "\"")
	sum, err := hex.DecodeString(etag)
	if err != nil || len(sum) != 16 {
		return "", nil
	}
	return strings.ToLower(etag), nil
}

func (o *object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	input := &s3.GetObjectInput{Bucket: &o.f.bucket.name, Key: aws.String(o.f.key(o.remote))}
	options = append([]fs.OpenOption(nil), options...)
	fs.FixRangeOption(options, o.Size())
	for _, option := range options {
		if r, ok := option.(*fs.RangeOption); ok {
			start, limit := r.Decode(o.Size())
			if limit == 0 || start >= o.Size() {
				return io.NopCloser(strings.NewReader("")), nil
			}
			_, value := r.Header()
			input.Range = &value
		}
	}
	out, err := o.f.bucket.client.GetObject(ctx, input)
	if err != nil {
		return nil, objectError(err)
	}
	if input.Range != nil && out.ContentRange == nil {
		out.Body.Close()
		return nil, errors.New("Cloudflare R2 omitted the requested byte range")
	}
	return out.Body, nil
}

func (o *object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, _ ...fs.OpenOption) error {
	size := src.Size()
	if size > MaxObjectSize {
		return ErrObjectTooLarge
	}
	if size < 0 {
		return errors.New("Cloudflare R2 needs the encrypted object size before upload")
	}
	// The encrypted stream is non-seekable. Size the buffers up front so
	// the uploader stays within R2's limit even for multi-terabyte files.
	const maxParts = int64(manager.MaxUploadParts)
	partSize := max(16<<20, (size+maxParts-1)/maxParts)
	uploader := manager.NewUploader(o.f.bucket.client, func(u *manager.Uploader) {
		u.PartSize = partSize
		u.Concurrency = 2
	})
	out, err := uploader.Upload(ctx, &s3.PutObjectInput{
		Bucket: &o.f.bucket.name, Key: aws.String(o.f.key(o.remote)),
		Body: in, ContentType: aws.String("application/octet-stream"),
	})
	if err != nil {
		return fmt.Errorf("upload encrypted object to R2: %w", err)
	}
	o.size, o.etag, o.modified = size, aws.ToString(out.ETag), time.Now().Truncate(time.Second)
	return nil
}

func (o *object) Remove(ctx context.Context) error { return o.f.remove(ctx, o.remote) }

var _ fs.Fs = (*filesystem)(nil)
var _ fs.Object = (*object)(nil)
