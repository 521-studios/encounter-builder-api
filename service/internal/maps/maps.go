// Package maps stores chapter battle-map images in S3 (muz0.1). The SPA uploads
// directly with a presigned POST. Each upload is tagged state=pending, and a
// bucket lifecycle rule expires pending objects, so abandoned uploads clean
// themselves up. Saving the chapter clears the tag and, as a browser's upload may hold hidden data, stores it cleaned (jzaga).
package maps

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/url"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// MaxBytes caps one upload (enforced by the POST policy's content-length-range).
const MaxBytes = 15 << 20

// ErrNotFound is returned by Uploaded when no object exists at the key.
var ErrNotFound = errors.New("maps: object not found")

const (
	pendingTagging = "<Tagging><TagSet><Tag><Key>state</Key><Value>pending</Value></Tag></TagSet></Tagging>"
	// Keys are unguessable and a cleaned picture is never rewritten, so it can be cached forever.
	cacheControl = "public, max-age=31536000, immutable"
	// A browser's upload is stored as sent, and replaced by a cleaned one when a save
	// first uses it. Until then no cache may keep it; the header also marks it as not cleaned.
	uncleanedCache = "no-store"
	uploadTTL      = 15 * time.Minute
)

// Store is the S3-backed map image store.
type Store struct {
	client  *s3.Client
	presign *s3.PresignClient
	bucket  string
}

func New(client *s3.Client, bucket string) *Store {
	return &Store{client: client, presign: s3.NewPresignClient(client), bucket: bucket}
}

// PresignUpload returns the URL and form fields for a browser POST of one image
// to key. The policy pins the content type, size cap, pending tag and cache header.
func (s *Store) PresignUpload(ctx context.Context, key, contentType string) (string, map[string]string, error) {
	req, err := s.presign.PresignPostObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	}, func(o *s3.PresignPostOptions) {
		o.Expires = uploadTTL
		o.Conditions = []any{
			[]any{"content-length-range", 1, MaxBytes},
			map[string]string{"Content-Type": contentType},
			map[string]string{"tagging": pendingTagging},
			map[string]string{"Cache-Control": uncleanedCache},
		}
	})
	if err != nil {
		return "", nil, err
	}
	fields := req.Values
	fields["Content-Type"] = contentType
	fields["tagging"] = pendingTagging
	fields["Cache-Control"] = uncleanedCache
	return req.URL, fields, nil
}

// Put stores a cleaned image the server downloaded, pending like a browser's upload
// until a save references it.
func (s *Store) Put(ctx context.Context, key, contentType string, body []byte) error {
	return s.put(ctx, key, contentType, body, aws.String("state=pending"))
}

// Replace stores the cleaned image in place of the upload at key, no longer pending.
func (s *Store) Replace(ctx context.Context, key, contentType string, body []byte) error {
	return s.put(ctx, key, contentType, body, nil)
}

func (s *Store) put(ctx context.Context, key, contentType string, body []byte, tagging *string) error {
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:       aws.String(s.bucket),
		Key:          aws.String(key),
		Body:         bytes.NewReader(body),
		ContentType:  aws.String(contentType),
		CacheControl: aws.String(cacheControl),
		Tagging:      tagging,
	})
	return err
}

// Uploaded reports the stored object's content type and whether it's still as a browser
// sent it, or ErrNotFound.
func (s *Store) Uploaded(ctx context.Context, key string) (contentType string, uncleaned bool, err error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	var nf *types.NotFound
	if errors.As(err, &nf) {
		return "", false, ErrNotFound
	}
	if err != nil {
		return "", false, err
	}
	return aws.ToString(out.ContentType), aws.ToString(out.CacheControl) == uncleanedCache, nil
}

// Get returns an upload's bytes. The POST policy capped it at MaxBytes.
func (s *Store) Get(ctx context.Context, key string) ([]byte, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		return nil, err
	}
	defer out.Body.Close()
	return io.ReadAll(io.LimitReader(out.Body, MaxBytes))
}

// ClearPending drops the state=pending tag so lifecycle keeps the object.
func (s *Store) ClearPending(ctx context.Context, key string) error {
	_, err := s.client.PutObjectTagging(ctx, &s3.PutObjectTaggingInput{
		Bucket:  aws.String(s.bucket),
		Key:     aws.String(key),
		Tagging: &types.Tagging{TagSet: []types.Tag{}},
	})
	return err
}

// Copy copies an object, with its content type and cache header, or returns ErrNotFound.
func (s *Store) Copy(ctx context.Context, from, to string) error {
	_, err := s.client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:     aws.String(s.bucket),
		CopySource: aws.String((&url.URL{Path: s.bucket + "/" + from}).EscapedPath()),
		Key:        aws.String(to),
		// No tags: a picture in use isn't pending, and copying tags needs a permission we lack.
		TaggingDirective: types.TaggingDirectiveReplace,
	})
	var api smithy.APIError
	if errors.As(err, &api) && (api.ErrorCode() == "NoSuchKey" || api.ErrorCode() == "NotFound") {
		return ErrNotFound
	}
	return err
}

// List returns every key under prefix.
func (s *Store) List(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	pages := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{Bucket: aws.String(s.bucket), Prefix: aws.String(prefix)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, o := range page.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	return keys, nil
}

// Delete removes an object. One that is already gone is not an error.
func (s *Store) Delete(ctx context.Context, key string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	return err
}
