package pkg

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	productionServer = "https://api.name.com"
	// requestTimeout bounds each request on top of the caller's context.
	requestTimeout = 10 * time.Second
	// maxErrorBodyBytes caps the bytes of a non-200 body copied into the returned error.
	maxErrorBodyBytes = 1024
)

var (
	// errPageNotAdvancing reports a NextPage that does not move past the requested page, which would otherwise loop forever.
	errPageNotAdvancing = errors.New("name.com next page does not advance")
	// errUnexpectedStatus reports a non-200 response; the error text carries the start of name.com's body.
	errUnexpectedStatus = errors.New("name.com unexpected status")
)

// Record is a name.com v4 DNS record; its field names are also the keys of the domains config.
type Record struct {
	// ID is ignored on create and must match the existing record on update.
	ID         int32  `json:"id,omitempty"`
	DomainName string `json:"domainName,omitempty"`
	// Host is relative to DomainName; an apex record has "" or "@".
	Host string `json:"host,omitempty"`
	// Fqdn always ends with "." and is ignored on create.
	Fqdn     string `json:"fqdn,omitempty"`
	Type     string `json:"type,omitempty"`
	Answer   string `json:"answer,omitempty"`
	TTL      uint32 `json:"ttl,omitempty"`
	Priority uint32 `json:"priority,omitempty"`
}

// Domains maps a domain name to its records.
type Domains map[string][]Record

// API calls the name.com v4 API with basic auth; build it with NewAPI.
type API struct {
	username string
	token    string
	// server is the base URL without trailing slash; it is the test seam for the endpoint.
	server string
	client *http.Client
}

// NewAPI returns an API for the production endpoint, authenticating with username and token as the basic auth pair.
func NewAPI(username, token string) API {
	return API{
		username: username,
		token:    token,
		server:   productionServer,
		client:   &http.Client{Timeout: requestTimeout},
	}
}

type listDomainsResponse struct {
	Domains []struct {
		DomainName string `json:"domainName"`
	} `json:"domains"`
	NextPage int32 `json:"nextPage"`
}

type listRecordsResponse struct {
	Records  []Record `json:"records"`
	NextPage int32    `json:"nextPage"`
}

// listDomainNames returns the name of every domain in the account, reading all pages.
func (a API) listDomainNames(ctx context.Context) ([]string, error) {
	var names []string
	for page := int32(1); page != 0; {
		var resp listDomainsResponse
		if err := a.do(ctx, http.MethodGet, "/v4/domains", pageQuery(page), nil, &resp); err != nil {
			return nil, fmt.Errorf("listing domains page %d: %w", page, err)
		}
		for _, d := range resp.Domains {
			names = append(names, d.DomainName)
		}

		next, err := nextPage(page, resp.NextPage)
		if err != nil {
			return nil, err
		}
		page = next
	}
	return names, nil
}

// listRecords returns every record of domain, reading all pages.
func (a API) listRecords(ctx context.Context, domain string) ([]Record, error) {
	var records []Record
	for page := int32(1); page != 0; {
		var resp listRecordsResponse
		if err := a.do(ctx, http.MethodGet, recordsPath(domain), pageQuery(page), nil, &resp); err != nil {
			return nil, fmt.Errorf("listing records of %q page %d: %w", domain, page, err)
		}
		records = append(records, resp.Records...)

		next, err := nextPage(page, resp.NextPage)
		if err != nil {
			return nil, err
		}
		page = next
	}
	return records, nil
}

func (a API) createRecord(ctx context.Context, record Record) error {
	return a.do(ctx, http.MethodPost, recordsPath(record.DomainName), nil, record, nil)
}

func (a API) updateRecord(ctx context.Context, record Record) error {
	path := recordsPath(record.DomainName) + "/" + strconv.FormatInt(int64(record.ID), 10)
	return a.do(ctx, http.MethodPut, path, nil, record, nil)
}

// do sends body as JSON when non-nil and decodes a 200 response into out when non-nil;
// any other status wraps errUnexpectedStatus whatever the body holds.
func (a API) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	var reqBody io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encoding request: %w", err)
		}
		reqBody = bytes.NewReader(data)
	}

	target := a.server + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, method, target, reqBody)
	if err != nil {
		return err
	}
	req.SetBasicAuth(a.username, a.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return statusError(resp)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decoding response: %w", err)
	}
	return nil
}

func statusError(resp *http.Response) error {
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	if err != nil {
		return fmt.Errorf("%w %s (reading body: %w)", errUnexpectedStatus, resp.Status, err)
	}
	return fmt.Errorf("%w %s: %s", errUnexpectedStatus, resp.Status, bytes.TrimSpace(data))
}

// nextPage returns 0 when next is 0, name.com's marker for the last page; a next that does not move past page
// wraps errPageNotAdvancing.
func nextPage(page, next int32) (int32, error) {
	if next != 0 && next <= page {
		return 0, fmt.Errorf("%w: page %d, next %d", errPageNotAdvancing, page, next)
	}
	return next, nil
}

func pageQuery(page int32) url.Values {
	return url.Values{"page": {strconv.FormatInt(int64(page), 10)}}
}

func recordsPath(domain string) string {
	return "/v4/domains/" + url.PathEscape(domain) + "/records"
}
