package opts

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/wouldgo/name-dot-com-updater/pkg"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"go.yaml.in/yaml/v4"
)

// Errors returned by LoadOptions, matchable with errors.Is.
var (
	ErrNoDomains            = errors.New("no domains specified")
	ErrMissingCredentials   = errors.New("missing name dot com credentials")
	ErrMissingDomainsConfig = errors.New("missing domains config file")
	ErrMultipleDocuments    = errors.New("domains config must contain a single yaml document")
	ErrInvalidLogLevel      = errors.New("invalid log level")
)

type nameDotComCredentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// Options holds the resolved configuration; build it with LoadOptions.
type Options struct {
	logEnv   string
	logLevel zapcore.Level
	// logOutput is the logger sink; nil means os.Stderr.
	logOutput zapcore.WriteSyncer

	nameDotComConf nameDotComCredentials
	Domains        pkg.Domains
}

// LoadOptions parses os.Args into flag.CommandLine, so it must be called once per process.
func LoadOptions() (Options, error) {
	return newOptions(flag.CommandLine, os.Args[1:])
}

// API returns a new production name.com API per call, authenticating with the resolved username and password.
func (o Options) API() pkg.API {
	return pkg.NewAPI(o.nameDotComConf.Username, o.nameDotComConf.Password)
}

// Logger builds a new logger per call, JSON only when logEnv equals "production" case-insensitively; the caller owns Sync.
func (o Options) Logger() *zap.Logger {
	var encoder zapcore.Encoder

	if strings.EqualFold(o.logEnv, "production") {
		config := zap.NewProductionEncoderConfig()
		encoder = zapcore.NewJSONEncoder(config)
	} else {
		config := zap.NewDevelopmentEncoderConfig()
		encoder = zapcore.NewConsoleEncoder(config)
	}

	var ws zapcore.WriteSyncer = zapcore.AddSync(os.Stderr)
	if o.logOutput != nil {
		ws = o.logOutput
	}

	core := zapcore.NewCore(encoder, ws, o.logLevel)
	return zap.New(core)
}

// newOptions reads the environment at call time; credential precedence is NAME_DOT_COM_USERNAME with NAME_DOT_COM_PASSWORD
// (only when both are set), then NAME_DOT_COM_CONFS, then flags, and LOG_ENV and LOG_LEVEL override their flags.
func newOptions(fs *flag.FlagSet, args []string) (Options, error) {
	logEnvEnv, logEnvEnvSet := os.LookupEnv("LOG_ENV")
	logLevelEnv, logLevelEnvSet := os.LookupEnv("LOG_LEVEL")

	nameDotComCredEnv, nameDotComCredEnvSet := os.LookupEnv("NAME_DOT_COM_CONFS")

	nameDotComUsernameEnv, nameDotComUsernameEnvSet := os.LookupEnv("NAME_DOT_COM_USERNAME")
	nameDotComPasswordEnv, nameDotComPasswordEnvSet := os.LookupEnv("NAME_DOT_COM_PASSWORD")

	var logEnv, logLevel, nameDotComUsername, nameDotComPassword string

	var domainConfigFilePath string

	fs.StringVar(&logEnv, "log-env", "development", "logging environment type: production, development")
	fs.StringVar(&logLevel, "log-level", "debug", "logging level: debug, info, warn, error, ...")

	fs.StringVar(&domainConfigFilePath, "domains-config", "", "path to the yaml file of domains and records to manage")
	fs.StringVar(&nameDotComUsername, "username", "", "name.com username")
	fs.StringVar(&nameDotComPassword, "password", "", "name.com password")

	if err := fs.Parse(args); err != nil {
		return Options{}, err
	}

	if logEnvEnvSet {
		logEnv = logEnvEnv
	}

	if logLevelEnvSet {
		logLevel = logLevelEnv
	}

	parsedLogLevel, err := zapcore.ParseLevel(logLevel)
	if err != nil {
		return Options{}, fmt.Errorf("%w: %w", ErrInvalidLogLevel, err)
	}

	if nameDotComCredEnvSet {
		nameDotComConfsStruct := nameDotComCredentials{}
		if err := json.Unmarshal([]byte(nameDotComCredEnv), &nameDotComConfsStruct); err != nil {
			return Options{}, fmt.Errorf("decoding NAME_DOT_COM_CONFS: %w", err)
		}
		nameDotComUsername = nameDotComConfsStruct.Username
		nameDotComPassword = nameDotComConfsStruct.Password
	}

	if nameDotComUsernameEnvSet && nameDotComPasswordEnvSet {
		nameDotComUsername = nameDotComUsernameEnv
		nameDotComPassword = nameDotComPasswordEnv
	}

	if nameDotComUsername == "" || nameDotComPassword == "" {
		return Options{}, ErrMissingCredentials
	}

	data, err := os.ReadFile(domainConfigFilePath)
	if errors.Is(err, os.ErrNotExist) {
		return Options{}, ErrMissingDomainsConfig
	}
	if err != nil {
		return Options{}, err
	}

	domains, err := loadDomains(data)
	if err != nil {
		return Options{}, err
	}

	if len(domains) == 0 {
		return Options{}, ErrNoDomains
	}

	return Options{
		logEnv:   logEnv,
		logLevel: parsedLogLevel,
		nameDotComConf: nameDotComCredentials{
			Username: nameDotComUsername,
			Password: nameDotComPassword,
		},
		Domains: domains,
	}, nil
}

// loadDomains sets each record's DomainName to its map key, overriding the file, because CreateRecord needs it,
// and rejects any record that fails pkg.Record.Validate.
// It returns ErrNoDomains when data holds no yaml document (empty, whitespace or comments only)
// and ErrMultipleDocuments when it holds more than one, matching the single-document contract of yaml.Load.
func loadDomains(data []byte) (pkg.Domains, error) {
	loader, err := yaml.NewLoader(bytes.NewReader(data), yaml.WithKnownFields())
	if err != nil {
		return nil, err
	}

	var domains pkg.Domains
	if err := loader.Load(&domains); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, ErrNoDomains
		}
		return nil, err
	}

	var trailing any
	if err := loader.Load(&trailing); !errors.Is(err, io.EOF) {
		if err != nil {
			return nil, err
		}
		return nil, ErrMultipleDocuments
	}

	for domain, records := range domains {
		for i := range records {
			records[i].DomainName = domain
			if err := records[i].Validate(); err != nil {
				return nil, fmt.Errorf("domain %q: %w", domain, err)
			}
		}
	}

	return domains, nil
}
