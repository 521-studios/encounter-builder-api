package maps

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Presigning is local (no network), so this checks the real policy document.
func TestPresignUpload_PolicyPinsTypeSizeTagAndCache(t *testing.T) {
	client := s3.New(s3.Options{
		Region:      "us-east-2",
		Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider("AKID", "SECRET", "")),
	})
	url, fields, err := New(client, "521studios-staging-encounter-builder-maps").PresignUpload(context.Background(), "maps/c/ch/x.png", "image/png")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(url, "521studios-staging-encounter-builder-maps.s3.us-east-2.amazonaws.com") {
		t.Fatalf("url = %q", url)
	}
	if fields["key"] != "maps/c/ch/x.png" || fields["Content-Type"] != "image/png" || fields["tagging"] != pendingTagging || fields["Cache-Control"] != "no-store" {
		t.Fatalf("form fields missing: %v", fields)
	}
	raw, err := base64.StdEncoding.DecodeString(fields["policy"])
	if err != nil {
		t.Fatal(err)
	}
	var policy struct {
		Conditions []json.RawMessage `json:"conditions"`
	}
	if err := json.Unmarshal(raw, &policy); err != nil {
		t.Fatal(err)
	}
	tagged := false
	for _, c := range policy.Conditions {
		var m map[string]string
		if json.Unmarshal(c, &m) == nil && m["tagging"] == pendingTagging {
			tagged = true
		}
	}
	if !tagged {
		t.Errorf("policy does not pin the pending tag: %s", raw)
	}
	doc := string(raw)
	for _, want := range []string{
		`["content-length-range",1,15728640]`,
		`{"Content-Type":"image/png"}`,
		`{"Cache-Control":"no-store"}`,
		`{"key":"maps/c/ch/x.png"}`,
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("policy missing %s\n%s", want, doc)
		}
	}
}

// fakeS3 answers HEAD with 404 for "missing" and image/png otherwise, uncleaned for "raw", and records
// the tagging PUT body.
func fakeS3(t *testing.T) (*Store, *string) {
	t.Helper()
	var tagging string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, "/missing"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodHead:
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Cache-Control", cacheControl)
			if strings.HasSuffix(r.URL.Path, "/raw") {
				w.Header().Set("Cache-Control", "no-store")
			}
		case r.Method == http.MethodPut && r.URL.Query().Has("tagging"):
			b := new(strings.Builder)
			_, _ = io.Copy(b, r.Body)
			tagging = b.String()
		default:
			t.Errorf("unexpected S3 call %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	client := s3.New(s3.Options{
		Region:       "us-east-2",
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
		Credentials:  aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider("AKID", "SECRET", "")),
	})
	return New(client, "maps-bucket"), &tagging
}

func TestUploaded(t *testing.T) {
	st, _ := fakeS3(t)
	for key, want := range map[string]bool{"x.png": false, "raw": true} {
		if ct, raw, err := st.Uploaded(context.Background(), "maps/c/ch/"+key); err != nil || ct != "image/png" || raw != want {
			t.Fatalf("%s = %q, uncleaned %t, %v", key, ct, raw, err)
		}
	}
	if _, _, err := st.Uploaded(context.Background(), "maps/c/ch/missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing err = %v, want ErrNotFound", err)
	}
}

func TestPut_StoresPendingWithTypeAndCache(t *testing.T) {
	var got http.Header
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		got.Set("X-Path", r.Method+" "+r.URL.Path)
		body, _ = io.ReadAll(r.Body)
	}))
	t.Cleanup(srv.Close)
	st := New(s3.New(s3.Options{
		Region: "us-east-2", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider("AKID", "SECRET", "")),
	}), "maps-bucket")
	if err := st.Put(context.Background(), "maps/m/encounters/e/x.png", "image/png", []byte("PNGDATA")); err != nil {
		t.Fatal(err)
	}
	if got.Get("X-Path") != "PUT /maps-bucket/maps/m/encounters/e/x.png" || got.Get("Content-Type") != "image/png" ||
		got.Get("X-Amz-Tagging") != "state=pending" || got.Get("Cache-Control") != cacheControl || !strings.Contains(string(body), "PNGDATA") {
		t.Fatalf("put = %v %q", got, body)
	}
	if err := st.Replace(context.Background(), "maps/m/encounters/e/x.png", "image/png", []byte("CLEAN")); err != nil {
		t.Fatal(err)
	}
	if got.Get("X-Path") != "PUT /maps-bucket/maps/m/encounters/e/x.png" || got.Get("Content-Type") != "image/png" ||
		got.Values("X-Amz-Tagging") != nil || got.Get("Cache-Control") != cacheControl || !strings.Contains(string(body), "CLEAN") {
		t.Fatalf("replace = %v %q", got, body)
	}
}

// The whole of the biggest upload comes back: one cut short would be cleaned and stored that way.
func TestGet_ReadsTheBiggestUpload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/b/maps/x.png" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write(make([]byte, MaxBytes))
	}))
	t.Cleanup(srv.Close)
	st := New(s3.New(s3.Options{
		Region: "us-east-2", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
	}), "b")
	if b, err := st.Get(context.Background(), "maps/x.png"); err != nil || len(b) != MaxBytes {
		t.Fatalf("got %d bytes, %v", len(b), err)
	}
	if _, err := st.Get(context.Background(), "maps/gone.png"); err == nil {
		t.Fatal("a failed read must be an error")
	}
}

func TestClearPending_SendsAnEmptyTagSet(t *testing.T) {
	st, tagging := fakeS3(t)
	if err := st.ClearPending(context.Background(), "maps/c/ch/x.png"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(*tagging, "<TagSet></TagSet>") || strings.Contains(*tagging, "pending") {
		t.Fatalf("tagging body = %q, want an empty TagSet", *tagging)
	}
}

func TestListPagesAndDelete(t *testing.T) {
	var deleted string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deleted = r.URL.Path
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if got := r.URL.Query().Get("prefix"); got != "maps/1/" {
			t.Errorf("prefix = %q", got)
		}
		w.Header().Set("Content-Type", "application/xml")
		if r.URL.Query().Get("continuation-token") == "" {
			_, _ = io.WriteString(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>n</NextContinuationToken><Contents><Key>maps/1/a</Key></Contents></ListBucketResult>`)
			return
		}
		_, _ = io.WriteString(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>maps/1/b</Key></Contents></ListBucketResult>`)
	}))
	defer srv.Close()
	st := New(s3.New(s3.Options{
		Region: "us-east-2", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
	}), "b")
	keys, err := st.List(context.Background(), "maps/1/")
	if err != nil || strings.Join(keys, " ") != "maps/1/a maps/1/b" {
		t.Fatalf("keys = %v, %v", keys, err)
	}
	if err := st.Delete(context.Background(), "maps/1/a"); err != nil || deleted != "/b/maps/1/a" {
		t.Fatalf("deleted %q, %v", deleted, err)
	}
}
