//go:build linux

package acceptance_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMetadataCLI(t *testing.T) {
	t.Setenv("TMPDIR", "/tmp") // Keep the Unix socket and private files on Linux, including under WSL.
	dir := t.TempDir()
	build := func(module string, packages ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		args := []string{"build", "-mod=readonly", "-buildvcs=false", "-o", dir + "/"}
		cmd := exec.CommandContext(ctx, "go", append(args, packages...)...)
		cmd.Dir = module
		cmd.Env = append(cmd.Environ(), "GOWORK=off", "GOTOOLCHAIN=local", "GOPROXY=off", "GONOPROXY=none", "GOSUMDB=off", "GOFLAGS=")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", module, err, out)
		}
	}
	build("../../nas_server", "./cmd/ragd", "./cmd/ragctl")
	build("..", "./cmd/rag")

	// Whitelist the runtime environment: no inherited proxies, settings or credentials.
	env := []string{"HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "TMPDIR=" + dir, "LANG=C"}
	var secrets [][]byte
	checkLeaks := func(output []byte) {
		t.Helper()
		for _, secret := range secrets {
			if bytes.Contains(output, secret) {
				t.Fatal("issued credential leaked in process output")
			}
		}
	}
	addr := startMetadataServer(t, dir, env, checkLeaks)
	writePrivate(t, dir+"/config.toml", []byte(fmt.Sprintf(`default_remote = "local"
[remotes.local]
url = "https://%s"
token_file = "%s/token"
ca_file = "%s/cert.pem"
`, addr, dir, dir)))

	// Both CLIs emit a single JSON envelope. Never echo subprocess output on failure.
	type object = map[string]any
	run := func(binary string, exit int, args ...string) object {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		flags := []string{"--config", dir + "/config.toml", "--json"}
		if binary == "ragctl" {
			flags = []string{"--socket", dir + "/admin.sock", "--json"}
		}
		cmd := exec.CommandContext(ctx, dir+"/"+binary, append(flags, args...)...)
		cmd.Dir, cmd.Env = dir, env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		checkLeaks(out)
		checkLeaks(stderr.Bytes())
		if bytes.Contains(stderr.Bytes(), []byte("rag1~")) {
			t.Fatal("credential in stderr")
		}
		if cmd.ProcessState == nil {
			t.Fatal(err)
		}
		if code := cmd.ProcessState.ExitCode(); code != exit {
			t.Fatalf("%s %v: exit %d, want %d", binary, args, code, exit)
		}
		var reply object
		if json.Unmarshal(out, &reply) != nil || reply["ok"] != (exit == 0) {
			t.Fatalf("%s %v: invalid JSON envelope or ok flag", binary, args)
		}
		payload, empty := "data", "error"
		if exit != 0 {
			payload, empty = empty, payload
		}
		body, ok := reply[payload].(object)
		if v, present := reply[empty]; !ok || !present || v != nil {
			t.Fatalf("%s %v: expected %s object and null %s", binary, args, payload, empty)
		}
		return body
	}
	rag := func(args ...string) object {
		t.Helper()
		return run("rag", 0, args...)
	}
	check := func(got, want object) {
		t.Helper()
		for field, expected := range want {
			if value, ok := got[field]; !ok || !reflect.DeepEqual(value, expected) {
				t.Fatalf("missing or incorrect field %q", field)
			}
		}
	}
	run("ragctl", 0, "user", "create", "alice", "--quota", "1GiB")
	useToken := func(scopes string) {
		t.Helper()
		issued := run("ragctl", 0, "token", "issue", "alice", "--scope", scopes)
		token, _ := issued["token"].(string)
		secret, ok := strings.CutPrefix(token, "rag1~")
		if !ok || len(secret) < 16 {
			t.Fatal("ragctl returned an invalid token")
		}
		secrets = append(secrets, []byte(secret))
		writePrivate(t, dir+"/token", []byte(token))
	}
	useToken("repo:read,repo:write")
	check(rag("capabilities"), object{"protocol_version": 1.0, "transfers_enabled": false})
	const quota = float64(1 << 30)
	check(rag("quota"), object{"limit_bytes": quota, "available_bytes": quota, "used_bytes": 0.0, "reserved_bytes": 0.0})

	validID := regexp.MustCompile(`^[0-9a-f]{32}$`)
	create := func(name string) object {
		t.Helper()
		repo := rag("repo", "create", name)
		check(repo, object{"name": name, "owner": "alice", "head": nil})
		if id, _ := repo["id"].(string); !validID.MatchString(id) {
			t.Fatal("invalid repository id")
		}
		return repo
	}
	first, second := create("alpha"), create("beta")
	check(run("rag", 4, "repo", "create", "alpha"), object{"code": "repo_exists", "retryable": false})
	if first["id"].(string) > second["id"].(string) {
		first, second = second, first
	}
	id := first["id"].(string)
	page := rag("repo", "list", "--limit", "1")
	check(page, object{"repos": []any{first}, "next_cursor": id})
	last := object{"repos": []any{second}, "next_cursor": nil}
	check(rag("repo", "list", "--limit", "1", "--cursor", id), last)
	check(rag("repo", "get", id), first)
	check(rag("repo", "head", id), object{"head": nil})
	check(run("rag", 2, "repo", "delete", id), object{"code": "confirmation_required"})
	check(rag("repo", "get", id), first)
	impact := rag("repo", "delete", id, "--confirm")
	check(impact, object{"action": "repo.delete", "repo": first["name"], "repositories": 1.0, "dry_run": false})
	check(rag("repo", "list", "--limit", "1"), last)
	check(run("rag", 1, "repo", "get", id), object{"code": "not_found"})

	denied := run("rag", 3, "language", "get")
	check(denied, object{"code": "insufficient_scope"})
	if msg, _ := denied["message"].(string); msg == "" {
		t.Fatal("permission denial lacks a message")
	}
	useToken("profile:language") // This token cannot query capabilities.
	check(rag("language", "get"), object{"language": nil})
	check(rag("language", "set", "zh-Hant"), object{"language": "zh-Hant"})
	check(rag("language", "get"), object{"language": "zh-Hant"})
	check(rag("language", "reset"), object{"language": nil})
	check(rag("language", "get"), object{"language": nil})
}

