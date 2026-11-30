package pkg

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.uber.org/zap"
)

const (
	testUsername = "u"
	testToken    = "t"
)

func TestFindMatchesOnTypeAndHostWithApexAliases(t *testing.T) {
	remote := []Record{
		{ID: 1, Host: "", Type: "A", Fqdn: "example.org."},
		{ID: 2, Host: "www", Type: "A", Fqdn: "www.example.org."},
		{ID: 3, Host: "www", Type: "AAAA", Fqdn: "www.example.org."},
	}

	cases := []struct {
		name   string
		want   Record
		wantID int32
		found  bool
	}{
		{name: "config record without fqdn", want: Record{Host: "www", Type: "A"}, wantID: 2, found: true},
		{name: "type disambiguates same host", want: Record{Host: "www", Type: "AAAA"}, wantID: 3, found: true},
		{name: "@ matches empty apex host", want: Record{Host: "@", Type: "A"}, wantID: 1, found: true},
		{name: "absent record", want: Record{Host: "mail", Type: "A"}, found: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Find(remote, tc.want)
			if ok != tc.found || got.ID != tc.wantID {
				t.Errorf("Find(%+v) = %+v, %v; want ID %d, %v", tc.want, got, ok, tc.wantID, tc.found)
			}
		})
	}
}

func TestWithAnswerKeepsIdentityAndSetsAnswerAndTTL(t *testing.T) {
	record := Record{
		ID: 7, DomainName: "example.org", Host: "www", Fqdn: "www.example.org.",
		Type: "A", Answer: "198.51.100.1", TTL: 3600, Priority: 5,
	}

	got := withAnswer(record, "203.0.113.7")

	want := record
	want.Answer = "203.0.113.7"
	want.TTL = RecordTTL
	if got != want {
		t.Errorf("withAnswer() = %+v; want %+v", got, want)
	}
}

// writeRequest is a create or update call received by fakeNameCom.
type writeRequest struct {
	method string
	path   string
	record Record
}

// fakeNameCom serves the account domains and their records, answering 401 to any request without the test credentials.
type fakeNameCom struct {
	records map[string][]Record
	// pageSize splits each sorted listing into 1-based pages; zero serves it all on one page.
	pageSize int
	// failWith, when non-zero, is the status of every authenticated response.
	failWith int
	// hits records the path of each records listing, in order.
	hits []string
	// writes records each create and update, in order.
	writes []writeRequest
}

func (f *fakeNameCom) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if user, token, ok := r.BasicAuth(); !ok || user != testUsername || token != testToken {
		http.Error(w, `{"message":"Unauthenticated"}`, http.StatusUnauthorized)
		return
	}
	if f.failWith != 0 {
		http.Error(w, `{"message":"Permission Denied"}`, f.failWith)
		return
	}

	page, err := requestedPage(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if r.URL.Path == "/v4/domains" {
		var resp listDomainsResponse
		names, next := paginate(slices.Sorted(maps.Keys(f.records)), page, f.pageSize)
		for _, name := range names {
			resp.Domains = append(resp.Domains, struct {
				DomainName string `json:"domainName"`
			}{DomainName: name})
		}
		resp.NextPage = next
		writeJSON(w, resp)
		return
	}

	for name, records := range f.records {
		path := "/v4/domains/" + name + "/records"
		if r.Method != http.MethodGet && strings.HasPrefix(r.URL.Path, path) {
			f.recordWrite(w, r, name)
			return
		}
		if r.URL.Path == path {
			f.hits = append(f.hits, r.URL.Path)
			var resp listRecordsResponse
			resp.Records, resp.NextPage = paginate(records, page, f.pageSize)
			writeJSON(w, resp)
			return
		}
	}
	http.NotFound(w, r)
}

// recordWrite applies a create or update to the served records, so a later listing reflects it.
func (f *fakeNameCom) recordWrite(w http.ResponseWriter, r *http.Request, domain string) {
	var record Record
	if err := json.NewDecoder(r.Body).Decode(&record); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.writes = append(f.writes, writeRequest{method: r.Method, path: r.URL.Path, record: record})

	records := f.records[domain]
	if r.Method == http.MethodPost {
		record.ID = int32(1000 + len(f.writes))
		records = append(records, record)
	} else if i := slices.IndexFunc(records, func(e Record) bool { return e.ID == record.ID }); i >= 0 {
		records[i] = record
	}
	f.records[domain] = records
	writeJSON(w, record)
}

