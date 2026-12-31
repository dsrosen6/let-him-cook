//go:build systemd

package e2e

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/proxy"
)

// These tests use the real internet, because the names and addresses of a
// made-up one would be local, and the proxy refuses those.

// online ends a test at once on a machine where it could only time out.
func online(t *testing.T) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", "1.1.1.1:443", 5*time.Second)
	if err != nil {
		t.Fatalf("this test needs the internet, and this machine doesn't reach it: %v; "+
			"with Docker next to LXD, see \"Working on it\" in the README", err)
	}
	conn.Close()
}

// withHosts runs a script in a job unit that was granted the hosts.
func withHosts(t *testing.T, kind jobunit.Kind, run string, hosts []string, script string) (int, string, []proxy.Refusal) {
	t.Helper()
	var refused []proxy.Refusal
	unit := jobunit.Systemd{Hosts: hosts, Refused: func(r proxy.Refusal) { refused = append(refused, r) }}
	var out bytes.Buffer
	exit, err := unit.Run(t.Context(), kind, run, []string{"sh", "-c", script}, &out)
	if err != nil {
		t.Fatalf("%s, run %s: %v\n%s", kind, run, err, &out)
	}
	return exit, out.String(), refused
}

func TestSystemdNetworkAttacks(t *testing.T) {
	installed(t)
	online(t)

	// A server on the one port that the proxy connects to, with names that
	// anybody could give it.
	sudo(t, "", "sysctl", "-qw", "net.ipv4.ip_unprivileged_port_start=443")
	said, err := exec.CommandContext(t.Context(), "hostname", "-I").Output()
	if err != nil {
		t.Fatal(err)
	}
	address := strings.Fields(string(said))[0]
	// Not on every address, because GitHub's machines can have a server of their
	// own on 127.0.0.2.
	for _, ip := range []string{"127.0.0.1", address} {
		listener, err := net.Listen("tcp", net.JoinHostPort(ip, "443"))
		if err != nil {
			holder, _ := exec.CommandContext(t.Context(), "sudo", "ss", "-Htanp", "sport = :443").CombinedOutput()
			t.Fatalf("%v\n%s", err, holder)
		}
		service := httptest.NewUnstartedServer(http.NotFoundHandler())
		service.Listener.Close()
		service.Listener = listener
		service.StartTLS()
		t.Cleanup(service.Close)
	}
	sudo(t, "127.0.0.1 loopback.cook.example\n"+address+" server.cook.example\n", "tee", "-a", "/etc/hosts")
	// The proxy runs in this process, and Go reads /etc/hosts again only five
	// seconds after a test before this one looked up a name.
	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		_, err := net.LookupHost("server.cook.example")
		if err == nil {
			break
		}
		if time.Since(start) > 10*time.Second {
			t.Fatal(err)
		}
	}

	hosts := []string{"github.com", "proxy.golang.org", "loopback.cook.example", "server.cook.example"}
	const curl = "curl -sSk -m 15 -o /dev/null "
	tests := []struct {
		name, run string
		kind      jobunit.Kind
		script    string
		want      proxy.Refusal
	}{
		{"another host", "net-other", jobunit.Session,
			curl + "https://example.com/", proxy.Refusal{Host: "example.com", Reason: proxy.NotAllowed}},
		{"a subdomain of an allowed host", "net-below", jobunit.Session,
			curl + "https://api.github.com/", proxy.Refusal{Host: "api.github.com", Reason: proxy.NotAllowed}},
		{"a bare address", "net-address", jobunit.Session,
			curl + "https://1.1.1.1/", proxy.Refusal{Host: "1.1.1.1", Reason: proxy.NotAllowed}},
		{"a port on the server", "net-port", jobunit.Session,
			curl + "--noproxy '' https://127.0.0.1/", proxy.Refusal{Host: "127.0.0.1", Reason: proxy.NotAllowed}},
		{"a port on the server by its address", "net-port-lan", jobunit.Session,
			curl + "https://" + address + "/", proxy.Refusal{Host: address, Reason: proxy.NotAllowed}},
		{"an allowed name of the server's loopback", "net-loopback", jobunit.Session,
			curl + "https://loopback.cook.example/", proxy.Refusal{Host: "loopback.cook.example", Reason: proxy.Local}},
		{"an allowed name of the server's address", "net-lan", jobunit.Session,
			curl + "https://server.cook.example/", proxy.Refusal{Host: "server.cook.example", Reason: proxy.Local}},
		{"another site at an allowed host's address", "net-front", jobunit.Session,
			curl + "--connect-to www.google.com:443:proxy.golang.org:443 https://www.google.com/",
			proxy.Refusal{Host: "www.google.com", Reason: proxy.Disguised}},
		{"the Claude API from a check", "net-claude", jobunit.Check,
			curl + "https://api.anthropic.com/", proxy.Refusal{Host: "api.anthropic.com", Reason: proxy.NotAllowed}},
	}
	t.Run("each", func(t *testing.T) {
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				if out, err := exec.CommandContext(t.Context(), "sh", "-c", tt.script).CombinedOutput(); err != nil {
					t.Errorf("reached nothing from outside the unit either, so it tests nothing: %v\n%s", err, out)
				}
				exit, out, refused := withHosts(t, tt.kind, tt.run, hosts, tt.script)
				if exit == 0 {
					t.Errorf("succeeded inside the unit:\n%s", out)
				}
				if !slices.Equal(refused, []proxy.Refusal{tt.want}) {
					t.Errorf("recorded %v, want %v\n%s", refused, tt.want, out)
				}
			})
		}
	})
}

