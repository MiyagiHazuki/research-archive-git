// Package config loads ragd's TOML configuration. Every setting has a
// built-in default, and the daemon layers command-line flags over the file.
// Loading and validation are static: nothing is resolved, opened or dialled,
// so ragctl can check a file offline and ragd can fail before touching the
// database, the certificates or the network.
//
// The schema is strict. Tables and keys must match exactly (TOML keys are
// case-sensitive), every value must have its documented type, and no
// diagnostic quotes a value or an unknown key name: a secret pasted into the
// wrong place must not reach the terminal or the journal.
//
// Diagnostics are classified, not worded: a Problem carries a stable Code and
// the named values it may show, and the embedded catalogs supply the prose.
// Every message is one whole sentence from its classification and raw
// values (a key, a line, a path, a limit, an errno); no message is ever a
// parameter of another, so the daemon and ragctl print a file failure as the
// complete diagnostic it is, under a heading of their own at most. Error and
// String keep the legacy language for callers that print the error as is;
// Text, Render and Describe take the reader's language explicitly.
//
//	[server]      socket, database, admin_gid, https_listen, tls_cert, tls_key
//	[storage]     data_dir, volume_id, filesystem_uuid
//	[maintenance] bytes_per_second
//	[backup]      interval
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
	"rag.local/nas/internal/i18n"
	"rag.local/nas/pkg/adminapi"
)

// DefaultPath is the file ragd reads when no path is configured.
const DefaultPath = "/etc/ragd/ragd.toml"

// maxConfigSize rejects oversized files before parsing; a real configuration
// is a few hundred bytes.
const maxConfigSize = 64 << 10

// Bounds keep arithmetic on the rate and the interval free of overflow and
// catch unit mistakes; both ceilings are far above the target hardware.
const (
	minMaintenanceRate = 1
	maxMaintenanceRate = 1 << 30 // 1 GiB per second
	minBackupInterval  = time.Hour
	maxBackupInterval  = 365 * 24 * time.Hour
)

// maxSocketPath is Linux's sun_path without its terminating NUL.
const maxSocketPath = 107

// maxProblems bounds the report from a file with hundreds of bad keys; each
// located problem costs one more parse of the file.
const maxProblems = 32

// defaultLanguage is the language of the legacy Error and String methods. It
// is ragctl's fallback (language spec §2), so their text is unchanged; the CLI
// and ragd render through Text with the reader's language instead.
const defaultLanguage = "zh-Hant"

// Catalog key prefixes: a Problem's Code completes the first and a LoadError's
// Kind (and, for an operating system failure, its class) the second. A
// problem's sentence words the types it names itself, from one boolean per
// class of the closed enumeration, so no catalog has type labels to splice.
const (
	problemPrefix = "config.problem."
	loadPrefix    = "config.load."
)

// Config is ragd's configuration. An empty string means "not set": ragd
// resolves the XDG database path and the default admin group at startup, and
// the remote listener and the data volume stay off unless all their keys are
// set together. The data volume's filesystem UUID is optional and names the
// disk the volume must sit on, on top of its marker.
type Config struct {
	Socket                    string        // local admin Unix socket: absolute, clean
	Database                  string        // SQLite metadata file; empty selects the XDG default
	AdminGID                  string        // decimal GID owning the socket; empty selects the rag-admin group
	HTTPSListen               string        // remote HTTPS address; needs TLSCert and TLSKey
	TLSCert                   string        // PEM certificate chain: absolute path, never opened here
	TLSKey                    string        // PEM private key: absolute path, never opened here
	DataDir                   string        // pre-provisioned data volume; needs VolumeID
	VolumeID                  string        // expected volume marker: 32 lowercase hex digits
	FilesystemUUID            string        // expected UUID of the data volume's filesystem: 8-4-4-4-12 lowercase hex; needs DataDir and VolumeID
	MaintenanceBytesPerSecond int64         // disk I/O cap for GC, verify and backup jobs
	BackupInterval            time.Duration // automatic metadata backup period
}

// Default returns the configuration ragd runs with when a setting is absent.
func Default() Config {
	return Config{
		Socket:                    adminapi.DefaultSocket,
		MaintenanceBytesPerSecond: 8 << 20,
		BackupInterval:            24 * time.Hour,
	}
}

