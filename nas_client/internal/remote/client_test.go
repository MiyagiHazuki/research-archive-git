package remote

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"rag.local/client/internal/protocol"
)

const testBearer = "rag1~local-test-only"

func tlsClient(t *testing.T, language string, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.TLS.Version < tls.VersionTLS12 {
			t.Error("expected TLS 1.2+")
		}
		if h := r.Header.Values("Authorization"); len(h) != 1 || h[0] != "Bearer "+testBearer {
			t.Error("expected one bearer credential")
		}
		h := r.Header.Values("Accept-Language")
		if language == "" && len(h) != 0 || language != "" && (len(h) != 1 || h[0] != language) {
			t.Errorf("Accept-Language = %q, preference = %q", h, language)
		}
		if r.Header.Get("Accept-Encoding") != "" || r.Header.Get("Idempotency-Key") != "" || strings.Contains(r.RequestURI, testBearer) {
			t.Error("unexpected request encoding, idempotency key or credential in URL")
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	client, err := New(srv.URL, testBearer, language, roots)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return client
}

func TestOriginAndArguments(t *testing.T) {
	for _, origin := range []string{
		"", "http://localhost", "https:///", "https://:443", "https://localhost:", "https://localhost:0", "https://localhost:65536",
		"https://" + testBearer + "@localhost", "https://localhost/api", "https://localhost/%2f", "https://localhost?", "https://localhost#fragment", "https://" + strings.Repeat("a", 2048),
	} {
		if _, err := New(origin, testBearer, "", nil); !errors.Is(err, ErrArgument) || strings.Contains(err.Error(), testBearer) {
			t.Errorf("bad origin returned %v", err)
		}
	}
	for _, token := range []string{"", "x y", "x\r\nAuthorization: other", "x,y"} {
		if _, err := New("https://localhost", token, "", nil); !errors.Is(err, ErrArgument) {
			t.Errorf("bad bearer returned %v", err)
		}
	}
	if _, err := New("https://localhost", testBearer, "en\r\nx:y", nil); !errors.Is(err, ErrArgument) {
		t.Errorf("bad header returned %v", err)
	}
	c := tlsClient(t, "", func(http.ResponseWriter, *http.Request) { t.Error("argument error reached server") })
	if c.transport.Proxy != nil || c.transport.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Fatal("unexpected proxy or TLS settings")
	}
	ctx := context.Background()
	lang := "bogus"
	_, a := c.SetLanguage(ctx, &lang)
	_, b := c.CreateRepo(ctx, "../other")
	_, d := c.GetRepo(ctx, repoID+"/head")
	_, e := c.RepoHead(ctx, "")
	_, f := c.DeleteRepo(ctx, strings.ToUpper(repoID))
	_, g := c.ListRepos(ctx, "&limit=1", 0)
	_, h := c.ListRepos(ctx, "", -1)
	_, i := c.ListRepos(ctx, "", 257)
	for _, err := range []error{a, b, d, e, f, g, h, i} {
		if !errors.Is(err, ErrArgument) {
			t.Errorf("bad argument returned %v", err)
		}
	}
}

func TestUntrustedServer(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("request reached untrusted server")
	}))
	defer srv.Close()
	c, err := New(srv.URL, testBearer, "", x509.NewCertPool())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err = c.Quota(context.Background()); !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), testBearer) {
		t.Fatalf("untrusted TLS: %v", err)
	}
}

func TestTrustedCertificateStillRequiresMatchingName(t *testing.T) {
	client := tlsClient(t, "", func(http.ResponseWriter, *http.Request) {
		t.Error("request reached a server with the wrong certificate name")
	})
	// Keep the trusted test certificate and loopback address, change only
	// the DNS identity the client expects the certificate to cover.
	client.transport.TLSClientConfig.ServerName = "wrong-name.invalid"
	if _, err := client.Quota(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unexpected TLS result: %v", err)
	}
}

func TestRejectRedirectBeforeFollowing(t *testing.T) {
	var calls atomic.Int32
	c := tlsClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) != 1 {
			t.Error("redirect followed")
			return
		}
		w.Header().Set("Location", "/other/"+testBearer)
		w.WriteHeader(http.StatusTemporaryRedirect)
	})
	_, err := c.Quota(context.Background())
	if !errors.Is(err, ErrProtocol) || strings.Contains(err.Error(), testBearer) || calls.Load() != 1 {
		t.Fatalf("redirect: %v, requests: %d", err, calls.Load())
	}
}