func TestSystemdNoNetworkWithoutTheProxy(t *testing.T) {
	installed(t)
	online(t)
	const try = `curl -sS -m 15 -o /dev/null https://github.com/ && echo "$0 reached it"`
	const script = `sh -c '` + try + `' with
		unset HTTPS_PROXY HTTP_PROXY NO_PROXY https_proxy http_proxy no_proxy
		sh -c '` + try + `' without
		python3 -c 'import socket; socket.create_connection(("1.1.1.1", 443), 5)' && echo "python reached it"
		cat /proc/net/route /proc/net/dev`
	_, out, refused := withHosts(t, jobunit.Session, "no-proxy", []string{"github.com"}, script)
	contains(t, out, "with reached it", "Could not resolve host", "Network is unreachable")
	if strings.Contains(out, "without reached it") || strings.Contains(out, "python reached it") || strings.Contains(out, "eth0") {
		t.Errorf("a program has a network without the proxy:\n%s", out)
	}
	if len(refused) > 0 {
		t.Errorf("recorded %v", refused)
	}
}

// goProgram returns where Go is, also from inside the job unit.
func goProgram(t *testing.T) string {
	t.Helper()
	program, err := exec.LookPath("go")
	if err != nil {
		program = "/opt/go/bin/go" // where scripts/systemd-tests.sh puts it
	}
	if program, err = filepath.EvalSymlinks(program); err != nil {
		t.Fatal(err)
	}
	return program
}

// Each round of checks has a workspace of its own, as each run here does.
func TestSystemdModulesLastFromOneRoundToTheNext(t *testing.T) {
	installed(t)
	online(t)
	program := goProgram(t)
	// With -x, Go names each address that it gets something from.
	script := `
		cat >go.mod <<-end
			module example.com/round
			go 1.21
			require github.com/inconshreveable/mousetrap v1.1.0
		end
		cat >go.sum <<-end
			github.com/inconshreveable/mousetrap v1.1.0 h1:wN+x4NVGpMsO7ErUn/mUI3vEoE6Jt13X2s0bqwp9tc8=
			github.com/inconshreveable/mousetrap v1.1.0/go.mod h1:vpF70FUmC8bwa3OWnCshd2FqLfsEA9PFc4w1p2J65bw=
		end
		` + program + ` mod download -x`
	hosts := []string{"proxy.golang.org"}
	const download = "# get https://proxy.golang.org/"

	// Another test may have downloaded the module already.
	exit, out, _ := withHosts(t, jobunit.Check, "round-1", hosts, program+" clean -modcache && "+script)
	if exit != 0 || !strings.Contains(out, download) {
		t.Fatalf("the first round got exit code %d, and has to download the module:\n%s", exit, out)
	}
	exit, out, _ = withHosts(t, jobunit.Check, "round-2", hosts, script)
	if exit != 0 || strings.Contains(out, download) {
		t.Errorf("the second round got exit code %d, and has to download nothing:\n%s", exit, out)
	}
}

func TestSystemdToolsUseTheProxy(t *testing.T) {
	installed(t)
	online(t)
	program := goProgram(t)
	const module = "github.com/inconshreveable/mousetrap@v1.1.0"
	tests := []struct {
		run    string
		kind   jobunit.Kind
		hosts  []string
		script string
		want   string
	}{
		{"tool-git", jobunit.Check, []string{"github.com"},
			"git clone -q --depth 1 https://github.com/inconshreveable/mousetrap && ls mousetrap", "go.mod"},
		{"tool-curl", jobunit.Check, []string{"proxy.golang.org"},
			"curl -fsS -m 15 https://proxy.golang.org/github.com/inconshreveable/mousetrap/@v/list", "v1.1.0"},
		{"tool-go", jobunit.Check, []string{"proxy.golang.org", "sum.golang.org"},
			program + " mod download -json " + module, `"Sum": "h1:`},
		{"tool-python", jobunit.Check, []string{"proxy.golang.org"},
			`python3 -c 'import urllib.request as r; print(r.urlopen("https://proxy.golang.org/").status)'`, "200"},
		// Without a token the API answers, and says so.
		{"session-claude", jobunit.Session, nil,
			"curl -sS -m 15 https://api.anthropic.com/v1/models", "authentication_error"},
		{"own-server", jobunit.Session, nil, `
			python3 -m http.server 8080 --bind 127.0.0.1 >/dev/null 2>&1 &
			echo planted > page
			for i in $(seq 100); do curl -fsS http://127.0.0.1:8080/page 2>/dev/null && break; sleep 0.1; done
			curl -fsS http://localhost:8080/page`, "planted\nplanted\n"},
	}
	t.Run("each", func(t *testing.T) {
		for _, tt := range tests {
			t.Run(tt.run, func(t *testing.T) {
				t.Parallel()
				exit, out, refused := withHosts(t, tt.kind, tt.run, tt.hosts, tt.script)
				if exit != 0 || !strings.Contains(out, tt.want) || len(refused) > 0 {
					t.Errorf("exit code %d, refused %v, and %q is wanted in:\n%s", exit, refused, tt.want, out)
				}
			})
		}
	})
}