// Problem is one rejected spot in a configuration file. Code is its stable
// classification and args the named values it may show, alternating name and
// value: a schema key, a type name, a bound. Neither they nor Message ever
// quote a value or an unknown key name. Message is worded in defaultLanguage
// for callers that print the error as is; Text and Render give it in the
// reader's language. Line and Column are 1-based and 0 when the position is
// unknown.
type Problem struct {
	Line    int      `json:"line"`
	Column  int      `json:"column"`
	Code    string   `json:"code"`
	Message string   `json:"message"`
	key     toml.Key // document key the problem belongs to; known only to Load
	args    []any    // alternating name, value; only values that are safe to show
}

// newProblem classifies a problem and words it in the legacy language.
func newProblem(code string, key toml.Key, args ...any) Problem {
	return Problem{Code: code, Message: render(defaultLanguage, problemPrefix, code, args), key: key, args: args}
}

// message is the problem without its position in lang. A problem without a
// classification, such as one decoded from JSON, keeps the Message it came
// with.
func (p Problem) message(lang string) string {
	if p.Code == "" {
		return p.Message
	}
	return render(lang, problemPrefix, p.Code, p.args)
}

// Text is the problem on one line, with its position when known, in lang: the
// position is a complete label of its own and the message a complete sentence,
// rendered separately and placed in that order, so neither takes the other as
// a value.
func (p Problem) Text(lang string) string {
	message := p.message(lang)
	switch {
	case p.Line > 0 && p.Column > 0:
		return i18n.Text(lang, problemPrefix+"at_line_column", "line", p.Line, "column", p.Column) + message
	case p.Line > 0:
		return i18n.Text(lang, problemPrefix+"at_line", "line", p.Line) + message
	}
	return message
}

// String is the problem in the legacy language.
func (p Problem) String() string { return p.Text(defaultLanguage) }

// Problems is every problem found in one configuration, in file order.
type Problems []Problem

// Error is the report in the legacy language, one problem per line.
func (p Problems) Error() string { return p.Text(defaultLanguage) }

// Text is the report in lang, one problem per line.
func (p Problems) Text(lang string) string {
	lines := make([]string, len(p))
	for i := range p {
		lines[i] = p[i].Text(lang)
	}
	return strings.Join(lines, "\n")
}

// Render is a copy of the report with every Message worded in lang, for
// callers that emit the problems as structured data. Line, Column and Code
// are the same in every language.
func (p Problems) Render(lang string) Problems {
	out := make(Problems, len(p))
	for i := range p {
		out[i] = p[i]
		out[i].Message = p[i].message(lang)
	}
	return out
}

// LoadError is a configuration file that could not be read, as opposed to
// Problems, which describe what it says. Kind is empty_path, not_regular,
// too_large or read_failed for the loader's own findings, and system for an
// operating system failure to reach the file; Cause then names the failure's
// class (not_exist, permission_denied, too_many_links, name_too_long,
// io_error, system or unknown) and Errno its number. Path is the file the
// caller named and Limit the size bound exceeded. Err stays wrapped for
// errors.Is and is never worded into a message: the system's own sentence is
// not translated and is not this package's to quote.
type LoadError struct {
	Kind  string
	Path  string
	Limit int64
	Cause string
	Errno int
	Err   error
}

const (
	emptyPath  = "empty_path"
	notRegular = "not_regular"
	tooLarge   = "too_large"
	readFailed = "read_failed"
	system     = "system"

	causeNotExist     = "not_exist"
	causePermission   = "permission_denied"
	causeTooManyLinks = "too_many_links"
	causeNameTooLong  = "name_too_long"
	causeIOError      = "io_error"
	causeSystem       = "system"
	causeUnknown      = "unknown"
)

// systemError wraps an operating system failure at path.
func systemError(path string, err error) *LoadError {
	return classified(system, path, err)
}

// readError wraps a failure to read the file's content.
func readError(path string, err error) *LoadError {
	return classified(readFailed, path, err)
}

func classified(kind, path string, err error) *LoadError {
	cause, errno := classify(err)
	return &LoadError{Kind: kind, Path: path, Cause: cause, Errno: errno, Err: err}
}

