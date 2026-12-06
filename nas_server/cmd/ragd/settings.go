package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"rag.local/nas/internal/config"
)

// flagSpec is one command-line flag: its name, the type used to register and parse it,
// the catalog key of its description and, for a string flag, the setting it
// overrides. Flags are listed in the standard library's lexical order.
type flagSpec struct {
	name, kind, key string
	field           func(*config.Config) *string
}

var flagSpecs = []flagSpec{
	{"admin-gid", "string", "daemon.flag.admin_gid", func(c *config.Config) *string { return &c.AdminGID }},
	{"backup-interval", "duration", "daemon.flag.backup_interval", nil},
	{"config", "string", "daemon.flag.config", nil},
	{"data-dir", "string", "daemon.flag.data_dir", func(c *config.Config) *string { return &c.DataDir }},
	{"db", "string", "daemon.flag.db", func(c *config.Config) *string { return &c.Database }},
	{"filesystem-uuid", "string", "daemon.flag.filesystem_uuid", func(c *config.Config) *string { return &c.FilesystemUUID }},
	{"https-listen", "string", "daemon.flag.https_listen", func(c *config.Config) *string { return &c.HTTPSListen }},
	{"maintenance-bytes-per-second", "int", "daemon.flag.maintenance_bytes_per_second", nil},
	{"socket", "string", "daemon.flag.socket", func(c *config.Config) *string { return &c.Socket }},
	{"tls-cert", "string", "daemon.flag.tls_cert", func(c *config.Config) *string { return &c.TLSCert }},
	{"tls-key", "string", "daemon.flag.tls_key", func(c *config.Config) *string { return &c.TLSKey }},
	{"volume-id", "string", "daemon.flag.volume_id", func(c *config.Config) *string { return &c.VolumeID }},
}

// usageError is a rejected command line, classified rather than worded: code
// names the catalog message, flag the flag concerned ("" for positional
// arguments) and count the positional arguments received. No typed value is
// kept: one that failed to parse may be a secret pasted in the wrong place,
// and the flag's name tells the operator what to fix.
type usageError struct {
	code  string
	flag  string
	count int
}

func (e *usageError) Error() string {
	if e.flag != "" {
		return e.code + " " + e.flag
	}
	return fmt.Sprintf("%s %d", e.code, e.count)
}

// checked is a numeric flag value that records its flag's name when Set
// refuses a value, so the standard library's own message, which quotes the
// value, is never needed.
type checked struct {
	flag.Value
	name     string
	rejected *string
}

func (v checked) Set(s string) error {
	if err := v.Value.Set(s); err != nil {
		*v.rejected = v.name
		return err
	}
	return nil
}

// commandLine is the flag set over a configuration's defaults. overrides
// copies a flag the operator passed over the file's value; file is --config.
type commandLine struct {
	flags     *flag.FlagSet
	overrides map[string]func()
	file      *string
}

// newCommandLine declares every flag over cfg's defaults. A non-nil rejected
// collects the name of a numeric flag whose value Parse refuses; the usage
// renderer passes nil.
func newCommandLine(cfg *config.Config, rejected *string) *commandLine {
	c := &commandLine{flags: flag.NewFlagSet("ragd", flag.ContinueOnError), overrides: map[string]func(){}}
	c.flags.SetOutput(io.Discard)
	c.flags.Usage = func() {}
	for _, spec := range flagSpecs {
		switch spec.kind {
		case "string":
			if spec.field == nil {
				c.file = c.flags.String(spec.name, "", "")
				continue
			}
			field := spec.field(cfg)
			value := c.flags.String(spec.name, *field, "")
			c.overrides[spec.name] = func() { *field = *value }
		case "int":
			value := c.flags.Int64(spec.name, cfg.MaintenanceBytesPerSecond, "")
			c.overrides[spec.name] = func() { cfg.MaintenanceBytesPerSecond = *value }
			c.guard(spec.name, rejected)
		case "duration":
			value := c.flags.Duration(spec.name, cfg.BackupInterval, "")
			c.overrides[spec.name] = func() { cfg.BackupInterval = *value }
			c.guard(spec.name, rejected)
		}
	}
	return c
}

func (c *commandLine) guard(name string, rejected *string) {
	if rejected != nil {
		c.flags.Lookup(name).Value = checked{c.flags.Lookup(name).Value, name, rejected}
	}
}

// settings loads the file first, then applies only flags the operator
// explicitly passed, and validates the final settings before creating a lock,
// a database or a listener. Nothing is worded here: a usageError classifies
// the command line, and the configuration package's own errors, which
// Describe renders, cover the file and the merged settings. flag.ErrHelp is
// returned as is once the standard library has seen -h or --help.
func settings(args []string) (config.Config, error) {
	if err := scanArgs(args); err != nil {
		return config.Config{}, err
	}
	cfg := config.Default()
	rejected := ""
	c := newCommandLine(&cfg, &rejected)
	if err := c.flags.Parse(args); err != nil {
		switch {
		case errors.Is(err, flag.ErrHelp):
			return config.Config{}, err
		case rejected == "maintenance-bytes-per-second":
			return config.Config{}, &usageError{code: "daemon.error.invalid_int", flag: rejected}
		case rejected == "backup-interval":
			return config.Config{}, &usageError{code: "daemon.error.invalid_duration", flag: rejected}
		}
		return config.Config{}, &usageError{code: "daemon.error.arguments"}
	}
	if c.flags.NArg() != 0 {
		return config.Config{}, &usageError{code: "daemon.error.positional", count: c.flags.NArg()}
	}
	var err error
	c.flags.Visit(func(f *flag.Flag) {
		if f.Name == "config" {
			cfg, err = config.Load(*c.file)
		}
	})
	if err != nil {
		return config.Config{}, fmt.Errorf("invalid daemon config: %w", err)
	}
	c.flags.Visit(func(f *flag.Flag) {
		if apply := c.overrides[f.Name]; apply != nil {
			apply()
		}
	})
	if err := cfg.Validate(); err != nil {
		return config.Config{}, fmt.Errorf("invalid daemon settings: %w", err)
	}
	return cfg, nil
}

// scanArgs classifies the command line the way Parse would refuse it, so
// neither the standard library's sentences nor a typed value is shown: an
// unknown flag, a flag without its argument or bad syntax. Values are left to
// Parse. The grammar is package flag's documented one: one or two minus signs
// are equivalent, "--" ends the flags and a lone "-" is an argument.
func scanArgs(args []string) error {
	for len(args) > 0 {
		s := args[0]
		if len(s) < 2 || s[0] != '-' {
			return nil
		}
		args = args[1:]
		if s == "--" {
			return nil
		}
		name := strings.TrimPrefix(s, "-")
		name = strings.TrimPrefix(name, "-")
		if name == "" || name[0] == '-' || name[0] == '=' {
			return &usageError{code: "daemon.error.bad_syntax", flag: s}
		}
		hasValue := false
		if i := strings.IndexByte(name[1:], '='); i >= 0 {
			name, hasValue = name[:1+i], true
		}
		known := slices.ContainsFunc(flagSpecs, func(f flagSpec) bool { return f.name == name })
		if !known {
			if name == "h" || name == "help" {
				return nil
			}
			return &usageError{code: "daemon.error.unknown_flag", flag: name}
		}
		if !hasValue {
			if len(args) == 0 {
				return &usageError{code: "daemon.error.needs_argument", flag: name}
			}
			args = args[1:]
		}
	}
	return nil
}
