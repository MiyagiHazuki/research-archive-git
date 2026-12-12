//go:build linux

package acceptance_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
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

type object = map[string]any

const repoScopes = "repo:read,repo:write"

var repoID = regexp.MustCompile(`^[0-9a-f]{32}$`)

type cliFixture struct {
	dir, addr, user string
	pid             int
	commandTimeout  time.Duration
	env             []string
	secrets         [][]byte
	stop            func()
}

// newCLI starts an isolated ragd and selects alice's local profile. Subsequent
// t.TempDir worktrees are siblings of the CLI working directory and its state.
func newCLI(t *testing.T, withVolume bool) *cliFixture {
	t.Helper()
	return newCLIWithTimeout(t, withVolume, 10*time.Second)
}

func newCLIWithTimeout(t *testing.T, withVolume bool, timeout time.Duration) *cliFixture {
	t.Helper()
	t.Setenv("TMPDIR", "/tmp") // Linux permissions and Unix sockets, including under WSL.
	dir := t.TempDir()
	build := func(module string, packages ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		args := []string{"build", "-mod=readonly", "-buildvcs=false", "-o", dir + "/"}
		cmd := exec.CommandContext(ctx, "go", append(args, packages...)...)
		cmd.Dir = module
		cmd.Env = append(cmd.Environ(), "GOENV=off", "GOWORK=off", "GOTOOLCHAIN=local", "GOPROXY=off", "GONOPROXY=none", "GOSUMDB=off", "GOFLAGS=")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", module, err, out)
		}
	}
	build("../../nas_server", "./cmd/ragd", "./cmd/ragctl")
	build("..", "./cmd/rag")

	if err := os.Mkdir(dir+"/state", 0700); err != nil {
		t.Fatal(err)
	}
	// Whitelist the runtime environment: no inherited proxies, settings or credentials.
	f := &cliFixture{dir: dir, commandTimeout: timeout, env: []string{
		"HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "XDG_STATE_HOME=" + dir + "/state", "TMPDIR=" + dir, "LANG=C",
	}}
	f.addr = f.startServer(t, withVolume)
	f.setProfile(t, "local", f.addr)
	f.run(t, "ragctl", 0, "user", "create", "alice", "--quota", "1GiB")
	f.useToken(t, "alice", repoScopes)
	return f
}

func writePrivate(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func (f *cliFixture) setProfile(t *testing.T, name, addr string) {
	t.Helper()
	writePrivate(t, f.dir+"/config.toml", []byte(fmt.Sprintf(`default_remote = %[1]q
[remotes.%[1]q]
url = "https://%[2]s"
token_file = "token"
ca_file = "cert.pem"
`, name, addr)))
}

func (f *cliFixture) useToken(t *testing.T, user, scopes string) {
	t.Helper()
	issued := f.run(t, "ragctl", 0, "token", "issue", user, "--scope", scopes)
	token, _ := issued["token"].(string)
	secret, ok := strings.CutPrefix(token, "rag1~")
	if !ok || len(secret) < 16 {
		t.Fatal("ragctl returned an invalid token")
	}
	f.user = user
	f.secrets = append(f.secrets, []byte(secret))
	writePrivate(t, f.dir+"/token", []byte(token))
}

func (f *cliFixture) checkLeaks(t *testing.T, output []byte) {
	t.Helper()
	for _, secret := range f.secrets {
		if bytes.Contains(output, secret) {
			t.Fatal("issued credential leaked in process output")
		}
	}
}

// Both CLIs emit a single JSON envelope. Never echo subprocess output on failure.
func (f *cliFixture) run(t *testing.T, binary string, exit int, args ...string) object {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), f.commandTimeout)
	defer cancel()
	flags := []string{"--config", f.dir + "/config.toml", "--json"}
	if binary == "ragctl" {
		flags = []string{"--socket", f.dir + "/admin.sock", "--json"}
	}
	cmd := exec.CommandContext(ctx, f.dir+"/"+binary, append(flags, args...)...)
	cmd.Dir, cmd.Env = f.dir, f.env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	f.checkLeaks(t, out)
	f.checkLeaks(t, stderr.Bytes())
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

func (f *cliFixture) rag(t *testing.T, exit int, args ...string) object {
	t.Helper()
	return f.run(t, "rag", exit, args...)
}

func check(t *testing.T, got, want object) {
	t.Helper()
	for field, expected := range want {
		if value, ok := got[field]; !ok || !reflect.DeepEqual(value, expected) {
			t.Fatalf("missing or incorrect field %q", field)
		}
	}
}

func (f *cliFixture) createRepo(t *testing.T, name string) object {
	t.Helper()
	repo := f.rag(t, 0, "repo", "create", name)
	check(t, repo, object{"name": name, "owner": f.user, "head": nil})
	if id, _ := repo["id"].(string); !repoID.MatchString(id) {
		t.Fatal("invalid repository id")
	}
	return repo
}

func dataVolume(t *testing.T, root string) []string {
	t.Helper()
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	id := hex.EncodeToString(raw[:])
	writePrivate(t, root+"/.rag-volume-v1-id", []byte(id+"\n"))
	return []string{"--data-dir", root, "--volume-id", id}
}

func (f *cliFixture) startServer(t *testing.T, withVolume bool) string {
	t.Helper()
	dir := f.dir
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

	args := []string{"--db", dir + "/ragd.db", "--socket", dir + "/admin.sock",
		"--admin-gid", strconv.Itoa(os.Getegid()), "--https-listen", "127.0.0.1:0",
		"--tls-cert", dir + "/cert.pem", "--tls-key", dir + "/key.pem"}
	if withVolume {
		args = append(args, dataVolume(t, dir+"/data")...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), max(time.Minute, 2*f.commandTimeout))
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, dir+"/ragd", args...)
	log, err := os.OpenFile(dir+"/ragd.log", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, f.env, log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	f.pid = cmd.Process.Pid
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	readLog := func() []byte {
		out, err := os.ReadFile(log.Name())
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	f.stop = func() {
		cancel()
		<-done
	}
	t.Cleanup(func() {
		f.stop()
		f.checkLeaks(t, readLog())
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
