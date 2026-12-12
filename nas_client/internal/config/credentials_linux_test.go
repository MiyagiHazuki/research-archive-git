package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestImplicitConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	cfg, err := Load("")
	if err != nil || cfg.Language != "" || cfg.DefaultRemote != "" || cfg.Remotes != nil {
		t.Fatal("missing implicit file should return a zero configuration")
	}
	if err := os.Mkdir(filepath.Join(dir, "rag"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rag", "config.toml")
	writeFixture(t, path, "language='zh-Hant'")
	if cfg, err := Load(""); err != nil || cfg.Language != "zh-Hant" {
		t.Fatal("implicit file not loaded")
	}
	writeFixture(t, path, "language=false")
	if _, err := Load(""); !errors.Is(err, ErrConfig) {
		t.Fatal("invalid implicit configuration treated as missing")
	}
}

func TestSelectedCredentials(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	writeFixture(t, path, `
[remotes.one]
url = 'https://one'
token_file = 'first'
ca_file = 'roots.pem'
[remotes.two]
url = 'https://two'
token_file = 'second'
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	one, err := cfg.Select("one")
	if err != nil {
		t.Fatal(err)
	}
	two, err := cfg.Select("two")
	if err != nil {
		t.Fatal(err)
	}
	second := "rag1~" + strings.Repeat("B", 41) + "_-"
	writeFixture(t, filepath.Join(dir, "second"), second+"\n")
	if token, roots, err := two.Credentials(); err != nil || token != second || roots != nil {
		t.Fatal("expected only the second token and system trust")
	}
	checkCredentialError(t, one, ErrToken)
	first := "rag1~" + strings.Repeat("A", 43)
	writeFixture(t, filepath.Join(dir, "first"), first)
	checkCredentialError(t, one, ErrCA)

	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, public, private)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	want := x509.NewCertPool()
	want.AddCert(cert)
	bundle := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	writeFixture(t, one.CAFile, bundle)
	if token, roots, err := one.Credentials(); err != nil || token != first || roots == nil || !roots.Equal(want) {
		t.Fatal("expected the first token and only its configured root")
	}
	for _, bad := range []string{"", "invalid PEM", bundle + strings.Repeat(" ", maxCASize)} {
		writeFixture(t, one.CAFile, bad)
		checkCredentialError(t, one, ErrCA)
	}
}

func checkCredentialError(t *testing.T, r Remote, want error) {
	t.Helper()
	token, roots, err := r.Credentials()
	if !errors.Is(err, want) || strings.Contains(err.Error(), "rag1~") || token != "" || roots != nil {
		t.Fatalf("expected %v with no credentials returned or displayed", want)
	}
}

func TestTokenFormatAndProtection(t *testing.T) {
	dir := t.TempDir()
	r := Remote{TokenFile: filepath.Join(dir, "private")}
	valid := "rag1~" + strings.Repeat("Z", 43)
	for _, bad := range []string{
		"", valid[1:], valid[:len(valid)-1], valid + "Z", " " + valid, valid + " ", valid + "\r", valid + "\n\n",
		strings.Replace(valid, "1", "2", 1), strings.Replace(valid, "Z", "+", 1), valid + strings.Repeat("x", 1<<20),
	} {
		writeFixture(t, r.TokenFile, bad)
		checkCredentialError(t, r, ErrToken)
	}
	writeFixture(t, r.TokenFile, valid+"\r\n")
	for _, mode := range []os.FileMode{0o640, 0o604, 0o610, 0o602, 0o500, 0o700, os.ModeSetuid | 0o600, 0o400} {
		if err := os.Chmod(r.TokenFile, mode); err != nil {
			t.Fatal(err)
		}
		if mode != 0o400 {
			checkCredentialError(t, r, ErrToken)
		}
	}
	if token, _, err := r.Credentials(); err != nil || token != valid {
		t.Fatal("private read-only token with final CRLF rejected")
	}
	// Simulate another owner's stat result without requiring root to chown.
	info, err := os.Stat(r.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	info.Sys().(*syscall.Stat_t).Uid++
	if userPrivate(info) {
		t.Fatal("accepted wrong owner")
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(r.TokenFile, link); err != nil {
		t.Fatal(err)
	}
	checkCredentialError(t, Remote{TokenFile: link}, ErrToken)
	checkCredentialError(t, Remote{TokenFile: dir}, ErrToken)
	if err := os.Link(r.TokenFile, filepath.Join(dir, "untracked-copy")); err != nil {
		t.Fatal(err)
	}
	checkCredentialError(t, r, ErrToken)
}

func TestFIFORejectedWithoutWriter(t *testing.T) {
	dir := t.TempDir()
	pipe := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "private")
	writeFixture(t, file, "rag1~"+strings.Repeat("X", 43))
	done := make(chan bool, 1)
	go func() {
		_, cfgErr := Load(pipe)
		_, _, tokenErr := (Remote{TokenFile: pipe}).Credentials()
		_, _, caErr := (Remote{TokenFile: file, CAFile: pipe}).Credentials()
		done <- errors.Is(cfgErr, ErrConfig) && errors.Is(tokenErr, ErrToken) && errors.Is(caErr, ErrCA)
	}()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("FIFO accepted or misclassified")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("opening a FIFO blocked")
	}
}