// classify names an operating system failure by its errno's class and keeps
// the number for the rest; an error without an errno is merely unexpected.
func classify(err error) (string, int) {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return causeUnknown, 0
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return causeNotExist, int(errno)
	case errors.Is(err, fs.ErrPermission):
		return causePermission, int(errno)
	case errors.Is(err, syscall.ELOOP):
		return causeTooManyLinks, int(errno)
	case errors.Is(err, syscall.ENAMETOOLONG):
		return causeNameTooLong, int(errno)
	case errors.Is(err, syscall.EIO):
		return causeIOError, int(errno)
	}
	return causeSystem, int(errno)
}

func (e *LoadError) Error() string { return e.Text(defaultLanguage) }

func (e *LoadError) Unwrap() error { return e.Err }

// Text is the failure in lang as one whole sentence. Kind selects it, and for
// an operating system failure so does the class Cause names: the catalog has
// a complete sentence per kind and class, and the sentence takes the raw
// path and, for a class that is merely an errno number, the number. Nothing
// translated is ever a parameter of another message.
func (e *LoadError) Text(lang string) string {
	switch e.Kind {
	case notRegular:
		return i18n.Text(lang, loadPrefix+e.Kind, "path", e.Path)
	case tooLarge:
		return i18n.Text(lang, loadPrefix+e.Kind, "path", e.Path, "limit", e.Limit)
	case readFailed, system:
		class := e.class()
		if class == causeSystem {
			return i18n.Text(lang, loadPrefix+e.Kind+"."+class, "path", e.Path, "errno", e.Errno)
		}
		return i18n.Text(lang, loadPrefix+e.Kind+"."+class, "path", e.Path)
	}
	// No other kind is produced here; the catalog's safe generic message
	// covers one that arrives from elsewhere.
	return i18n.Text(lang, loadPrefix+e.Kind)
}

// class is Cause when it names a class the catalog has a sentence for, and
// the generic class otherwise: a failure without an errno, or one this
// package does not know, still reads as a complete sentence with its path
// rather than falling back to the engine's common message.
func (e *LoadError) class() string {
	switch e.Cause {
	case causeNotExist, causePermission, causeTooManyLinks, causeNameTooLong, causeIOError, causeSystem, causeUnknown:
		return e.Cause
	}
	return causeUnknown
}

// Describe is an error from Load or Validate in lang: the report or the file
// failure in that language, as complete lines to print under a heading of
// their own, never as a parameter of another message. Any other error is
// reported with a generic message that quotes nothing of it. ragd uses it
// for foreground startup diagnostics.
func Describe(lang string, err error) string {
	var p Problems
	if errors.As(err, &p) {
		return p.Text(lang)
	}
	var e *LoadError
	if errors.As(err, &e) {
		return e.Text(lang)
	}
	return i18n.Text(lang, "config.error.unknown")
}

// render fills the catalog message prefix+code in lang from the problem's
// named values. A typeKind becomes one boolean per class of the closed
// enumeration, named after the value (want_string, have_table, ...), so the
// sentence words the types itself and never receives a translated label; a
// class the enumeration does not know reads as other, never as text. A keyList
// is joined with the language's own separator: the names are schema
// identifiers no language changes, and only the punctuation is localized.
func render(lang, prefix, code string, args []any) string {
	values := make([]any, 0, len(args)+2*len(typeKinds))
	for i := 0; i+1 < len(args); i += 2 {
		name, ok := args[i].(string)
		if !ok {
			values = append(values, args[i], args[i+1])
			continue
		}
		switch v := args[i+1].(type) {
		case typeKind:
			for _, class := range typeKinds {
				values = append(values, name+"_"+string(class), v.class() == class)
			}
		case keyList:
			values = append(values, name, strings.Join(v, i18n.Text(lang, "config.list_separator")))
		default:
			values = append(values, name, v)
		}
	}
	return i18n.Text(lang, prefix+code, values...)
}