// requestedPage returns the 1-based page query, or 1 when absent.
func requestedPage(r *http.Request) (int, error) {
	p := r.URL.Query().Get("page")
	if p == "" {
		return 1, nil
	}
	return strconv.Atoi(p)
}

// paginate returns page of items and the next page, zero on the last page as name.com does.
func paginate[T any](items []T, page, size int) ([]T, int32) {
	if size == 0 {
		size = max(len(items), 1)
	}
	start := min((page-1)*size, len(items))
	end := min(start+size, len(items))
	if end < len(items) {
		return items[start:end], int32(page + 1)
	}
	return items[start:end], 0
}

// stuckPager answers every request with NextPage 1, a page that never advances.
type stuckPager struct{}

func (stuckPager) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, listDomainsResponse{NextPage: 1})
}

func newAPI(t *testing.T, handler http.Handler) API {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return API{username: testUsername, token: testToken, server: srv.URL, client: srv.Client()}
}

func writeJSON(w http.ResponseWriter, v any) {
	if err := json.NewEncoder(w).Encode(v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func TestListDomainsReturnsOnlyWantedDomainsInAccount(t *testing.T) {
	www := Record{ID: 1, DomainName: "example.org", Host: "www", Type: "A"}
	fake := &fakeNameCom{records: map[string][]Record{
		"example.org": {www},
		"other.org":   {{ID: 2, DomainName: "other.org", Host: "www", Type: "A"}},
	}}
	wanted := Domains{"example.org": nil, "missing.org": nil}

	got, err := newAPI(t, fake).ListDomains(t.Context(), wanted)
	if err != nil {
		t.Fatalf("ListDomains() error = %v", err)
	}
	if len(got) != 1 || !slices.Equal(got["example.org"], []Record{www}) {
		t.Errorf("ListDomains() = %+v; want only example.org -> [%+v]", got, www)
	}
	if !slices.Equal(fake.hits, []string{"/v4/domains/example.org/records"}) {
		t.Errorf("records requested for %v; want only example.org", fake.hits)
	}
}

func TestListDomainsReadsEveryPage(t *testing.T) {
	last := Record{ID: 3, DomainName: "c.org", Host: "www", Type: "A"}
	fake := &fakeNameCom{pageSize: 1, records: map[string][]Record{
		"a.org": nil,
		"b.org": nil,
		"c.org": {last},
	}}

	got, err := newAPI(t, fake).ListDomains(t.Context(), Domains{"c.org": nil})
	if err != nil {
		t.Fatalf("ListDomains() error = %v", err)
	}
	if len(got) != 1 || !slices.Equal(got["c.org"], []Record{last}) {
		t.Errorf("ListDomains() = %+v; want only c.org from the last page", got)
	}
}

func TestListDomainsReadsEveryPageOfRecords(t *testing.T) {
	records := []Record{
		{ID: 1, DomainName: "example.org", Host: "a", Type: "A"},
		{ID: 2, DomainName: "example.org", Host: "b", Type: "A"},
		{ID: 3, DomainName: "example.org", Host: "c", Type: "A"},
	}
	fake := &fakeNameCom{pageSize: 2, records: map[string][]Record{"example.org": records}}

	got, err := newAPI(t, fake).ListDomains(t.Context(), Domains{"example.org": nil})
	if err != nil {
		t.Fatalf("ListDomains() error = %v", err)
	}
	if !slices.Equal(got["example.org"], records) {
		t.Errorf("records = %+v; want all %d across pages", got["example.org"], len(records))
	}
}

func TestListDomainsFailsWhenNextPageDoesNotAdvance(t *testing.T) {
	_, err := newAPI(t, stuckPager{}).ListDomains(t.Context(), Domains{"example.org": nil})
	if !errors.Is(err, errPageNotAdvancing) {
		t.Errorf("ListDomains() error = %v; want %v", err, errPageNotAdvancing)
	}
}

func TestNon200FailsWithNameComMessage(t *testing.T) {
	fake := &fakeNameCom{failWith: http.StatusForbidden}

	_, err := newAPI(t, fake).ListDomains(t.Context(), Domains{"example.org": nil})
	if !errors.Is(err, errUnexpectedStatus) || !strings.Contains(err.Error(), "Permission Denied") {
		t.Errorf("ListDomains() error = %v; want %v carrying the name.com message", err, errUnexpectedStatus)
	}
}

func TestWritesTargetTheRecordEndpointWithAnswerAndTTL(t *testing.T) {
	record := Record{ID: 7, DomainName: "example.org", Host: "www", Type: "A", TTL: 3600}
	cases := []struct {
		name   string
		call   func(API, context.Context, Record, string) error
		method string
		path   string
	}{
		{name: "create", call: API.CreateRecord, method: http.MethodPost, path: "/v4/domains/example.org/records"},
		{name: "update", call: API.UpdateRecord, method: http.MethodPut, path: "/v4/domains/example.org/records/7"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeNameCom{records: map[string][]Record{"example.org": nil}}

			if err := tc.call(newAPI(t, fake), t.Context(), record, "203.0.113.7"); err != nil {
				t.Fatalf("%s error = %v", tc.name, err)
			}

			want := writeRequest{method: tc.method, path: tc.path, record: withAnswer(record, "203.0.113.7")}
			if len(fake.writes) != 1 || fake.writes[0] != want {
				t.Errorf("writes = %+v; want [%+v]", fake.writes, want)
			}
		})
	}
}

func TestCallsHonorCallerContext(t *testing.T) {
	fake := &fakeNameCom{records: map[string][]Record{"example.org": nil}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := newAPI(t, fake).ListDomains(ctx, Domains{"example.org": nil})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("ListDomains() error = %v; want context.Canceled", err)
	}
}

func TestReconcileConvergesAndSecondRunIsNoOp(t *testing.T) {
	const domain = "example.org"
	otherTXT := Record{ID: 6, DomainName: domain, Host: "", Type: TypeTXT, Answer: "google-site-verification=x", TTL: 3600}
	fake := &fakeNameCom{records: map[string][]Record{domain: {
		{ID: 1, DomainName: domain, Host: "www", Type: TypeA, Answer: "198.51.100.1", TTL: RecordTTL},
		{ID: 2, DomainName: domain, Host: "", Type: TypeAAAA, Answer: "2001:DB8:0:0::1", TTL: RecordTTL},
		{ID: 3, DomainName: domain, Host: "docs", Type: TypeCNAME, Answer: "GHS.example.net.", TTL: RecordTTL},
		{ID: 4, DomainName: domain, Host: "blog", Type: TypeCNAME, Answer: "old.example.net", TTL: RecordTTL},
		{ID: 5, DomainName: domain, Host: "", Type: TypeTXT, Answer: "v=spf1 -all", TTL: 3600},
		otherTXT,
	}}}
	wanted := Domains{domain: {
		{DomainName: domain, Host: "www", Type: TypeA},
		{DomainName: domain, Host: "home", Type: TypeA},
		{DomainName: domain, Host: "@", Type: TypeAAAA},
		{DomainName: domain, Host: "docs", Type: TypeCNAME, Answer: "ghs.example.net"},
		{DomainName: domain, Host: "blog", Type: TypeCNAME, Answer: "new.example.net"},
		{DomainName: domain, Host: "@", Type: TypeTXT, Answer: "v=spf1 -all"},
		{DomainName: domain, Host: "@", Type: TypeTXT, Answer: "hello=world"},
	}}
	addrs := Addresses{IPv4: net.ParseIP("203.0.113.7").To4(), IPv6: net.ParseIP("2001:db8::1")}
	api := newAPI(t, fake)

	if err := api.Reconcile(t.Context(), zap.NewNop(), wanted, addrs); err != nil {
		t.Fatalf("first Reconcile() error = %v", err)
	}

	wantAnswers := map[string]string{
		"A www": "203.0.113.7", "A home": "203.0.113.7", "AAAA ": "2001:DB8:0:0::1",
		"CNAME docs": "GHS.example.net.", "CNAME blog": "new.example.net",
	}
	for _, r := range fake.records[domain] {
		if want, ok := wantAnswers[r.Type+" "+r.Host]; ok && (r.Answer != want || r.TTL != RecordTTL) {
			t.Errorf("record %s %q = %q ttl %d; want %q ttl %d", r.Type, r.Host, r.Answer, r.TTL, want, RecordTTL)
		}
	}
	if r, ok := Find(fake.records[domain], Record{Host: "www", Type: TypeA}); !ok || r.ID != 1 {
		t.Errorf("www A = %+v, %v; want updated in place with ID 1", r, ok)
	}
	if r, _ := Find(fake.records[domain], Record{Host: "", Type: TypeTXT, Answer: "v=spf1 -all"}); r.ID != 5 || r.TTL != RecordTTL {
		t.Errorf("TXT v=spf1 = %+v; want ID 5 with TTL rewritten to %d", r, RecordTTL)
	}
	if _, ok := Find(fake.records[domain], Record{Host: "", Type: TypeTXT, Answer: "hello=world"}); !ok {
		t.Error("TXT hello=world not created")
	}
	if r, _ := Find(fake.records[domain], otherTXT); r != otherTXT {
		t.Errorf("unmanaged TXT = %+v; want untouched %+v", r, otherTXT)
	}

	writes := len(fake.writes)
	if err := api.Reconcile(t.Context(), zap.NewNop(), wanted, addrs); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}
	if extra := fake.writes[writes:]; len(extra) != 0 {
		t.Errorf("second Reconcile() wrote %+v; want no writes", extra)
	}
}