func TestLostMutationResponse(t *testing.T) {
	for _, method := range []string{"POST", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			var calls atomic.Int32
			c := tlsClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					io.WriteString(w, repoJSON)
					return
				}
				calls.Add(1)
				io.Copy(io.Discard, r.Body)
				panic(http.ErrAbortHandler) // drop the connection after reading the request
			})
			ctx := context.Background()
			if _, err := c.GetRepo(ctx, repoID); err != nil { // exercise a reused connection
				t.Fatal(err)
			}
			var err error
			if method == "POST" {
				_, err = c.CreateRepo(ctx, "Test")
			} else {
				_, err = c.DeleteRepo(ctx, repoID)
			}
			if !errors.Is(err, ErrUnavailable) || calls.Load() != 1 {
				t.Fatalf("lost reply: %v, attempts: %d", err, calls.Load())
			}
		})
	}
}

func TestExchangeInheritsCommandBudget(t *testing.T) {
	client := tlsClient(t, "", func(http.ResponseWriter, *http.Request) {})
	if client.transport.ResponseHeaderTimeout != 0 {
		t.Fatal("a separate header timeout can end a slow reservation prematurely")
	}
	start := time.Now()
	ctx, cancel := exchangeContext(context.Background())
	defer cancel()
	deadline, ok := ctx.Deadline()
	if !ok || deadline.Before(start.Add(time.Hour)) || deadline.After(time.Now().Add(time.Hour)) {
		t.Fatal("missing one-hour default for a standalone exchange")
	}
	for _, limit := range []time.Duration{time.Minute, 3 * time.Hour} {
		want := start.Add(limit)
		parent, stop := context.WithDeadline(context.Background(), want)
		child, closeBody := exchangeContext(parent)
		got, ok := child.Deadline()
		closeBody()
		if !ok || !got.Equal(want) || parent.Err() != nil {
			t.Errorf("exchange changed the caller's %v budget or canceled its parent", limit)
		}
		stop()
	}
}

func TestCancellationAndDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	c := tlsClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"language":`)
		w.(http.Flusher).Flush()
		cancel()
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
			t.Error("cancellation did not reach server")
		}
	})
	if _, err := c.Language(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled request: %v", err)
	}
	expired, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	if _, err := c.Language(expired); !errors.Is(err, context.DeadlineExceeded) || calls.Load() != 1 {
		t.Fatalf("expired request: %v, calls: %d", err, calls.Load())
	}
}

func TestErrorEnvelope(t *testing.T) {
	const details = `{"count":9007199254740993,"echo":"` + testBearer + `"}`
	c := tlsClient(t, "en", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "12")
		w.WriteHeader(503)
		io.WriteString(w, `{"code":"busy","message":"`+testBearer+`","retryable":true,"details":`+details+`}`)
	})
	_, err := c.GetRepo(context.Background(), repoID)
	var api *protocol.APIError
	if !errors.As(err, &api) || api.Status != 503 || api.Code != "busy" || api.Message != testBearer ||
		!api.Retryable || api.RetryAfter != "12" || string(api.Details) != details || strings.Contains(err.Error(), testBearer) {
		t.Errorf("wrong refusal or unsafe diagnostic: %v", err)
	}
}

func TestBadHTTPResponses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"wrong success", 201, `{"language":null}`},
		{"html", 200, `{"language":null}`},
		{"charset", 200, `{"language":null}`},
		{"compressed", 200, `{"language":null}`},
		{"malformed", 200, `{`},
		{"invalid UTF-8", 403, "{\"code\":\"x\",\"message\":\"\xff\",\"retryable\":false,\"details\":null}"},
		{"trailing", 200, `{"language":null} {}`},
		{"duplicate", 200, `{"language":null,"langu\u0061ge":"en"}`},
		{"wrong case", 200, `{"Language":null}`},
		{"null object", 200, `null`},
		{"missing details", 401, `{"code":"unauthorized","message":"refused","retryable":false}`},
		{"invalid details", 401, `{"code":"unauthorized","message":"refused","retryable":false,"details":[]}`},
		{"null retryable", 401, `{"code":"unauthorized","message":"refused","retryable":null,"details":null}`},
		{"missing retryable", 401, `{"code":"unauthorized","message":"refused","details":null}`},
		{"large chunked", 200, `{"language":null}` + strings.Repeat(" ", maxReplyBytes)},
		{"large length", 200, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tlsClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				switch tc.name {
				case "html":
					w.Header().Set("Content-Type", "text/html")
				case "charset":
					w.Header().Set("Content-Type", "application/json;charset=iso-8859-1")
				case "compressed":
					w.Header().Set("Content-Encoding", "gzip")
				case "large length":
					w.Header().Set("Content-Length", strconv.Itoa(maxReplyBytes+1))
				}
				w.WriteHeader(tc.status)
				if tc.name == "large chunked" {
					w.(http.Flusher).Flush()
				}
				io.WriteString(w, tc.body)
			})
			if _, err := c.Language(context.Background()); !errors.Is(err, ErrProtocol) {
				t.Errorf("got %v", err)
			}
		})
	}
}
