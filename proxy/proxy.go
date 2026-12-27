// Package proxy is the only way from the job unit to the internet. The proxy
// itself runs outside the unit and listens on a socket that is mounted into it.
// Everything it reads comes from a session.
package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// maxConnections bounds what one run can make the runner hold open.
	maxConnections = 256
	// maxGreeting bounds what is read before a connection is let through.
	maxGreeting = 64 << 10
	// maxRefusals bounds how many hosts are remembered.
	maxRefusals = 100

	greetingTime = 30 * time.Second
	dialTime     = 20 * time.Second
)

// Reason says why a host was refused. It reads on after the host's name.
type Reason string

// The reasons.
const (
	NotAllowed Reason = "isn't one of the allowed hosts"
	NotHTTPS   Reason = "can only be reached with HTTPS on port 443"
	Local      Reason = "leads to this server or its local network"
	Disguised  Reason = "was asked for over a connection to another host"
)

// Refusal is a host that the proxy refused. The name was chosen by a session,
// but holds only characters that a host name or an address can have.
type Refusal struct {
	Host   string
	Reason Reason
}

// Proxy passes TLS connections on to the allowed hosts.
type Proxy struct {
	// Hosts are the exact names of the allowed hosts, in lower case.
	Hosts []string
	// Refused, if set, is told once of each refusal, one at a time.
	Refused func(Refusal)

	// dial stands in for the internet in tests.
	dial func(ctx context.Context, address string) (net.Conn, error)

	mu   sync.Mutex
	told map[Refusal]bool
}

// Serve answers connections until ctx is cancelled. It closes the listener, and
// every connection has ended when it returns.
func (p *Proxy) Serve(ctx context.Context, listener net.Listener) {
	serve(ctx, listener, p.handle)
}

// Bridge passes each connection on to the proxy at the socket, as it is. Common
// tools can use a proxy only by its address. It ends like Serve.
func Bridge(ctx context.Context, listener net.Listener, socket string) {
	serve(ctx, listener, func(ctx context.Context, client net.Conn) {
		var dialer net.Dialer
		if conn, err := dialer.DialContext(ctx, "unix", socket); err == nil {
			join(ctx, client, client, conn)
		}
	})
}

func serve(ctx context.Context, listener net.Listener, handle func(context.Context, net.Conn)) {
	var open sync.WaitGroup
	defer open.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer listener.Close()
	defer context.AfterFunc(ctx, func() { listener.Close() })()

	slots := make(chan struct{}, maxConnections)
	for {
		slots <- struct{}{}
		conn, err := listener.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			// Such as too many open files, which passes.
			<-slots
			time.Sleep(100 * time.Millisecond)
			continue
		}
		open.Go(func() {
			defer func() { <-slots }()
			defer conn.Close()
			defer context.AfterFunc(ctx, func() { conn.Close() })()
			handle(ctx, conn)
		})
	}
}

// askable is what a host name or an IP address can consist of. The name goes into
// answers and messages, so nothing else gets that far.
var askable = regexp.MustCompile(`^[a-z0-9._:-]{1,253}$`)

func (p *Proxy) handle(ctx context.Context, client net.Conn) {
	client.SetDeadline(time.Now().Add(greetingTime))
	limited := &io.LimitedReader{R: client, N: maxGreeting}
	in := bufio.NewReader(limited)
	request, err := http.ReadRequest(in)
	if err != nil {
		answer(client, "400 the request can't be read")
		return
	}
	host := strings.ToLower(request.URL.Hostname())
	switch {
	case !askable.MatchString(host):
		answer(client, "400 the request names no host")
		return
	case !slices.Contains(p.Hosts, host):
		p.refuse(client, host, NotAllowed)
		return
	case request.Method != http.MethodConnect || request.URL.Port() != "443":
		p.refuse(client, host, NotHTTPS)
		return
	}

	dial := p.dial
	if dial == nil {
		dial = dialOutside
	}
	dialing, cancel := context.WithTimeout(ctx, dialTime)
	defer cancel()
	server, err := dial(dialing, net.JoinHostPort(host, "443"))
	// Dialing has a time limit of its own.
	client.SetDeadline(time.Now().Add(greetingTime))
	switch {
	case errors.Is(err, errLocal):
		p.refuse(client, host, Local)
		return
	case err != nil:
		answer(client, "502 "+host+" can't be reached")
		return
	}
	defer server.Close()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}

	// Many hosts share their addresses with others, and the name in the TLS
	// greeting decides which one answers.
	greeting, name, err := readGreeting(in)
	if err != nil {
		return
	}
	if name != host {
		if askable.MatchString(name) {
			p.record(Refusal{name, Disguised})
		} else {
			p.record(Refusal{host, NotHTTPS})
		}
		// A fatal TLS alert, unrecognized_name, which tools show as such.
		client.Write([]byte{21, 3, 3, 0, 2, 2, 112})
		return
	}
	if _, err := server.Write(greeting); err != nil {
		return
	}
	client.SetDeadline(time.Time{})
	limited.N = math.MaxInt64
	join(ctx, client, in, server)
}