func TestReconcileFailsOnlyAtFirstRecordNeedingMissingAddress(t *testing.T) {
	const domain = "example.org"
	errLookup := errors.New("lookup failed")
	ipv4 := net.ParseIP("203.0.113.7").To4()

	cases := []struct {
		name       string
		records    []Record
		addrs      Addresses
		wantErrs   []error
		wantWrites int
	}{
		{
			name:       "no ipv4 with cname only",
			records:    []Record{{DomainName: domain, Host: "docs", Type: TypeCNAME, Answer: "ghs.example.net"}},
			addrs:      Addresses{IPv4Err: errLookup, IPv6Err: errLookup},
			wantWrites: 1,
		},
		{
			name:     "no ipv4 with a record",
			records:  []Record{{DomainName: domain, Host: "www", Type: TypeA}},
			addrs:    Addresses{IPv4Err: errLookup},
			wantErrs: []error{ErrNoIPv4, errLookup},
		},
		{
			name: "no ipv6 fails at the aaaa after writing the a",
			records: []Record{
				{DomainName: domain, Host: "www", Type: TypeA},
				{DomainName: domain, Host: "www", Type: TypeAAAA},
			},
			addrs:      Addresses{IPv4: ipv4, IPv6Err: errLookup},
			wantErrs:   []error{ErrNoIPv6, errLookup},
			wantWrites: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeNameCom{records: map[string][]Record{domain: nil}}

			err := newAPI(t, fake).Reconcile(t.Context(), zap.NewNop(), Domains{domain: tc.records}, tc.addrs)

			if len(tc.wantErrs) == 0 && err != nil {
				t.Fatalf("Reconcile() error = %v; want nil", err)
			}
			for _, want := range tc.wantErrs {
				if !errors.Is(err, want) {
					t.Errorf("Reconcile() error = %v; want it to wrap %v", err, want)
				}
			}
			if len(fake.writes) != tc.wantWrites {
				t.Errorf("writes = %+v; want %d", fake.writes, tc.wantWrites)
			}
		})
	}
}