// Load reads and validates the TOML file at path. A file that cannot be read
// comes back as a *LoadError, which wraps the operating system error so
// errors.Is still recognises it, and invalid content as Problems. An empty
// path is an error; callers decide what "no file" means for them.
func Load(path string) (Config, error) {
	if path == "" {
		return Config{}, &LoadError{Kind: emptyPath}
	}
	info, err := os.Stat(path)
	if err != nil {
		return Config{}, systemError(path, err)
	}
	if !info.Mode().IsRegular() {
		return Config{}, &LoadError{Kind: notRegular, Path: path}
	}
	f, err := os.Open(path)
	if err != nil {
		return Config{}, systemError(path, err)
	}
	defer f.Close()
	if info, err = f.Stat(); err != nil {
		return Config{}, systemError(path, err)
	} else if !info.Mode().IsRegular() { // the path may have changed since Stat
		return Config{}, &LoadError{Kind: notRegular, Path: path}
	}
	data, err := io.ReadAll(io.LimitReader(f, maxConfigSize+1))
	if err != nil {
		return Config{}, readError(path, err)
	}
	if len(data) > maxConfigSize {
		return Config{}, &LoadError{Kind: tooLarge, Path: path, Limit: maxConfigSize}
	}
	return parse(data)
}

// Validate applies the operational rules to the configuration. Load runs it
// after the structural checks and ragd runs it again after merging flags; only
// Load knows line numbers.
func (c Config) Validate() error {
	return validate(c).err()
}

func parse(data []byte) (Config, error) {
	var doc any
	md, err := toml.NewDecoder(bytes.NewReader(data)).Decode(&doc)
	if err != nil {
		return Config{}, Problems{syntaxProblem(err)}
	}
	l := loader{data: data, md: md, doc: doc, cfg: Default()}
	l.walk()
	if len(l.found) == 0 {
		l.found = validate(l.cfg)
	}
	if len(l.found) > 0 || l.hidden > 0 {
		return Config{}, l.located()
	}
	return l.cfg, nil
}

// tables are the top-level tables, in the order the example documents them.
var tables = []string{"server", "storage", "maintenance", "backup"}

// fields lists the keys of each table, in the order diagnostics name them.
var fields = map[string][]string{
	"server":      {"socket", "database", "admin_gid", "https_listen", "tls_cert", "tls_key"},
	"storage":     {"data_dir", "volume_id", "filesystem_uuid"},
	"maintenance": {"bytes_per_second"},
	"backup":      {"interval"},
}

// loader is one file being decoded: the text, the parser's key list, the
// generic document tree and the configuration assembled from it.
type loader struct {
	data   []byte
	md     toml.MetaData
	doc    any
	cfg    Config
	found  problems
	hidden int // problems beyond maxProblems, counted but not reported
}

func (l *loader) walk() {
	root, ok := l.doc.(map[string]any)
	if !ok {
		return
	}
	for _, name := range sortedKeys(root) {
		if !slices.Contains(tables, name) {
			code, args := unknownRoot(name)
			l.reject(key(name), code, args...)
			continue
		}
		table, ok := root[name].(map[string]any)
		if !ok {
			l.reject(key(name), "type_mismatch", "key", name, "want", kindTable, "have", typeName(root[name]))
			continue
		}
		for _, k := range sortedKeys(table) {
			path := key(name, k)
			if !slices.Contains(fields[name], k) {
				code, args := unknownKey(name, k)
				l.reject(path, code, args...)
				continue
			}
			l.assign(path, table[k])
		}
	}
}

// assign stores a value whose key is in the schema, or rejects it when its
// type differs from the documented one.
func (l *loader) assign(path toml.Key, value any) {
	name := path.String()
	if name == "maintenance.bytes_per_second" {
		if n, ok := value.(int64); ok {
			l.cfg.MaintenanceBytesPerSecond = n
			return
		}
		l.reject(path, "type_mismatch", "key", name, "want", kindInteger, "have", typeName(value))
		return
	}
	s, ok := value.(string)
	if !ok {
		l.reject(path, "type_mismatch", "key", name, "want", kindString, "have", typeName(value))
		return
	}
	switch name {
	case "server.socket":
		l.cfg.Socket = s
	case "server.database":
		l.cfg.Database = s
	case "server.admin_gid":
		l.cfg.AdminGID = s
	case "server.https_listen":
		l.cfg.HTTPSListen = s
	case "server.tls_cert":
		l.cfg.TLSCert = s
	case "server.tls_key":
		l.cfg.TLSKey = s
	case "storage.data_dir":
		l.cfg.DataDir = s
	case "storage.volume_id":
		l.cfg.VolumeID = s
	case "storage.filesystem_uuid":
		l.cfg.FilesystemUUID = s
	case "backup.interval":
		d, err := time.ParseDuration(s)
		if err != nil {
			l.reject(path, "interval_unparsable", "key", name)
			return
		}
		l.cfg.BackupInterval = d
	}
}

