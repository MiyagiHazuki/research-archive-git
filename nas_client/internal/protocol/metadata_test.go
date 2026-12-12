package protocol_test

import (
	"encoding/json"
	"strings"
	"testing"

	"rag.local/client/internal/protocol"
)

func TestHTTPSOrigin(t *testing.T) {
	for _, s := range []string{"https://localhost", "https://nas-1.local/", "https://127.0.0.1:1", "https://[2001:db8::1]:65535/"} {
		if !protocol.ValidOrigin(s) {
			t.Errorf("rejected valid origin %q", s)
		}
	}
	for _, s := range []string{
		"", "http://nas", "//nas", "https:", "https://", "https://:443", "https://@nas", "https://user@nas",
		"https://nas/path", "https://nas//", "https://nas/%2e", "https://nas?", "https://nas/?q=x", "https://nas#", "https://nas/#f",
		"https://nas:", "https://nas:0", "https://nas:-1", "https://nas:65536", "https://nas:text", "https://nas:42:22",
		"https://[nas]", "https://::1", "https://[fe80::1%25eth0]", "https://256.0.0.1", "https://a..b", "https://-host", "https://bad host",
	} {
		if protocol.ValidOrigin(s) {
			t.Errorf("accepted invalid origin %q", s)
		}
	}
}

func TestRepoIdentifiers(t *testing.T) {
	id := "0123456789abcdef0123456789abcdef"
	if !protocol.ValidRepoID(id) {
		t.Fatal("lowercase hex ID rejected")
	}
	for _, value := range []string{"", id[:31], id + "0", strings.ToUpper(id), id[1:] + "g", id + "\n", "../" + id} {
		if protocol.ValidRepoID(value) {
			t.Errorf("accepted ID %q", value)
		}
	}
	for _, name := range []string{"a", "0", "A.1_b-2", strings.Repeat("z", 64)} {
		if !protocol.ValidName(name) {
			t.Errorf("rejected name %q", name)
		}
	}
	for _, name := range []string{"", ".", "_x", "-x", "x/y", "a b", "x\n", "數據", strings.Repeat("a", 65)} {
		if protocol.ValidName(name) {
			t.Errorf("accepted name %q", name)
		}
	}
}

func TestNullableFieldsRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		dst  any
		wire string
	}{
		{&protocol.Language{}, `{"language":null}`},
		{&protocol.RepoList{}, `{"repos":[],"next_cursor":null}`},
		{&protocol.Head{}, `{"head":null}`},
		{&protocol.Head{}, `{"head":"` + strings.Repeat("ab", 32) + `"}`},
	} {
		if err := json.Unmarshal([]byte(tc.wire), tc.dst); err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(tc.dst)
		if err != nil || string(got) != tc.wire {
			t.Errorf("round trip %s: got %s, %v", tc.wire, got, err)
		}
	}
}

func TestAPIErrorDiagnostic(t *testing.T) {
	e := &protocol.APIError{Status: 403, Code: "unsafe_code", Message: "unsafe message", RetryAfter: "unsafe header", Details: json.RawMessage(`{"unsafe":true}`)}
	if text := e.Error(); strings.Contains(text, "unsafe") || !strings.Contains(text, "403") {
		t.Errorf("unsafe or uninformative error: %q", text)
	}
}
