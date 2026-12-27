package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// started serves the proxy behind a bridge, as in a job unit, and returns its
// address. The returned function ends both and waits for that.
func started(t *testing.T, p *Proxy) (address string, end func()) {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "proxy")
	way, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	local, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan struct{}, 2)
	go func() { p.Serve(ctx, way); ended <- struct{}{} }()
	go func() { Bridge(ctx, local, socket); ended <- struct{}{} }()
	end = func() {
		t.Helper()
		cancel()
		for range 2 {
			select {
			case <-ended:
			case <-time.After(10 * time.Second):
				t.Fatal("the proxy went on after it was cancelled")
			}
		}
	}
	return local.Addr().String(), end
}

// ask sends one request to the proxy and returns the open connection.
func ask(t *testing.T, proxy, request string) (net.Conn, *bufio.Reader, string) {
	t.Helper()
	conn, err := net.Dial("tcp", proxy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(conn, "%s HTTP/1.1\r\nHost: allowed.example\r\n\r\n", request)
	in := bufio.NewReader(conn)
	answer, err := http.ReadResponse(in, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("%s: %v", request, err)
	}
	return conn, in, answer.Status
}

func TestProxyRefuses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		request string
		want    Refusal
	}{
		{"CONNECT other.example:443", Refusal{"other.example", NotAllowed}},
		{"CONNECT below.allowed.example:443", Refusal{"below.allowed.example", NotAllowed}},
		{"CONNECT example:443", Refusal{"example", NotAllowed}},
		{"CONNECT notallowed.example:443", Refusal{"notallowed.example", NotAllowed}},
		{"CONNECT allowed.example.:443", Refusal{"allowed.example.", NotAllowed}},
		{"CONNECT 1.1.1.1:443", Refusal{"1.1.1.1", NotAllowed}},
		{"CONNECT [2606:4700:4700::1111]:443", Refusal{"2606:4700:4700::1111", NotAllowed}},
		{"CONNECT 127.0.0.1:22", Refusal{"127.0.0.1", NotAllowed}},
		{"CONNECT localhost:443", Refusal{"localhost", NotAllowed}},
		{"CONNECT allowed.example:22", Refusal{"allowed.example", NotHTTPS}},
		{"GET http://allowed.example/", Refusal{"allowed.example", NotHTTPS}},
		{"GET http://other.example/", Refusal{"other.example", NotAllowed}},
	}
	for _, tt := range tests {
		t.Run(tt.request, func(t *testing.T) {
			t.Parallel()
			var refused []Refusal
			address, end := started(t, &Proxy{
				Hosts:   []string{"allowed.example"},
				Refused: func(r Refusal) { refused = append(refused, r) },
				dial: func(context.Context, string) (net.Conn, error) {
					t.Error("the proxy connected to something")
					return nil, errors.New("refused by the test")
				},
			})
			_, _, status := ask(t, address, tt.request)
			if want := "403 " + tt.want.Host + " " + string(tt.want.Reason); status != want {
				t.Errorf("answered %q, want %q", status, want)
			}
			end()
			if !slices.Equal(refused, []Refusal{tt.want}) {
				t.Errorf("recorded %v, want %v", refused, tt.want)
			}
		})
	}
}

// localhost is a name on every machine, so this goes through the real lookup.
func TestProxyRefusesANameOfThisServer(t *testing.T) {
	t.Parallel()
	var refused []Refusal
	address, end := started(t, &Proxy{
		Hosts:   []string{"localhost"},
		Refused: func(r Refusal) { refused = append(refused, r) },
	})
	_, _, status := ask(t, address, "CONNECT localhost:443")
	end()
	if want := (Refusal{"localhost", Local}); !slices.Equal(refused, []Refusal{want}) {
		t.Errorf("answered %q and recorded %v, want %v", status, refused, want)
	}
}

// site is a web server that the proxy reaches under any allowed name.
func site(t *testing.T) (server *httptest.Server, dial func(context.Context, string) (net.Conn, error), got *atomic.Int64) {
	t.Helper()
	server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(w, r.Body)
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0) // of the connections that the proxy ends
	server.StartTLS()
	t.Cleanup(server.Close)
	got = new(atomic.Int64)
	return server, func(ctx context.Context, _ string) (net.Conn, error) {
		conn, err := new(net.Dialer).DialContext(ctx, "tcp", server.Listener.Addr().String())
		if err != nil {
			return nil, err
		}
		return counted{conn.(*net.TCPConn), got}, nil
	}, got
}

// counted counts what is sent.
type counted struct {
	*net.TCPConn
	sent *atomic.Int64
}

func (c counted) Write(p []byte) (int, error) {
	c.sent.Add(int64(len(p)))
	return c.TCPConn.Write(p)
}

func (c counted) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{c}, r)
}

func TestProxyPassesAnAllowedHost(t *testing.T) {
	t.Parallel()
	server, dial, _ := site(t)
	address, end := started(t, &Proxy{
		Hosts:   []string{"example.com"}, // a name in the test certificate
		Refused: func(r Refusal) { t.Errorf("refused %v", r) },
		dial:    dial,
	})
	defer end()
	transport := server.Client().Transport.(*http.Transport).Clone()
	transport.DialContext = nil
	transport.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: address})
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}

	// More than any limit on the greeting.
	sent := strings.Repeat("0123456789abcdef", 64<<10)
	for _, host := range []string{"example.com", "EXAMPLE.com"} {
		answer, err := client.Post("https://"+host+"/", "text/plain", strings.NewReader(sent))
		if err != nil {
			t.Fatal(err)
		}
		back, err := io.ReadAll(answer.Body)
		answer.Body.Close()
		if err != nil || string(back) != sent {
			t.Errorf("%s: got %d bytes back (%v), want %d", host, len(back), err, len(sent))
		}
	}
}