func TestValidateRequiresAnswerOnlyForFixedValueTypes(t *testing.T) {
	cases := []struct {
		record  Record
		wantErr error
	}{
		{record: Record{Type: TypeA}},
		{record: Record{Type: TypeAAAA}},
		{record: Record{Type: TypeCNAME, Answer: "ghs.example.net"}},
		{record: Record{Type: TypeTXT, Answer: "v=spf1 -all"}},
		{record: Record{Type: TypeA, Answer: "198.51.100.1"}, wantErr: ErrUnexpectedAnswer},
		{record: Record{Type: TypeAAAA, Answer: "2001:db8::1"}, wantErr: ErrUnexpectedAnswer},
		{record: Record{Type: TypeCNAME}, wantErr: ErrMissingAnswer},
		{record: Record{Type: TypeTXT}, wantErr: ErrMissingAnswer},
		{record: Record{Type: "MX", Answer: "mail.example.org"}, wantErr: ErrUnsupportedType},
		{record: Record{Type: "aaaa"}, wantErr: ErrUnsupportedType},
	}

	for _, tc := range cases {
		err := tc.record.Validate()
		if (tc.wantErr == nil && err != nil) || !errors.Is(err, tc.wantErr) {
			t.Errorf("Validate(%+v) = %v; want %v", tc.record, err, tc.wantErr)
		}
	}
}
