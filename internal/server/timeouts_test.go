package server

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"

	"github.com/rosskukulinski/tspages/internal/store"
)

// serve runs h on a loopback listener with newHTTPServer(h, t).
func serve(t *testing.T, h http.Handler, timeouts serverTimeouts) *httptest.Server {
	t.Helper()
	ts := httptest.NewUnstartedServer(h)
	ts.Config = newHTTPServer(h, timeouts)
	ts.Start()
	t.Cleanup(ts.Close)
	return ts
}

// readUntilClosed reads from c until the server closes it, failing the
// test if that takes longer than limit.
func readUntilClosed(t *testing.T, c net.Conn, r *bufio.Reader, limit time.Duration) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(limit))
	_, err := io.Copy(io.Discard, r)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("server kept the connection open for %v", limit)
	}
}

func TestIdleConnectionClosed(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })
	ts := serve(t, ok, serverTimeouts{Idle: 100 * time.Millisecond})

	c, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	r := bufio.NewReader(c)
	resp, err := http.ReadResponse(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.Close {
		t.Fatal("server closed the connection after the response; want keep-alive")
	}
	readUntilClosed(t, c, r, 3*time.Second)
}

// newTimeoutServer is a control plane whose callers are all authorized
// (via -allow-users), with short read deadlines.
func newTimeoutServer(t *testing.T, body, deploy time.Duration) (*Server, *httptest.Server) {
	t.Helper()
	s := newTestServer(t, newFakeStarter())
	s.cfg.MaxUpload = 1 << 20
	s.cfg.Capability = testCap
	s.cfg.AllowUsers = []string{"dev@example.com"}
	s.whoIs = func(context.Context, string) (*apitype.WhoIsResponse, error) {
		return &apitype.WhoIsResponse{
			Node:        &tailcfg.Node{ComputedName: "laptop"},
			UserProfile: &tailcfg.UserProfile{LoginName: "dev@example.com"},
		}, nil
	}
	s.bodyTimeout, s.deployTimeout = body, deploy
	return s, serve(t, s.controlHandler(), controlTimeouts)
}

func TestControlStalledBodyCutOff(t *testing.T) {
	_, ts := newTimeoutServer(t, 100*time.Millisecond, 100*time.Millisecond)
	c, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// Promise 100 bytes, send a few, then stall.
	fmt.Fprintf(c, "POST /api/sites/docs/rollback HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n{\"dep")
	readUntilClosed(t, c, bufio.NewReader(c), 3*time.Second)
}

// slowReader returns p in chunks, sleeping between them.
type slowReader struct {
	p     []byte
	chunk int
	delay time.Duration
}

func (r *slowReader) Read(b []byte) (int, error) {
	if len(r.p) == 0 {
		return 0, io.EOF
	}
	time.Sleep(r.delay)
	n := copy(b[:min(len(b), r.chunk)], r.p)
	r.p = r.p[n:]
	return n, nil
}

func testTarball(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := make([]byte, 64<<10) // incompressible, so the upload has some size
	rand.Read(body)
	for _, f := range []struct {
		name string
		data []byte
	}{{"index.html", []byte("hi")}, {"blob.bin", body}} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write(f.data)
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func TestAuthorizedDeployOutlastsRequestDeadline(t *testing.T) {
	s, ts := newTimeoutServer(t, 100*time.Millisecond, 10*time.Second)
	tarball := testTarball(t)
	// About 600ms in all, six times the request deadline.
	body := &slowReader{p: tarball, chunk: len(tarball)/10 + 1, delay: 60 * time.Millisecond}
	resp, err := http.Post(ts.URL+"/api/sites/docs/deploy", "application/gzip", body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("deploy: code %d: %s", resp.StatusCode, b)
	}
	if deps, err := s.cfg.Store.Deployments("docs"); err != nil || len(deps) != 1 {
		t.Fatalf("Deployments = %v, %v; want one", deps, err)
	}
}

// tsnetListener's connections report a passed read deadline as tsnet's do:
// with a net.Error that is not os.ErrDeadlineExceeded.
type tsnetListener struct{ net.Listener }

func (l tsnetListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return tsnetConn{c}, nil
}

type tsnetConn struct{ net.Conn }

func (c tsnetConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		err = &net.OpError{Op: "read", Net: "tcp", Err: tsnetTimeout{}}
	}
	return n, err
}

