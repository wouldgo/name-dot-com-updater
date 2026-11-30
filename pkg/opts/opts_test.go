package opts

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/wouldgo/name-dot-com-updater/pkg"
	"go.uber.org/zap/zapcore"
)

const validDomains = `
example.org:
  - host: www
    type: A
`

var envKeys = []string{
	"LOG_ENV",
	"LOG_LEVEL",
	"NAME_DOT_COM_CONFS",
	"NAME_DOT_COM_USERNAME",
	"NAME_DOT_COM_PASSWORD",
}

// setEnv unsets every variable newOptions reads, then sets env; t.Setenv restores the originals.
func setEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, k := range envKeys {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
}

func writeDomains(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "domains.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func parse(t *testing.T, env map[string]string, args ...string) (Options, error) {
	t.Helper()
	setEnv(t, env)
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	return newOptions(fs, args)
}

func TestCredentialsPrecedenceIsUserPassEnvThenConfsEnvThenFlags(t *testing.T) {
	cases := []struct {
		name  string
		env   map[string]string
		flags []string
		want  nameDotComCredentials
	}{
		{
			name:  "flags only",
			flags: []string{"-username", "fu", "-password", "fp"},
			want:  nameDotComCredentials{Username: "fu", Password: "fp"},
		},
		{
			name:  "confs env overrides flags",
			env:   map[string]string{"NAME_DOT_COM_CONFS": `{"username":"cu","password":"cp"}`},
			flags: []string{"-username", "fu", "-password", "fp"},
			want:  nameDotComCredentials{Username: "cu", Password: "cp"},
		},
		{
			name: "user/pass env overrides confs env",
			env: map[string]string{
				"NAME_DOT_COM_CONFS":    `{"username":"cu","password":"cp"}`,
				"NAME_DOT_COM_USERNAME": "eu",
				"NAME_DOT_COM_PASSWORD": "ep",
			},
			flags: []string{"-username", "fu", "-password", "fp"},
			want:  nameDotComCredentials{Username: "eu", Password: "ep"},
		},
		{
			name:  "username env without password env is ignored",
			env:   map[string]string{"NAME_DOT_COM_USERNAME": "eu"},
			flags: []string{"-username", "fu", "-password", "fp"},
			want:  nameDotComCredentials{Username: "fu", Password: "fp"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"-domains-config", writeDomains(t, validDomains)}, tc.flags...)
			got, err := parse(t, tc.env, args...)
			if err != nil {
				t.Fatalf("newOptions() error = %v", err)
			}
			if got.nameDotComConf != tc.want {
				t.Errorf("credentials = %+v; want %+v", got.nameDotComConf, tc.want)
			}
		})
	}
}

func TestLogSettingsEnvOverridesFlags(t *testing.T) {
	env := map[string]string{"LOG_ENV": "production", "LOG_LEVEL": "error"}
	got, err := parse(t, env,
		"-domains-config", writeDomains(t, validDomains),
		"-username", "u", "-password", "p",
		"-log-env", "development", "-log-level", "debug",
	)
	if err != nil {
		t.Fatalf("newOptions() error = %v", err)
	}
	if got.logEnv != "production" || got.logLevel != zapcore.ErrorLevel {
		t.Errorf("logEnv, logLevel = %q, %v; want production, error", got.logEnv, got.logLevel)
	}
}

func TestDomainsAreLoadedWithDomainNameFromKey(t *testing.T) {
	got, err := parse(t, nil,
		"-domains-config", writeDomains(t, validDomains),
		"-username", "u", "-password", "p",
	)
	if err != nil {
		t.Fatalf("newOptions() error = %v", err)
	}
	want := []pkg.Record{{DomainName: "example.org", Host: "www", Type: "A"}}
	if r := got.Domains["example.org"]; len(got.Domains) != 1 || len(r) != 1 || r[0] != want[0] {
		t.Errorf("domains = %+v; want example.org -> %+v", got.Domains, want)
	}
}

