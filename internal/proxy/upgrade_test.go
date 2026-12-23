package proxy

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/subhamchbty/shadowgate/internal/shadow"
)

// newUpgradeServer returns an upstream that accepts an "Upgrade: echo" handshake with 101 Switching Protocols and
// then echoes every line it receives, as a WebSocket server would after its handshake.
func newUpgradeServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "echo" {
			http.Error(w, "upgrade required", http.StatusUpgradeRequired)
			return
		}
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer conn.Close()
		fmt.Fprint(buf, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		buf.Flush()
		for {
			line, err := buf.ReadString('\n')
			if err != nil {
				return
			}
			buf.WriteString(line)
			buf.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestGatewayPassesUpgradesThroughWithShadow(t *testing.T) {
	primary := newUpgradeServer(t)
	shadowGot := make(chan string, 1)
	shadowUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		shadowGot <- r.URL.Path
	}))
	defer shadowUpstream.Close()

	// GET is mirrored by default and every request is sampled, so without the fix the handshake would be mirrored.
	results := make(chan shadow.Result, 1)
	g := newGateway(captureConfig(t, primary.URL, shadowUpstream.URL), func(int) int { return 0 }, func(r shadow.Result) { results <- r }, nil)
	gw := httptest.NewServer(g)
	defer gw.Close()
	defer g.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(gw.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	fmt.Fprint(conn, "GET /ws HTTP/1.1\r\nHost: gateway\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read handshake response: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("handshake through the gateway = %d %q, want 101", resp.StatusCode, body)
	}

	// The upgraded connection carries data both ways.
	fmt.Fprint(conn, "ping\n")
	if line, err := br.ReadString('\n'); err != nil || line != "ping\n" {
		t.Fatalf("echo = %q, %v, want %q", line, err, "ping\n")
	}

	conn.Close()
	g.Close()
	select {
	case path := <-shadowGot:
		t.Errorf("shadow received %s, want upgrade requests not mirrored", path)
	case r := <-results:
		t.Errorf("got a shadow result for %s, want upgrade requests not mirrored", r.Target)
	default:
	}
}