func (l *loader) reject(path toml.Key, code string, args ...any) {
	if len(l.found) == maxProblems {
		l.hidden++
		return
	}
	l.found = append(l.found, newProblem(code, path, args...))
}

// located resolves each problem's key to a line, orders the report by the
// file and returns it as the error.
func (l *loader) located() error {
	for i := range l.found {
		l.found[i].Line = l.line(l.found[i].key)
	}
	slices.SortStableFunc(l.found, func(a, b Problem) int {
		switch {
		case a.Line == b.Line:
			return 0
		case a.Line == 0:
			return 1
		case b.Line == 0:
			return -1
		}
		return a.Line - b.Line
	})
	if l.hidden > 0 {
		l.found = append(l.found, newProblem("more_problems", nil, "count", l.hidden))
	}
	return Problems(l.found)
}

// line is the line a key is written on, or 0 when it cannot be found.
func (l *loader) line(path toml.Key) int {
	if line, ok := l.probe(path); ok {
		return line
	}
	// A leaf written as a table (server.socket.x = 1) has no entry of its
	// own; its first concrete key stands in for it.
	for _, k := range l.md.Keys() {
		if len(k) > len(path) && slices.Equal(k[:len(path)], path) {
			if line, ok := l.probe(k); ok {
				return line
			}
		}
	}
	return 0
}

// probe pins a key to its line by decoding the file again into a struct
// shaped like the key's path, whose leaf refuses the value: the decoder then
// reports a ParseError at the key's recorded position. Every sibling key gets
// an absorbing field of its own, because the decoder falls back to
// case-insensitive field matching and would otherwise send the refusal to a
// differently cased key.
func (l *loader) probe(path toml.Key) (int, bool) {
	levels := make([][]string, len(path))
	var node any = l.doc
	for i, part := range path {
		table, ok := node.(map[string]any)
		// An empty name cannot be spelled as a struct tag, and a name with a
		// comma is cut short by the tag syntax and would answer for a sibling.
		if !ok || part == "" || strings.Contains(part, ",") {
			return 0, false
		}
		levels[i] = sortedKeys(table)
		node = table[part]
	}
	t := reflect.TypeOf(refusal{})
	for i := len(path) - 1; i >= 0; i-- {
		fields := make([]reflect.StructField, 0, len(levels[i])+1)
		for _, name := range levels[i] {
			if name != path[i] && !strings.Contains(name, ",") {
				fields = append(fields, probeField(len(fields), name, reflect.TypeOf(sink{})))
			}
		}
		fields = append(fields, probeField(len(fields), path[i], t))
		t = reflect.StructOf(fields)
	}
	_, err := toml.NewDecoder(bytes.NewReader(l.data)).Decode(reflect.New(t).Interface())
	var pe toml.ParseError
	// An implicit key (server.socket.x = 1) has the right name but no recorded position.
	if !errors.As(err, &pe) || pe.LastKey != path.String() || pe.Position.Line == 0 {
		return 0, false
	}
	return pe.Position.Line, true
}

func probeField(index int, name string, t reflect.Type) reflect.StructField {
	return reflect.StructField{Name: fmt.Sprintf("F%d", index), Type: t, Tag: reflect.StructTag("toml:" + strconv.Quote(name))}
}

type refusal struct{}

func (*refusal) UnmarshalTOML(any) error { return errRefused }

var errRefused = errors.New("refused")

type sink struct{}

func (*sink) UnmarshalTOML(any) error { return nil }

func key(parts ...string) toml.Key { return toml.Key(parts) }

