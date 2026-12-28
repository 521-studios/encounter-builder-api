// Package imagefetch downloads one image from a link a GM pasted (evzz), so it can
// be stored in our own bucket and players' browsers never contact the other site.
// The link is untrusted: only https on port 443, only public addresses (checked on
// the address actually dialled, so DNS and redirects can't get around it), a size
// cap, a deadline, and a type read from the bytes rather than the server's word.
package imagefetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"
)

// MaxBytes caps one image; ErrTooLarge names it.
const MaxBytes = 5 << 20

const (
	maxRedirects = 3
	timeout      = 10 * time.Second
)

// Error is a refusal the GM can act on; its text is shown to them.
type Error string

func (e Error) Error() string { return string(e) }

const (
	ErrLink     = Error("Paste a full link that starts with https://.")
	ErrTooLarge = Error("That image is over 5 MB. Save a smaller copy and choose the file instead.")
	ErrType     = Error("That link isn't an image we can use. Try a PNG, JPEG or WebP.")
	// ErrFetch covers everything about reaching the host, a refused address included:
	// telling them apart would let the route probe addresses.
	ErrFetch = Error("Couldn't get that link. Save the picture and choose the file instead.")
)

var errAddress = errors.New("not a public address on port 443")

// globalV6 is the only IPv6 space handed out for the internet. It leaves out the
// ranges that carry an IPv4 address (::/96, NAT64, IPv4-translated), but 6to4.
var globalV6 = netip.MustParsePrefix("2000::/3")

// blocked is what netip's own predicates and globalV6 let through that isn't public.
var blocked = func() (out []netip.Prefix) {
	for _, p := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20",
	} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

// public reports whether ip is an ordinary internet address.
func public(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() { // also drops loopback, link-local (169.254.169.254), multicast
		return false
	}
	if ip.Is6() && !globalV6.Contains(ip) {
		return false
	}
	for _, p := range blocked {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// guard runs after DNS, on each address about to be dialled.
func guard(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || ap.Port() != 443 || !public(ap.Addr().WithZone("")) {
		return errAddress
	}
	return nil
}

// Fetcher downloads images. Use New.
type Fetcher struct {
	client   *http.Client
	maxBytes int64
}

func New() *Fetcher {
	return newFetcher(MaxBytes, &http.Transport{
		Proxy:                  nil, // a proxy would dial for us, past the guard
		DialContext:            (&net.Dialer{Timeout: 5 * time.Second, Control: guard}).DialContext,
		TLSHandshakeTimeout:    5 * time.Second,
		ResponseHeaderTimeout:  8 * time.Second,
		MaxResponseHeaderBytes: 64 << 10, // the default 10 MB, four times over, outgrows the Lambda
		DisableKeepAlives:      true,
	})
}

func newFetcher(maxBytes int64, rt http.RoundTripper) *Fetcher {
	return &Fetcher{maxBytes: maxBytes, client: &http.Client{
		Transport: rt,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return ErrFetch
			}
			req.Header.Del("Referer") // set by net/http before this runs
			if checkURL(req.URL) != nil {
				return ErrFetch
			}
			return nil
		},
	}}
}

func checkURL(u *url.URL) error {
	if u.Scheme != "https" || u.Hostname() == "" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return ErrLink
	}
	return nil
}

// Fetch returns the image's bytes and its content type (image/png, image/jpeg or
// image/webp). Every error wraps an Error; none of them contains the link.
func (f *Fetcher) Fetch(ctx context.Context, link string) ([]byte, string, error) {
	u, err := url.Parse(link)
	if err != nil {
		return nil, "", ErrLink
	}
	if err := checkURL(u); err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", ErrLink
	}
	req.Header.Set("Accept", "image/png,image/jpeg,image/webp")
	req.Header.Set("User-Agent", "encounter-builder-image-import")
	resp, err := f.client.Do(req)
	if err != nil {
		// err names the link and host, which aren't logged; say only which kind it was.
		return nil, "", fmt.Errorf("%w (refused address %t, timeout %t)", ErrFetch, errors.Is(err, errAddress), errors.Is(err, context.DeadlineExceeded))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("%w (status %d)", ErrFetch, resp.StatusCode)
	}
	if resp.ContentLength > f.maxBytes {
		return nil, "", ErrTooLarge
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, f.maxBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("%w (cut off after %d bytes)", ErrFetch, len(b))
	}
	if int64(len(b)) > f.maxBytes {
		return nil, "", ErrTooLarge
	}
	switch ct := http.DetectContentType(b); ct {
	case "image/png", "image/jpeg", "image/webp":
		return b, ct, nil
	}
	return nil, "", ErrType
}