func TestInvalidConfigurationIsRejected(t *testing.T) {
	creds := []string{"-username", "u", "-password", "p"}

	cases := []struct {
		name    string
		env     map[string]string
		args    func(t *testing.T) []string
		wantErr error
	}{
		{
			name:    "no credentials",
			args:    func(t *testing.T) []string { return []string{"-domains-config", writeDomains(t, validDomains)} },
			wantErr: ErrMissingCredentials,
		},
		{
			name: "password missing",
			args: func(t *testing.T) []string {
				return []string{"-domains-config", writeDomains(t, validDomains), "-username", "u"}
			},
			wantErr: ErrMissingCredentials,
		},
		{
			name: "confs env with empty password",
			env:  map[string]string{"NAME_DOT_COM_CONFS": `{"username":"cu"}`},
			args: func(t *testing.T) []string {
				return append([]string{"-domains-config", writeDomains(t, validDomains)}, creds...)
			},
			wantErr: ErrMissingCredentials,
		},
		{
			name:    "domains config not set",
			args:    func(t *testing.T) []string { return creds },
			wantErr: ErrMissingDomainsConfig,
		},
		{
			name: "domains config does not exist",
			args: func(t *testing.T) []string {
				return append([]string{"-domains-config", filepath.Join(t.TempDir(), "missing.yaml")}, creds...)
			},
			wantErr: ErrMissingDomainsConfig,
		},
		{
			name: "log level is not valid",
			env:  map[string]string{"LOG_LEVEL": "verbose"},
			args: func(t *testing.T) []string {
				return append([]string{"-domains-config", writeDomains(t, validDomains)}, creds...)
			},
			wantErr: ErrInvalidLogLevel,
		},
		{
			name: "domains config is empty",
			args: func(t *testing.T) []string {
				return append([]string{"-domains-config", writeDomains(t, "")}, creds...)
			},
			wantErr: ErrNoDomains,
		},
		{
			name: "domains config is whitespace only",
			args: func(t *testing.T) []string {
				return append([]string{"-domains-config", writeDomains(t, " \n\t\n")}, creds...)
			},
			wantErr: ErrNoDomains,
		},
		{
			name: "domains config is comments only",
			args: func(t *testing.T) []string {
				return append([]string{"-domains-config", writeDomains(t, "# nothing yet\n")}, creds...)
			},
			wantErr: ErrNoDomains,
		},
		{
			name: "domains config has multiple documents",
			args: func(t *testing.T) []string {
				return append([]string{"-domains-config", writeDomains(t, validDomains+"---\n"+validDomains)}, creds...)
			},
			wantErr: ErrMultipleDocuments,
		},
		{
			name: "domains config is an empty mapping",
			args: func(t *testing.T) []string {
				return append([]string{"-domains-config", writeDomains(t, "{}\n")}, creds...)
			},
			wantErr: ErrNoDomains,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parse(t, tc.env, tc.args(t)...)
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("newOptions() error = %v; want %v", err, tc.wantErr)
			}
		})
	}
}

func TestMalformedInputIsRejected(t *testing.T) {
	creds := []string{"-username", "u", "-password", "p"}

	t.Run("confs env is not json", func(t *testing.T) {
		env := map[string]string{"NAME_DOT_COM_CONFS": "not-json"}
		if _, err := parse(t, env, "-domains-config", writeDomains(t, validDomains)); err == nil {
			t.Error("newOptions() error = nil; want decoding error")
		}
	})

	t.Run("domains config has unknown field", func(t *testing.T) {
		path := writeDomains(t, "example.org:\n  - bogus: 1\n")
		if _, err := parse(t, nil, append([]string{"-domains-config", path}, creds...)...); err == nil {
			t.Error("newOptions() error = nil; want unknown field error")
		}
	})
}

func TestLoggerUsesJSONOnlyForProductionEnv(t *testing.T) {
	cases := []struct {
		logEnv   string
		wantJSON bool
	}{
		{logEnv: "production", wantJSON: true},
		{logEnv: "PRODUCTION", wantJSON: true},
		{logEnv: "prod", wantJSON: false},
	}

	for _, tc := range cases {
		t.Run(tc.logEnv, func(t *testing.T) {
			var out bytes.Buffer
			o := Options{
				logEnv:    tc.logEnv,
				logLevel:  zapcore.InfoLevel,
				logOutput: zapcore.AddSync(&out),
			}

			o.Logger().Info("probe")

			if got := json.Valid(bytes.TrimSpace(out.Bytes())); got != tc.wantJSON {
				t.Errorf("Logger() output %q is JSON = %v; want %v", out.String(), got, tc.wantJSON)
			}
		})
	}
}

func TestDomainsConfigRejectsInvalidRecord(t *testing.T) {
	path := writeDomains(t, "example.org:\n  - host: docs\n    type: CNAME\n")
	_, err := parse(t, nil, "-domains-config", path, "-username", "u", "-password", "p")
	if !errors.Is(err, pkg.ErrMissingAnswer) {
		t.Errorf("newOptions() error = %v; want %v", err, pkg.ErrMissingAnswer)
	}
}