func sortedKeys(table map[string]any) []string {
	keys := make([]string, 0, len(table))
	for k := range table {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// typeKind names a decoded TOML value's type in the catalog; it never
// includes the value.
type typeKind string

const (
	kindString     typeKind = "string"
	kindInteger    typeKind = "integer"
	kindFloat      typeKind = "float"
	kindBoolean    typeKind = "boolean"
	kindDateTime   typeKind = "datetime"
	kindArray      typeKind = "array"
	kindTableArray typeKind = "table_array"
	kindTable      typeKind = "table"
	kindOther      typeKind = "other"
)

// typeKinds is the closed enumeration of classes a sentence may word; a
// template that takes a type names each of them as a boolean.
var typeKinds = []typeKind{kindString, kindInteger, kindFloat, kindBoolean, kindDateTime, kindArray, kindTableArray, kindTable, kindOther}

// class is the kind itself when the enumeration knows it, and other
// otherwise: a type this package does not know never reaches a template.
func (k typeKind) class() typeKind {
	if slices.Contains(typeKinds, k) {
		return k
	}
	return kindOther
}

func typeName(v any) typeKind {
	switch v.(type) {
	case string:
		return kindString
	case int64:
		return kindInteger
	case float64:
		return kindFloat
	case bool:
		return kindBoolean
	case time.Time:
		return kindDateTime
	case []any:
		return kindArray
	case []map[string]any:
		return kindTableArray
	case map[string]any:
		return kindTable
	}
	return kindOther
}

// keyList is a list of schema key or table names; render joins it with the
// language's own separator.
type keyList []string

// unknownKey reports a key outside a table's schema without naming it. The
// name is shown only when it is a case variant of a documented key, which
// cannot be a secret, and the correction is the useful message.
func unknownKey(table, name string) (string, []any) {
	for _, k := range fields[table] {
		if strings.EqualFold(k, name) {
			return "key_case_variant", []any{"table", table, "name", name, "key", k}
		}
	}
	return "key_unknown", []any{"table", table, "keys", keyList(fields[table])}
}

func unknownRoot(name string) (string, []any) {
	for _, t := range tables {
		if strings.EqualFold(t, name) {
			return "table_case_variant", []any{"name", name, "table", t}
		}
	}
	return "root_unknown", []any{"tables", keyList(tables)}
}

// syntaxProblem reports a parse error at its position. The parser's message
// quotes the offending text, so only a coarse hint derived from it is kept;
// the hints match this library version's wording and are not load-bearing.
func syntaxProblem(err error) Problem {
	code, line, column := "syntax", 0, 0
	var pe toml.ParseError
	if errors.As(err, &pe) {
		line, column = pe.Position.Line, pe.Position.Col
		switch msg := pe.Message; {
		case strings.Contains(msg, "already been defined"), strings.Contains(msg, "already created"):
			code = "syntax_duplicate"
		case strings.Contains(msg, "out of range for int64"):
			code = "syntax_int_range"
		case strings.Contains(msg, "control characters"):
			code = "syntax_control_char"
		case strings.Contains(msg, "invalid UTF-8"):
			code = "syntax_invalid_utf8"
		}
	}
	p := newProblem(code, nil)
	p.Line, p.Column = line, column
	return p
}

type problems []Problem

func (p problems) err() error {
	if len(p) == 0 {
		return nil
	}
	return Problems(p)
}

func (p *problems) add(name, code string, args ...any) {
	var k toml.Key
	if name != "" {
		k = key(strings.Split(name, ".")...)
	}
	*p = append(*p, newProblem(code, k, args...))
}

// setKey names the first of the paired name/value arguments that is set, so an
// all-or-none refusal points at a key the operator actually wrote.
func setKey(pairs ...string) string {
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			return pairs[i]
		}
	}
	return ""
}

func nonEmpty(values ...string) int {
	n := 0
	for _, v := range values {
		if v != "" {
			n++
		}
	}
	return n
}

// path requires an absolute, clean path; empty is rejected unless allowed.
func (p *problems) path(name, value string, allowEmpty bool) {
	switch {
	case value == "" && allowEmpty:
	case value == "":
		p.add(name, "empty", "key", name)
	case !filepath.IsAbs(value) || filepath.Clean(value) != value:
		p.add(name, "path_not_absolute", "key", name)
	}
}