type tsnetTimeout struct{}

func (tsnetTimeout) Error() string   { return "i/o timeout" }
func (tsnetTimeout) Timeout() bool   { return true }
func (tsnetTimeout) Temporary() bool { return true }

// uploadConns are the connections the upload tests run over, with the
// protocol each one speaks. The real control plane is "tsnet".
var uploadConns = map[string]string{"tsnet": "HTTP/1", "tcp": "HTTP/1", "h2": "HTTP/2"}

// startUpload starts a deploy of site docs over one of uploadConns. The
// caller sends the upload through the returned writer; the response arrives
// on the channel.
func startUpload(t *testing.T, s *Server, conn string) (io.WriteCloser, <-chan string) {
	t.Helper()
	ts := httptest.NewUnstartedServer(s.controlHandler())
	ts.EnableHTTP2 = conn == "h2"
	if conn == "tsnet" {
		ts.Listener = tsnetListener{ts.Listener}
	}
	ts.StartTLS()
	t.Cleanup(ts.Close)
	pr, pw := io.Pipe()
	t.Cleanup(func() { pw.Close() }) // before ts.Close, which waits for the request
	got := make(chan string, 1)
	go func() {
		resp, err := ts.Client().Post(ts.URL+"/api/sites/docs/deploy", "application/gzip", pr)
		if err != nil {
			got <- err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		got <- fmt.Sprintf("HTTP/%d %d %s", resp.ProtoMajor, resp.StatusCode, b)
	}()
	return pw, got
}

// An upload that stops sending fails after stallTimeout, long before
// deployTimeout, and gives its slot to a deploy that is waiting.
func TestStalledUploadFreesSlot(t *testing.T) {
	for conn, proto := range uploadConns {
		t.Run(conn, func(t *testing.T) {
			s, _ := newTimeoutServer(t, 10*time.Second, time.Minute)
			s.stallTimeout = 300 * time.Millisecond
			tarball := testTarball(t)

			// Leave one slot, for the upload that stalls.
			for range 3 {
				release, err := s.cfg.Store.Admit(t.Context(), "docs")
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}

			w, got := startUpload(t, s, conn)
			if _, err := w.Write(tarball[:len(tarball)/2]); err != nil {
				t.Fatal(err)
			}
			select {
			case resp := <-got:
				if !strings.HasPrefix(resp, proto+" 400 ") || !strings.Contains(resp, "upload stalled: received nothing for 300ms") {
					t.Errorf("stalled upload: %s", resp)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("stalled upload still running after 5s")
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			release, err := s.cfg.Store.Admit(ctx, "docs")
			if err != nil {
				t.Fatalf("stalled upload kept its slot: %v", err)
			}
			release()
			if deps, err := s.cfg.Store.Deployments("docs"); err == nil {
				t.Errorf("stalled upload went live: %v", deps)
			}
		})
	}
}

// The stall timeout restarts as bytes arrive, but deployTimeout doesn't.
func TestSlowUpload(t *testing.T) {
	for conn, proto := range uploadConns {
		for name, c := range map[string]struct {
			deploy time.Duration
			want   string
		}{
			"within the limit": {30 * time.Second, " 200 "},
			"past the limit":   {600 * time.Millisecond, " 400 "},
		} {
			t.Run(conn+" "+name, func(t *testing.T) {
				s, _ := newTimeoutServer(t, 10*time.Second, c.deploy)
				s.stallTimeout = 500 * time.Millisecond
				tarball := testTarball(t)
				w, got := startUpload(t, s, conn)
				// About 1.2s in all, more than twice the stall timeout.
				go func() {
					io.Copy(w, &slowReader{p: tarball, chunk: len(tarball)/12 + 1, delay: 100 * time.Millisecond})
					w.Close()
				}()
				select {
				case resp := <-got:
					if !strings.HasPrefix(resp, proto+c.want) {
						t.Errorf("deploy: %s; want%s", resp, c.want)
					}
					if c.want == " 400 " && !strings.Contains(resp, "upload took longer than 600ms") {
						t.Errorf("deploy: %s; want the overall limit named", resp)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("no response after 10s")
				}
			})
		}
	}
}

// Time the server spends between reads isn't the client stalling.
func TestSlowServerIsNotAStall(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("http2=%v", h2), func(t *testing.T) {
			const stall = 500 * time.Millisecond // a busy machine can hold the client up for 100ms
			ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				u := &uploadReader{r: r.Body, rc: http.NewResponseController(w), stall: stall, total: time.Minute, end: time.Now().Add(time.Minute)}
				first := make([]byte, 1)
				if _, err := io.ReadFull(u, first); err != nil {
					t.Errorf("first read: %v", err)
				}
				time.Sleep(2 * stall)
				n, err := io.Copy(io.Discard, u)
				fmt.Fprintf(w, "%d %v", n+1, err)
			}))
			ts.EnableHTTP2 = h2
			ts.StartTLS()
			defer ts.Close()
			// More than the server buffers for an unread HTTP/2 stream.
			resp, err := ts.Client().Post(ts.URL, "", bytes.NewReader(make([]byte, 4<<20)))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			if want := fmt.Sprintf("%d <nil>", 4<<20); string(b) != want || (resp.ProtoMajor == 2) != h2 {
				t.Fatalf("%s read %q, want %q", resp.Proto, b, want)
			}
		})
	}
}