func TestProxyRefusesAnotherNameInTheGreeting(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, server string
		want         Refusal
	}{
		{"another host", "other.example", Refusal{"other.example", Disguised}},
		{"another allowed host", "example.net", Refusal{"example.net", Disguised}},
		{"no name", "", Refusal{"example.com", NotHTTPS}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, dial, got := site(t)
			var refused []Refusal
			address, end := started(t, &Proxy{
				Hosts:   []string{"example.com", "example.net"},
				Refused: func(r Refusal) { refused = append(refused, r) },
				dial:    dial,
			})
			conn, _, status := ask(t, address, "CONNECT example.com:443")
			if !strings.HasPrefix(status, "200") {
				t.Fatalf("answered %q", status)
			}
			err := tls.Client(conn, &tls.Config{ServerName: tt.server, InsecureSkipVerify: true}).Handshake()
			if err == nil || !strings.Contains(err.Error(), "unrecognized name") {
				t.Errorf("the handshake ended with: %v", err)
			}
			end()
			if got.Load() != 0 {
				t.Errorf("%d bytes got through", got.Load())
			}
			if !slices.Equal(refused, []Refusal{tt.want}) {
				t.Errorf("recorded %v, want %v", refused, tt.want)
			}
		})
	}
}

func TestProxyRefusesWhatIsNotTLS(t *testing.T) {
	t.Parallel()
	_, dial, got := site(t)
	var refused []Refusal
	address, end := started(t, &Proxy{
		Hosts:   []string{"example.com"},
		Refused: func(r Refusal) { refused = append(refused, r) },
		dial:    dial,
	})
	conn, in, _ := ask(t, address, "CONNECT example.com:443")
	fmt.Fprint(conn, "SSH-2.0-OpenSSH_10.0\r\n")
	io.Copy(io.Discard, in)
	end()
	if want := (Refusal{"example.com", NotHTTPS}); got.Load() != 0 || !slices.Equal(refused, []Refusal{want}) {
		t.Errorf("%d bytes got through, and recorded %v, want %v", got.Load(), refused, want)
	}
}

func TestProxyRecordsEachRefusalOnceAndNotForever(t *testing.T) {
	t.Parallel()
	count := 0
	address, end := started(t, &Proxy{Refused: func(Refusal) { count++ }})
	for range 3 {
		ask(t, address, "CONNECT same.example:443")
	}
	for i := range maxRefusals + 20 {
		conn, _, _ := ask(t, address, fmt.Sprintf("CONNECT host-%d.example:443", i))
		conn.Close()
	}
	// A name goes into messages, so one that can't be a name isn't recorded.
	if _, _, status := ask(t, address, "CONNECT a%1b[2Jb:443"); !strings.HasPrefix(status, "4") {
		t.Errorf("answered %q", status)
	}
	end()
	if count != maxRefusals {
		t.Errorf("recorded %d refusals, want %d", count, maxRefusals)
	}
}

func TestProxyEndsOpenConnections(t *testing.T) {
	t.Parallel()
	_, dial, _ := site(t)
	address, end := started(t, &Proxy{Hosts: []string{"example.com"}, dial: dial})
	conn, _, _ := ask(t, address, "CONNECT example.com:443")
	secure := tls.Client(conn, &tls.Config{ServerName: "example.com", InsecureSkipVerify: true})
	if err := secure.Handshake(); err != nil {
		t.Fatal(err)
	}
	waiting, _, _ := ask(t, address, "CONNECT example.com:443") // sends no greeting
	end()
	for _, c := range []net.Conn{conn, waiting} {
		if _, err := io.Copy(io.Discard, c); errors.Is(err, os.ErrDeadlineExceeded) {
			t.Error("a connection stayed open")
		}
	}
}

func TestOutside(t *testing.T) {
	t.Parallel()
	attached := prefixes("93.184.215.14/24", "2606:2800:21f::5/64", "10.1.2.3/8")
	tests := map[string]bool{
		"1.1.1.1": true, "160.79.104.10": true, "93.184.216.1": true, "2606:4700:4700::1111": true, "2607:6bc0::10": true,
		// This server's own addresses, and its neighbours'.
		"93.184.215.14": false, "93.184.215.99": false, "2606:2800:21f::5": false, "2606:2800:21f::99": false,
		"::ffff:93.184.215.14": false,
		"0.0.0.0":              false, "10.9.9.9": false, "100.100.100.100": false, "127.0.0.1": false, "127.0.0.53": false,
		"169.254.169.254": false, "172.17.0.1": false, "192.168.1.1": false, "198.18.0.1": false, "224.0.0.251": false,
		"255.255.255.255": false, "::": false, "::1": false, "::ffff:127.0.0.1": false, "::ffff:192.168.1.1": false,
		"fe80::1%eth0": false, "fd00::1": false, "ff02::1": false,
		// An IPv4 address in an IPv6 one.
		"64:ff9b::7f00:1": false, "2002:7f00:1::": false, "2001:0:7f00:1::": false,
	}
	for address, want := range tests {
		if got := outside(netip.MustParseAddr(address), attached); got != want {
			t.Errorf("outside(%s) = %t, want %t", address, got, want)
		}
	}
}