// answer refuses a request. The reason is in the status, because that is the
// part of a proxy's answer that tools print.
func answer(client net.Conn, status string) {
	fmt.Fprintf(client, "HTTP/1.1 %s\r\nConnection: close\r\nContent-Length: 0\r\n\r\n", status)
}

func (p *Proxy) refuse(client net.Conn, host string, reason Reason) {
	p.record(Refusal{host, reason})
	answer(client, "403 "+host+" "+string(reason))
}

func (p *Proxy) record(refusal Refusal) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Refused == nil || p.told[refusal] || len(p.told) == maxRefusals {
		return
	}
	if p.told == nil {
		p.told = map[Refusal]bool{}
	}
	p.told[refusal] = true
	p.Refused(refusal)
}

// readGreeting reads the first message of a TLS client, and returns all it read
// with the name of the host that the client asks for. The name is empty when
// there is none, also when what came isn't TLS.
func readGreeting(in io.Reader) (greeting []byte, name string, err error) {
	var read bytes.Buffer
	stop := errors.New("the greeting has been read")
	err = tls.Server(greetingConn{Reader: io.TeeReader(in, &read)}, &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			name = strings.ToLower(hello.ServerName)
			return nil, stop
		},
	}).Handshake()
	if _, notTLS := errors.AsType[tls.RecordHeaderError](err); notTLS || errors.Is(err, stop) {
		err = nil
	}
	return read.Bytes(), name, err
}

// greetingConn is a connection on which a TLS server can only listen.
type greetingConn struct {
	io.Reader
	net.Conn
}

func (c greetingConn) Read(p []byte) (int, error)       { return c.Reader.Read(p) }
func (c greetingConn) Write(p []byte) (int, error)      { return len(p), nil }
func (c greetingConn) SetWriteDeadline(time.Time) error { return nil }

// join copies both ways until both sides are done. What the client sends is read
// from in, which may have some of it already.
func join(ctx context.Context, client net.Conn, in io.Reader, server net.Conn) {
	defer server.Close()
	defer context.AfterFunc(ctx, func() { server.Close() })()
	pass := func(to net.Conn, from io.Reader) {
		_, err := io.Copy(to, from)
		if half, ok := to.(interface{ CloseWrite() error }); ok && err == nil {
			half.CloseWrite() // the other direction may go on
			return
		}
		client.Close()
		server.Close()
	}
	var both sync.WaitGroup
	both.Go(func() { pass(server, in) })
	pass(client, server)
	both.Wait()
}

var errLocal = errors.New("the address is this server's or in its local network")

// dialOutside connects to an address on the internet. It looks at the address
// that the name led to right before connecting, so a name can't lead elsewhere in
// between.
func dialOutside(ctx context.Context, address string) (net.Conn, error) {
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return nil, fmt.Errorf("listing this server's addresses: %w", err)
	}
	var attached []netip.Prefix
	for _, address := range addresses {
		prefix, err := netip.ParsePrefix(address.String())
		if err != nil {
			return nil, fmt.Errorf("listing this server's addresses: %w", err)
		}
		attached = append(attached, prefix)
	}
	dialer := net.Dialer{
		ControlContext: func(_ context.Context, _, address string, _ syscall.RawConn) error {
			to, err := netip.ParseAddrPort(address)
			if err != nil {
				return err
			}
			if !outside(to.Addr(), attached) {
				return errLocal
			}
			return nil
		},
	}
	return dialer.DialContext(ctx, "tcp", address)
}

func prefixes(texts ...string) []netip.Prefix {
	var all []netip.Prefix
	for _, text := range texts {
		all = append(all, netip.MustParsePrefix(text))
	}
	return all
}

var (
	// notInternet4 is what the internet doesn't use of IPv4: this host, private
	// and carrier networks, loopback, link-local, and special ranges.
	notInternet4 = prefixes("0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
		"172.16.0.0/12", "192.0.0.0/24", "192.168.0.0/16", "198.18.0.0/15", "224.0.0.0/3")
	// internet6 is all that the internet uses of IPv6.
	internet6 = netip.MustParsePrefix("2000::/3")
	// notInternet6 is what wraps an IPv4 address (Teredo and 6to4), which could
	// be a local one.
	notInternet6 = prefixes("2001::/32", "2002::/16")
)

// outside reports whether an address is on the internet, and neither this
// server's own nor in a network that the server is attached to. A server can have
// public addresses, and so can its neighbours.
func outside(address netip.Addr, attached []netip.Prefix) bool {
	address = address.Unmap().WithZone("")
	in := func(prefix netip.Prefix) bool { return prefix.Contains(address) }
	if address.Is6() && !internet6.Contains(address) {
		return false
	}
	return !slices.ContainsFunc(notInternet4, in) && !slices.ContainsFunc(notInternet6, in) &&
		!slices.ContainsFunc(attached, in)
}