func TestControlSecurityHeaders(t *testing.T) {
	s := newTestServer(t, newFakeStarter(), "docs")
	h := s.controlHandler()
	want := map[string]string{
		"X-Content-Type-Options":    "nosniff",
		"Referrer-Policy":           "no-referrer",
		"Content-Security-Policy":   "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'",
		"Strict-Transport-Security": "max-age=31536000",
	}
	for _, p := range []string{"/", "/sites/docs", "/api/sites", "/api/sites/nosuch/deployments"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code >= 500 {
			t.Fatalf("GET %s: code %d", p, rec.Code)
		}
		for k, v := range want {
			if got := rec.Header().Get(k); got != v {
				t.Errorf("GET %s: %s = %q, want %q", p, k, got, v)
			}
		}
	}
}

func TestServerTimeoutValues(t *testing.T) {
	for name, c := range map[string]struct {
		got  serverTimeouts
		want serverTimeouts
	}{
		"site":     {siteTimeouts, serverTimeouts{ReadHeader: 10 * time.Second, Read: 30 * time.Second, Idle: 2 * time.Minute}},
		"redirect": {redirectTimeouts, serverTimeouts{ReadHeader: 10 * time.Second, Read: 30 * time.Second, Write: 30 * time.Second, Idle: 2 * time.Minute}},
		"control":  {controlTimeouts, serverTimeouts{ReadHeader: 10 * time.Second, Idle: 2 * time.Minute}},
	} {
		if c.got != c.want {
			t.Errorf("%s timeouts = %+v, want %+v", name, c.got, c.want)
		}
	}
	if s := New(Config{Store: &store.Store{Root: t.TempDir()}}); s.bodyTimeout != 30*time.Second || s.deployTimeout != 15*time.Minute || s.stallTimeout != time.Minute {
		t.Errorf("control read deadlines = %v, %v, %v; want 30s, 15m, 1m", s.bodyTimeout, s.deployTimeout, s.stallTimeout)
	}
}

func TestFunnelServerTimeouts(t *testing.T) {
	e := newFunnelEnv(t, &store.Store{Root: t.TempDir()})
	n := e.addNode("docs")
	if err := e.srv.setFunnel(n, true); err != nil {
		t.Fatal(err)
	}
	n.funnelMu.Lock()
	hs := n.funnelSrv
	n.funnelMu.Unlock()
	got := serverTimeouts{ReadHeader: hs.ReadHeaderTimeout, Read: hs.ReadTimeout, Write: hs.WriteTimeout, Idle: hs.IdleTimeout}
	if got != siteTimeouts {
		t.Fatalf("Funnel server timeouts = %+v, want %+v", got, siteTimeouts)
	}
}