func writePrivate(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func startMetadataServer(t *testing.T, dir string, env []string, checkLeaks func([]byte)) string {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	writePrivate(t, dir+"/cert.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	writePrivate(t, dir+"/key.pem", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}))

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, dir+"/ragd", "--db", dir+"/ragd.db", "--socket", dir+"/admin.sock",
		"--admin-gid", strconv.Itoa(os.Getegid()), "--https-listen", "127.0.0.1:0",
		"--tls-cert", dir+"/cert.pem", "--tls-key", dir+"/key.pem")
	log, err := os.Create(dir + "/ragd.log")
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, env, log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	readLog := func() []byte {
		out, err := os.ReadFile(log.Name())
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	t.Cleanup(func() {
		cancel()
		<-done
		checkLeaks(readLog())
	})
	// The two listeners start independently. Only accept a complete loopback address.
	listening := regexp.MustCompile(`msg="https listening" address="?(127\.0\.0\.1:[1-9][0-9]*)"?\s`)
	deadline := time.After(15 * time.Second)
	for {
		out := readLog()
		if match := listening.FindSubmatch(out); match != nil && bytes.Contains(out, []byte(`msg="admin socket listening"`)) {
			return string(match[1])
		}
		select {
		case <-done:
			t.Fatalf("ragd exited during startup: %v", cmd.ProcessState)
		case <-deadline:
			t.Fatal("timed out waiting for ragd listeners")
		case <-time.After(20 * time.Millisecond):
		}
	}
}
