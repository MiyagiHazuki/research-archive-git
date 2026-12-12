package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestHomeProfileSelection(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	legacy := filepath.Join(home, ".config", "rag", "config.toml")
	current := filepath.Join(home, ".rag_nas", "config.toml")
	other := filepath.Join(home, "lab", "rag", "config.toml")
	put := func(path, language string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		writeFixture(t, path, "language = '"+language+"'")
	}
	check := func(path, want string) {
		t.Helper()
		cfg, err := Load(path)
		if err != nil || cfg.Path != want {
			t.Fatalf("Load(%q) selected %q, want %q: %v", path, cfg.Path, want, err)
		}
	}
	put(legacy, "en")
	check("", legacy)
	put(current, "zh-Hant")
	check("", current)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	check("", current)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "lab"))
	check("", "")
	put(other, "zh-Hans")
	check("", other)
	check(legacy, legacy)
	check(current, current)
	t.Setenv("XDG_CONFIG_HOME", "")
	writeFixture(t, current, "bad = true")
	if _, err := Load(""); !errors.Is(err, ErrConfig) {
		t.Fatal("broken home profile fell back to another server")
	}
}

func TestHomeProfileRequiresPrivateLocation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	dir := filepath.Join(home, ".rag_nas")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.toml")
	writeFixture(t, path, "language='en'")
	reject := func() {
		t.Helper()
		for _, arg := range []string{"", path} {
			if _, err := Load(arg); !errors.Is(err, ErrConfig) {
				t.Fatalf("unsafe profile accepted with path %q", arg)
			}
		}
	}
	for _, p := range []string{path, dir} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, st.Mode().Perm()|0040); err != nil {
			t.Fatal(err)
		}
		reject()
		if err := os.Chmod(p, st.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir+".old", dir); err != nil {
		t.Fatal(err)
	}
	reject()
}
