package imagefetch

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

const png = "\x89PNG\r\n\x1a\n rest of the file"

func TestGuard_OnlyPublicAddressesOnPort443(t *testing.T) {
	for _, a := range []string{"93.184.216.34:443", "[2606:2800:220:1::1]:443"} {
		if err := guard("tcp", a, nil); err != nil {
			t.Errorf("%s refused: %v", a, err)
		}
	}
	for _, a := range []string{
		"127.0.0.1:443", "10.5.2.22:443", "172.16.0.1:443", "192.168.1.1:443", "169.254.169.254:443", "169.254.170.2:443",
		"100.64.0.1:443", "0.0.0.0:443", "224.0.0.1:443", "255.255.255.255:443", "198.18.0.1:443",
		"[::1]:443", "[::]:443", "[fd00:ec2::254]:443", "[fe80::1%eth0]:443", "[::ffff:127.0.0.1]:443", "[::ffff:169.254.169.254]:443",
		"[64:ff9b::a9fe:a9fe]:443", "[2002:7f00:1::]:443", "[ff02::1]:443",
		"[::ffff:0:127.0.0.1]:443", "[64:ff9b:1::1]:443", "[100::1]:443", "[5f00::1]:443", "[3fff::1]:443", "[2001:db8::1]:443", "[4000::1]:443", "[fec0::1]:443",
		"93.184.216.34:80", "93.184.216.34:22", "nonsense",
	} {
		if err := guard("tcp", a, nil); !errors.Is(err, errAddress) {
			t.Errorf("%s = %v, want refused", a, err)
		}
	}
	if public(netip.Addr{}) {
		t.Error("the zero address is not public")
	}
}

// The real transport is guarded, on the first request and after a redirect, and every
// refusal reads the same and doesn't name the link.
func TestFetch_RealTransportRefusesPrivateAddresses(t *testing.T) {
	real := New()
	for _, l := range []string{"https://127.0.0.1/x.png", "https://169.254.169.254/latest/", "https://10.5.2.22/x.png", "https://[::ffff:10.0.0.1]/x.png", "https://[::1]/x.png", "https://localhost/x.png"} {
		hop := newFetcher(100, rt2(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "example.com" {
				return answer(r, 302, "", l), nil
			}
			return real.client.Transport.RoundTrip(r)
		}))
		for name, fetch := range map[string]func() ([]byte, string, error){
			"direct":   func() ([]byte, string, error) { return real.Fetch(context.Background(), l) },
			"redirect": func() ([]byte, string, error) { return hop.Fetch(context.Background(), "https://example.com/a.png") },
		} {
			_, _, err := fetch()
			var shown Error
			if !errors.As(err, &shown) || shown != ErrFetch || !strings.Contains(err.Error(), "refused address true") || strings.Contains(err.Error(), "x.png") {
				t.Errorf("%s %s = %v, want the generic refusal by the guard", name, l, err)
			}
		}
	}
}

type rt2 func(*http.Request) (*http.Response, error)

func (f rt2) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type rt func(*http.Request) *http.Response

func (f rt) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }

func answer(r *http.Request, status int, body, location string) *http.Response {
	h := http.Header{"Content-Type": {"image/png"}} // the server's word is never used
	if location != "" {
		h.Set("Location", location)
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body)), ContentLength: -1, Request: r}
}

// The cap counts what the image unpacks to, not what was sent.
func TestFetch_CapsACompressedBody(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		z := gzip.NewWriter(w)
		_, _ = io.WriteString(z, png+strings.Repeat("x", 1<<20))
		_ = z.Close()
	}))
	defer srv.Close()
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, n, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, n, srv.Listener.Addr().String())
	}
	if _, _, err := newFetcher(1<<20, tr).Fetch(context.Background(), "https://example.com/a.png"); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

func TestFetch(t *testing.T) {
	f := newFetcher(40, rt(func(r *http.Request) *http.Response {
		if r.Header.Get("Referer") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Errorf("sent %v", r.Header)
		}
		switch r.URL.Path {
		case "/ok":
			return answer(r, 200, png, "")
		case "/jpg":
			return answer(r, 200, "\xff\xd8\xff\xe0 jpeg", "")
		case "/webp":
			return answer(r, 200, "RIFF\x00\x00\x00\x00WEBPVP8 ", "")
		case "/html":
			return answer(r, 200, "<!DOCTYPE html><html>", "")
		case "/svg":
			return answer(r, 200, `<svg xmlns="http://www.w3.org/2000/svg">`, "")
		case "/gif":
			return answer(r, 200, "GIF89a.....", "")
		case "/big":
			return answer(r, 200, png+strings.Repeat("x", 40), "")
		case "/hop":
			return answer(r, 302, "", "/ok")
		case "/hop4":
			return answer(r, 302, "", "/hop3")
		case "/hop3":
			return answer(r, 302, "", "/hop2")
		case "/hop2":
			return answer(r, 302, "", "/hop")
		case "/tohttp":
			return answer(r, 302, "", "http://example.com/ok")
		case "/loop":
			return answer(r, 302, "", "/loop")
		}
		return answer(r, 404, "", "")
	}))
	for path, want := range map[string]any{
		"/ok": "image/png", "/jpg": "image/jpeg", "/webp": "image/webp", "/hop": "image/png",
		"/html": ErrType, "/svg": ErrType, "/gif": ErrType, "/big": ErrTooLarge, "/tohttp": ErrFetch, "/hop4": ErrFetch, "/hop3": "image/png", "/loop": ErrFetch, "/gone": ErrFetch,
	} {
		b, ct, err := f.Fetch(context.Background(), "https://example.com"+path)
		if e, bad := want.(Error); bad {
			if !errors.Is(err, e) || b != nil {
				t.Errorf("%s = %d bytes, %v, want %v", path, len(b), err, e)
			}
		} else if err != nil || ct != want || len(b) == 0 {
			t.Errorf("%s = %q, %v, want %v", path, ct, err, want)
		}
	}
	for _, l := range []string{"", "x.png", "http://example.com/ok", "file:///etc/passwd", "ftp://example.com/ok", "https://", "https://example.com:8443/ok", "https://u:p@example.com/ok", "https://exa mple.com/ok"} {
		if _, _, err := f.Fetch(context.Background(), l); !errors.Is(err, ErrLink) {
			t.Errorf("%q = %v, want ErrLink", l, err)
		}
	}
}
