package publicip

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"go.uber.org/zap"
)

const (
	ipifyHost      = "api.ipify.org"
	amazonHost     = "checkip.amazonaws.com"
	ipify6Host     = "api6.ipify.org"
	icanhazip6Host = "ipv6.icanhazip.com"
)

var (
	errIpifyDown  = errors.New("ipify down")
	errAmazonDown = errors.New("amazon down")
)

// fakeResponse is what fakeTransport answers for one host; a non-nil err replaces the response.
type fakeResponse struct {
	status int
	body   string
	err    error
}

// fakeTransport answers by request host and records each host it was asked for, in order.
type fakeTransport struct {
	responses map[string]fakeResponse
	hits      []string
}

func (f *fakeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	f.hits = append(f.hits, req.URL.Host)

	r, ok := f.responses[req.URL.Host]
	if !ok {
		return nil, fmt.Errorf("unexpected host %q", req.URL.Host)
	}
	if r.err != nil {
		return nil, r.err
	}

	resp := &http.Response{
		StatusCode: r.status,
		Status:     fmt.Sprintf("%d %s", r.status, http.StatusText(r.status)),
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(r.body)),
		Request:    req,
	}
	return resp, nil
}

func newPublicIP(transport *fakeTransport) PublicIP {
	client := &http.Client{Transport: transport}
	return PublicIP{client: client}
}

func TestGetSkipsFallbackWhenIpifySucceeds(t *testing.T) {
	transport := &fakeTransport{responses: map[string]fakeResponse{
		ipifyHost:  {status: http.StatusOK, body: `{"ip":"198.51.100.1"}`},
		amazonHost: {status: http.StatusOK, body: "203.0.113.7\n"},
	}}

	got, err := newPublicIP(transport).Get(t.Context(), zap.NewNop())
	if err != nil || got.String() != "198.51.100.1" {
		t.Fatalf("Get() = %q, %v; want 198.51.100.1", got, err)
	}
	if len(transport.hits) != 1 || transport.hits[0] != ipifyHost {
		t.Errorf("hosts asked = %v; want only %s", transport.hits, ipifyHost)
	}
}

func TestGetReturnsFallbackAddressWhenIpifyFails(t *testing.T) {
	ipifyFailures := map[string]fakeResponse{
		"transport error":           {err: errIpifyDown},
		"non-200 with valid answer": {status: http.StatusServiceUnavailable, body: `{"ip":"198.51.100.1"}`},
		"ipv6 answer":               {status: http.StatusOK, body: `{"ip":"2001:db8::1"}`},
	}

	for name, ipifyResponse := range ipifyFailures {
		t.Run(name, func(t *testing.T) {
			transport := &fakeTransport{responses: map[string]fakeResponse{
				ipifyHost:  ipifyResponse,
				amazonHost: {status: http.StatusOK, body: "203.0.113.7\n"},
			}}

			got, err := newPublicIP(transport).Get(t.Context(), zap.NewNop())
			if err != nil || got.String() != "203.0.113.7" {
				t.Errorf("Get() = %q, %v; want 203.0.113.7", got, err)
			}
		})
	}
}

func TestGetJoinsBothCausesWhenAllSourcesFail(t *testing.T) {
	transport := &fakeTransport{responses: map[string]fakeResponse{
		ipifyHost:  {err: errIpifyDown},
		amazonHost: {err: errAmazonDown},
	}}

	_, err := newPublicIP(transport).Get(t.Context(), zap.NewNop())
	if !errors.Is(err, errIpifyDown) || !errors.Is(err, errAmazonDown) {
		t.Errorf("Get() error = %v; want both %v and %v", err, errIpifyDown, errAmazonDown)
	}
}

func TestGetRejectsFallbackNon200EvenWithValidBody(t *testing.T) {
	transport := &fakeTransport{responses: map[string]fakeResponse{
		ipifyHost:  {err: errIpifyDown},
		amazonHost: {status: http.StatusInternalServerError, body: "203.0.113.7\n"},
	}}

	got, err := newPublicIP(transport).Get(t.Context(), zap.NewNop())
	if err == nil {
		t.Errorf("Get() = %q, nil; want an error", got)
	}
}

func TestGetHonorsCallerContext(t *testing.T) {
	transport := &fakeTransport{responses: map[string]fakeResponse{
		ipifyHost:  {status: http.StatusOK, body: `{"ip":"198.51.100.1"}`},
		amazonHost: {status: http.StatusOK, body: "203.0.113.7\n"},
	}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := newPublicIP(transport).Get(ctx, zap.NewNop())
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Get() error = %v; want context.Canceled", err)
	}
}

func TestValidIPv4AcceptsOnlyIPv4AndUnmapsIt(t *testing.T) {
	valid := map[string]string{
		"93.184.216.34":        "93.184.216.34",
		"::ffff:93.184.216.34": "93.184.216.34",
	}
	for in, want := range valid {
		got, err := validIPv4(in)
		if err != nil || got.String() != want || len(got) != 4 {
			t.Errorf("validIPv4(%q) = %v, %v; want 4-byte %q", in, got, err, want)
		}
	}

	for _, in := range []string{"", "not-an-ip", "2001:db8::1", "<html>"} {
		if _, err := validIPv4(in); !errors.Is(err, ErrInvalidIP) {
			t.Errorf("validIPv4(%q) error = %v; want ErrInvalidIP", in, err)
		}
	}
}

func TestGetIPv6RejectsIPv4AndFallsBack(t *testing.T) {
	transport := &fakeTransport{responses: map[string]fakeResponse{
		ipify6Host:     {status: http.StatusOK, body: `{"ip":"198.51.100.1"}`},
		icanhazip6Host: {status: http.StatusOK, body: "2001:db8::1\n"},
	}}

	got, err := newPublicIP(transport).GetIPv6(t.Context(), zap.NewNop())
	if err != nil || got.String() != "2001:db8::1" {
		t.Errorf("GetIPv6() = %v, %v; want 2001:db8::1", got, err)
	}
}

func TestValidIPv6RejectsIPv4AndMappedAddresses(t *testing.T) {
	if got, err := validIPv6("2001:db8::1"); err != nil || got.String() != "2001:db8::1" {
		t.Errorf("validIPv6(2001:db8::1) = %v, %v", got, err)
	}
	for _, in := range []string{"", "not-an-ip", "93.184.216.34", "::ffff:93.184.216.34"} {
		if _, err := validIPv6(in); !errors.Is(err, ErrInvalidIPv6) {
			t.Errorf("validIPv6(%q) error = %v; want ErrInvalidIPv6", in, err)
		}
	}
}
