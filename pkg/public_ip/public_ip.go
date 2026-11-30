// Package publicip discovers the host's public IPv4 and IPv6 addresses through external echo services.
package publicip

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"go.uber.org/zap"
)

const (
	// requestTimeout bounds each request made through defaultClient.
	requestTimeout = 10 * time.Second
	// maxBodyBytes caps the bytes read per response; a longer body is truncated and then fails decoding or validation.
	maxBodyBytes = 1024
)

var (
	// ErrInvalidIP reports a response that carries no IPv4 address; an IPv6 answer counts as invalid.
	ErrInvalidIP = errors.New("invalid public ipv4 address")
	// ErrInvalidIPv6 reports a response that carries no IPv6 address; an IPv4 or IPv4-mapped answer counts as invalid.
	ErrInvalidIPv6 = errors.New("invalid public ipv6 address")
)

// bodyFormat is how a source encodes the address in its response body.
type bodyFormat int

const (
	// plainText is a body holding only the address; surrounding whitespace, such as the trailing newline, is ignored.
	plainText bodyFormat = iota
	// ipifyJSON is a body of the form {"ip": "<address>"}.
	ipifyJSON
)

// family selects the address family a lookup accepts.
type family int

const (
	ipv4 family = iota
	ipv6
)

// source is one echo service; name prefixes its errors so a joined error tells the sources apart.
type source struct {
	name   string
	url    string
	format bodyFormat
}

var (
	ipv4Sources = []source{
		{name: "ipify", url: "https://api.ipify.org/?format=json", format: ipifyJSON},
		{name: "checkip.amazonaws.com", url: "https://checkip.amazonaws.com/", format: plainText},
	}
	ipv6Sources = []source{
		{name: "ipify", url: "https://api6.ipify.org/?format=json", format: ipifyJSON},
		{name: "icanhazip", url: "https://ipv6.icanhazip.com/", format: plainText},
	}
)

// defaultClient is shared by every zero-value PublicIP, so connections are reused across lookups.
var defaultClient = &http.Client{Timeout: requestTimeout}

// PublicIP looks up the public addresses; the zero value is ready to use and is never mutated, so it is safe for concurrent use.
type PublicIP struct {
	// client overrides defaultClient when non-nil; it is the test seam for the transport.
	client *http.Client
}

// Get returns the public IPv4 address in dotted-quad form, asking checkip.amazonaws.com only when ipify fails.
// When both fail, the error joins both causes, so errors.Is matches either one.
// logger must be non-nil: it receives each failure that a later source hides on success.
func (p PublicIP) Get(ctx context.Context, logger *zap.Logger) (net.IP, error) {
	return p.lookup(ctx, logger, ipv4Sources, ipv4)
}

// GetIPv6 returns the public IPv6 address, asking icanhazip only when ipify fails; errors and logger behave as in Get.
func (p PublicIP) GetIPv6(ctx context.Context, logger *zap.Logger) (net.IP, error) {
	return p.lookup(ctx, logger, ipv6Sources, ipv6)
}

// lookup asks sources in order and returns the first valid address of fam.
func (p PublicIP) lookup(ctx context.Context, logger *zap.Logger, sources []source, fam family) (net.IP, error) {
	var errs []error
	for i, s := range sources {
		ip, err := p.fetch(ctx, s, fam)
		if err == nil {
			return ip, nil
		}
		errs = append(errs, err)
		if i < len(sources)-1 {
			logger.Warn("public ip source failed, trying next", zap.String("source", s.name), zap.Error(err))
		}
	}
	return nil, errors.Join(errs...)
}

func (p PublicIP) fetch(ctx context.Context, s source, fam family) (net.IP, error) {
	body, err := p.call(ctx, s.url)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", s.name, err)
	}

	address, err := s.format.address(body)
	if err != nil {
		return nil, fmt.Errorf("%s: decoding response: %w", s.name, err)
	}

	ip, err := fam.valid(address)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", s.name, err)
	}
	return ip, nil
}

func (p PublicIP) httpClient() *http.Client {
	if p.client != nil {
		return p.client
	}
	return defaultClient
}

// call returns the body of a 200 response, truncated to maxBodyBytes; any other status is an error whatever the body holds.
func (p PublicIP) call(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	resp, err := p.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %s", resp.Status)
	}

	return io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
}

type ipifyBody struct {
	IP string `json:"ip"`
}

func (f bodyFormat) address(body []byte) (string, error) {
	if f == plainText {
		return strings.TrimSpace(string(body)), nil
	}
	var b ipifyBody
	if err := json.Unmarshal(body, &b); err != nil {
		return "", err
	}
	return b.IP, nil
}

func (fam family) valid(address string) (net.IP, error) {
	if fam == ipv6 {
		return validIPv6(address)
	}
	return validIPv4(address)
}

// validIPv4 returns ip in dotted-quad form, so an IPv4-mapped IPv6 address comes back unmapped; any other IPv6 address wraps ErrInvalidIP.
func validIPv4(ip string) (net.IP, error) {
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.To4() == nil {
		return nil, fmt.Errorf("%w: %q", ErrInvalidIP, ip)
	}
	return parsed.To4(), nil
}

// validIPv6 rejects IPv4 and IPv4-mapped addresses, which To4 converts; the zone of a scoped address is not accepted.
func validIPv6(ip string) (net.IP, error) {
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.To4() != nil {
		return nil, fmt.Errorf("%w: %q", ErrInvalidIPv6, ip)
	}
	return parsed, nil
}