func validate(c Config) problems {
	var p problems
	p.path("server.socket", c.Socket, false)
	if c.Socket != "" && c.Socket != "/" && cleanAbsolute(c.Socket) && len(c.Socket) > maxSocketPath {
		p.add("server.socket", "socket_too_long", "key", "server.socket", "max", maxSocketPath)
	}
	p.path("server.database", c.Database, true)
	if c.AdminGID != "" {
		if _, err := strconv.ParseUint(c.AdminGID, 10, 32); err != nil {
			p.add("server.admin_gid", "gid_invalid", "key", "server.admin_gid")
		}
	}
	switch nonEmpty(c.HTTPSListen, c.TLSCert, c.TLSKey) {
	case 0:
	case 3:
		if !validListen(c.HTTPSListen) {
			p.add("server.https_listen", "listen_invalid", "key", "server.https_listen")
		}
		p.path("server.tls_cert", c.TLSCert, false)
		p.path("server.tls_key", c.TLSKey, false)
	default:
		p.add(setKey("server.https_listen", c.HTTPSListen, "server.tls_cert", c.TLSCert, "server.tls_key", c.TLSKey),
			"https_incomplete", "listen", "server.https_listen", "cert", "server.tls_cert", "key", "server.tls_key")
	}
	switch nonEmpty(c.DataDir, c.VolumeID) {
	case 0:
	case 1:
		p.add(setKey("storage.data_dir", c.DataDir, "storage.volume_id", c.VolumeID),
			"volume_incomplete", "dir", "storage.data_dir", "id", "storage.volume_id")
	default:
		p.path("storage.data_dir", c.DataDir, false)
		if c.DataDir == "/" {
			p.add("storage.data_dir", "path_is_root", "key", "storage.data_dir")
		}
		if !validHex32(c.VolumeID) {
			p.add("storage.volume_id", "volume_id_invalid", "key", "storage.volume_id")
		}
	}
	if c.FilesystemUUID != "" {
		if c.DataDir == "" || c.VolumeID == "" {
			p.add("storage.filesystem_uuid", "uuid_without_volume",
				"key", "storage.filesystem_uuid", "dir", "storage.data_dir", "id", "storage.volume_id")
		}
		if !validUUID(c.FilesystemUUID) {
			p.add("storage.filesystem_uuid", "uuid_invalid", "key", "storage.filesystem_uuid")
		}
	}
	if c.MaintenanceBytesPerSecond < minMaintenanceRate || c.MaintenanceBytesPerSecond > maxMaintenanceRate {
		p.add("maintenance.bytes_per_second", "rate_out_of_range",
			"key", "maintenance.bytes_per_second", "min", minMaintenanceRate, "max", maxMaintenanceRate)
	}
	if c.BackupInterval < minBackupInterval || c.BackupInterval > maxBackupInterval {
		// The bounds are whole hours; stated as such in every language.
		p.add("backup.interval", "interval_out_of_range",
			"key", "backup.interval", "min", int64(minBackupInterval/time.Hour), "max", int64(maxBackupInterval/time.Hour))
	}
	return p
}

func cleanAbsolute(p string) bool {
	return filepath.IsAbs(p) && filepath.Clean(p) == p
}

// validListen accepts host:port with a numeric port and a host that is empty,
// an IP literal or a plain hostname; it never resolves names.
func validListen(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return false
	}
	if host == "" {
		return true
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	if len(host) > 253 || !isAlnum(host[0]) || !isAlnum(host[len(host)-1]) {
		return false
	}
	for i := 0; i < len(host); i++ {
		if !isAlnum(host[i]) && host[i] != '-' && host[i] != '.' {
			return false
		}
	}
	return true
}

func isAlnum(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9'
}

// validHex32 mirrors storage's volume marker check: 32 lowercase hex digits.
func validHex32(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !('0' <= s[i] && s[i] <= '9' || 'a' <= s[i] && s[i] <= 'f') {
			return false
		}
	}
	return true
}

// validUUID mirrors storage's filesystem UUID check: the canonical form
// blkid reports for an ext4, XFS or LUKS filesystem, 32 lowercase hex digits
// in the 8-4-4-4-12 groups.
func validUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch {
		case i == 8 || i == 13 || i == 18 || i == 23:
			if s[i] != '-' {
				return false
			}
		case '0' <= s[i] && s[i] <= '9' || 'a' <= s[i] && s[i] <= 'f':
		default:
			return false
		}
	}
	return true
}
