package pkg

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"

	"go.uber.org/zap"
)

const (
	// RecordTTL is the TTL written on every managed record; 300 is the minimum name.com accepts.
	RecordTTL uint32 = 300

	// apexHost is the name.com alias for the empty host of an apex record.
	apexHost = "@"
)

// Record types this updater manages; Type is compared literally, so the config must spell them in upper case.
const (
	TypeA     = "A"
	TypeAAAA  = "AAAA"
	TypeCNAME = "CNAME"
	TypeTXT   = "TXT"
)

var (
	// ErrUnsupportedType reports a configured record whose Type is none of TypeA, TypeAAAA, TypeCNAME and TypeTXT.
	ErrUnsupportedType = errors.New("unsupported record type")
	// ErrMissingAnswer reports a CNAME or TXT record configured without the fixed Answer it must hold.
	ErrMissingAnswer = errors.New("missing answer")
	// ErrUnexpectedAnswer reports an A or AAAA record configured with an Answer, which the public address would override.
	ErrUnexpectedAnswer = errors.New("answer not allowed, it is the public address")
	// ErrNoIPv4 reports an A record to write while the public IPv4 is unknown.
	ErrNoIPv4 = errors.New("public ipv4 address unavailable")
	// ErrNoIPv6 reports an AAAA record to write while the public IPv6 is unknown.
	ErrNoIPv6 = errors.New("public ipv6 address unavailable")
)

// Addresses holds the public addresses written into A and AAAA records; a nil address fails only the first record
// that needs it, wrapping the lookup error kept beside it.
type Addresses struct {
	IPv4    net.IP
	IPv4Err error
	IPv6    net.IP
	IPv6Err error
}

// Validate checks r as read from the domains config: CNAME and TXT need a fixed Answer, A and AAAA must not have one.
func (r Record) Validate() error {
	switch r.Type {
	case TypeA, TypeAAAA:
		if r.Answer != "" {
			return fmt.Errorf("%s %q: %w", r.Type, r.Host, ErrUnexpectedAnswer)
		}
	case TypeCNAME, TypeTXT:
		if r.Answer == "" {
			return fmt.Errorf("%s %q: %w", r.Type, r.Host, ErrMissingAnswer)
		}
	default:
		return fmt.Errorf("%q %q: %w", r.Type, r.Host, ErrUnsupportedType)
	}
	return nil
}

// ListDomains returns the records of each wanted domain found in the account, matching names literally; only wanted's keys are read.
// Wanted domains missing from the account are left out without error.
func (a API) ListDomains(ctx context.Context, wanted Domains) (Domains, error) {
	names, err := a.listDomainNames(ctx)
	if err != nil {
		return nil, err
	}

	toReturn := make(Domains, len(wanted))
	for _, name := range names {
		if _, ok := wanted[name]; !ok {
			continue
		}
		records, err := a.listRecords(ctx, name)
		if err != nil {
			return nil, err
		}
		toReturn[name] = records
	}
	return toReturn, nil
}

// Reconcile makes every wanted record of the domains found in the account hold its answer and RecordTTL, creating the
// missing ones. Domains go in name order and the first error stops the run, so records before it stay written.
func (a API) Reconcile(ctx context.Context, logger *zap.Logger, wanted Domains, addrs Addresses) error {
	remote, err := a.ListDomains(ctx, wanted)
	if err != nil {
		return err
	}

	for _, domain := range slices.Sorted(maps.Keys(remote)) {
		logger.Info("handling", zap.String("domain", domain), zap.Int("records", len(remote[domain])))
		for _, record := range wanted[domain] {
			if err := a.reconcileRecord(ctx, logger, remote[domain], record, addrs); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a API) reconcileRecord(ctx context.Context, logger *zap.Logger, remote []Record, record Record, addrs Addresses) error {
	answer, err := answerFor(record, addrs)
	if err != nil {
		return fmt.Errorf("%s %q of %q: %w", record.Type, record.Host, record.DomainName, err)
	}

	existing, found := Find(remote, record)
	if !found {
		logger.Info("creating record", zap.Any("record", record), zap.String("answer", answer))
		return a.CreateRecord(ctx, record, answer)
	}
	if existing.TTL == RecordTTL && sameAnswer(existing.Type, existing.Answer, answer) {
		logger.Info("record unchanged", zap.String("fqdn", existing.Fqdn), zap.String("type", existing.Type))
		return nil
	}
	logger.Info("updating record", zap.Any("record", existing), zap.String("answer", answer))
	return a.UpdateRecord(ctx, existing, answer)
}

// answerFor returns the public address for A and AAAA records and the configured Answer for the other types.
func answerFor(record Record, addrs Addresses) (string, error) {
	switch record.Type {
	case TypeA:
		if addrs.IPv4 == nil {
			return "", errors.Join(ErrNoIPv4, addrs.IPv4Err)
		}
		return addrs.IPv4.String(), nil
	case TypeAAAA:
		if addrs.IPv6 == nil {
			return "", errors.Join(ErrNoIPv6, addrs.IPv6Err)
		}
		return addrs.IPv6.String(), nil
	default:
		return record.Answer, nil
	}
}

// sameAnswer compares A and AAAA answers as addresses and CNAME answers as case-insensitive names with or without
// the trailing dot, so a different spelling of the same value is not rewritten; TXT answers are compared literally.
func sameAnswer(recordType, current, want string) bool {
	switch recordType {
	case TypeA, TypeAAAA:
		currentIP := net.ParseIP(current)
		return currentIP != nil && currentIP.Equal(net.ParseIP(want))
	case TypeCNAME:
		return strings.EqualFold(strings.TrimSuffix(current, "."), strings.TrimSuffix(want, "."))
	default:
		return current == want
	}
}

// UpdateRecord rewrites record with answer and RecordTTL; record.ID and record.DomainName must identify an existing record.
func (a API) UpdateRecord(ctx context.Context, record Record, answer string) error {
	if err := a.updateRecord(ctx, withAnswer(record, answer)); err != nil {
		return fmt.Errorf("updating record %+v: %w", record, err)
	}
	return nil
}

// CreateRecord creates record with answer and RecordTTL; record.DomainName must be set because name.com ignores Fqdn on create.
func (a API) CreateRecord(ctx context.Context, record Record, answer string) error {
	if err := a.createRecord(ctx, withAnswer(record, answer)); err != nil {
		return fmt.Errorf("creating record %+v: %w", record, err)
	}
	return nil
}

// withAnswer copies the identifying fields of record and sets answer and RecordTTL.
func withAnswer(record Record, answer string) Record {
	return Record{
		ID:         record.ID,
		Type:       record.Type,
		Host:       record.Host,
		DomainName: record.DomainName,
		Fqdn:       record.Fqdn,
		Answer:     answer,
		TTL:        RecordTTL,
		Priority:   record.Priority,
	}
}

// Find returns the first record in slice with val's Type and Host, treating "" and "@" as the same apex host; a TXT
// record must also have val's Answer, since one host can hold several. Fqdn is ignored because config records lack it.
func Find(slice []Record, val Record) (Record, bool) {
	i := slices.IndexFunc(slice, val.sameName)
	if i < 0 {
		return Record{}, false
	}
	return slice[i], true
}

func (r Record) sameName(other Record) bool {
	if r.Type != other.Type || normalizeHost(r.Host) != normalizeHost(other.Host) {
		return false
	}
	return r.Type != TypeTXT || r.Answer == other.Answer
}

func normalizeHost(host string) string {
	if host == apexHost {
		return ""
	}
	return host
}
