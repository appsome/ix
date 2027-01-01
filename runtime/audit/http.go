package audit

import (
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strings"

	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
)

const (
	maxUserAgent = 256
	maxRequestID = 64
)

var traceparentPattern = regexp.MustCompile(`^[0-9a-f]{2}-([0-9a-f]{32})-[0-9a-f]{16}-[0-9a-f]{2}$`)

// RequestOptions configures CaptureRequest.
type RequestOptions struct {
	// TrustedProxies are the networks whose X-Forwarded-For is believed. When it is
	// empty the header is ignored, and the address is that of the peer: a client
	// cannot choose what is recorded.
	TrustedProxies []netip.Prefix
}

// CaptureRequest keeps where a request came from for the audit entries made with its
// context. Mount it before a middleware that rewrites RemoteAddr from a header, such
// as RealIP of chi: after it the address of the peer is gone. The id of the request
// is the one that the RequestID middleware of chi gave it, else the X-Request-Id
// header, else a new one.
func CaptureRequest(o RequestOptions) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			info := RequestInfo{
				IP:        clientIP(r, o.TrustedProxies),
				UserAgent: cut(r.UserAgent(), maxUserAgent),
				RequestID: chimw.GetReqID(r.Context()),
			}
			if info.RequestID == "" {
				info.RequestID = r.Header.Get("X-Request-Id")
			}
			if info.RequestID == "" {
				info.RequestID = uuid.NewString()
			}
			info.RequestID = cut(info.RequestID, maxRequestID)
			if m := traceparentPattern.FindStringSubmatch(r.Header.Get("traceparent")); m != nil {
				info.TraceID = m[1]
			}
			next.ServeHTTP(w, r.WithContext(WithRequest(r.Context(), info)))
		})
	}
}

// clientIP is the peer, or behind trusted proxies the last address of
// X-Forwarded-For that is none of them: the one the outermost trusted proxy saw.
func clientIP(r *http.Request, trusted []netip.Prefix) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return ""
	}
	peer = peer.Unmap()
	if !within(peer, trusted) {
		return peer.String()
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		hop, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			// Some proxies write the port too.
			withPort, err := netip.ParseAddrPort(strings.TrimSpace(hops[i]))
			if err != nil {
				break // what is left of here was not written by a proxy we trust
			}
			hop = withPort.Addr()
		}
		if hop = hop.Unmap(); !within(hop, trusted) {
			return hop.String()
		}
		peer = hop
	}
	return peer.String()
}

func within(addr netip.Addr, nets []netip.Prefix) bool {
	for _, n := range nets {
		if n.Contains(addr) {
			return true
		}
	}
	return false
}

// cut shortens s to at most n bytes, without splitting a character. What is no
// UTF-8, and a NUL, become U+FFFD first: a header or an id may hold any bytes, and a
// text column of a database refuses them, which would fail the change that is recorded.
func cut(s string, n int) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "\uFFFD")
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

// ParsePrefixes reads a list of networks or addresses separated by commas, such as
// "10.0.0.0/8, 192.168.1.5", for RequestOptions.TrustedProxies.
func ParsePrefixes(list string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, item := range strings.Split(list, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		p, err := netip.ParsePrefix(item)
		if err != nil {
			addr, err2 := netip.ParseAddr(item)
			if err2 != nil {
				return nil, err
			}
			p = netip.PrefixFrom(addr, addr.BitLen())
		}
		out = append(out, p)
	}
	return out, nil
}
