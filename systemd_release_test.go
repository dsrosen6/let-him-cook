//go:build systemd

package main

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json/v2"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/github"
	"github.com/dsrosen6/let-him-cook/jobunit"
)

// The release before is the real download, so it asks github.com and has the real clock.
// Its place is taken by the fake GitHub, behind a proxy that this machine trusts. The
// version after it is this one. scripts/earlier-releases.sh runs this before each release.
func TestSystemdUpdateFromAReleaseAndBack(t *testing.T) {
	folder := os.Getenv("COOK_RELEASE_BEFORE")
	if folder == "" {
		t.Skip("$COOK_RELEASE_BEFORE names no folder with the downloads of a release")
	}
	before, err := os.ReadFile(filepath.Join(folder, "cook-linux-"+runtime.GOARCH))
	if err != nil {
		t.Fatal(err)
	}
	var this struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(manifest, &this); err != nil {
		t.Fatal(err)
	}

	r := newRealScheduled(t, "builds", farAway)
	r.hub.changeApp(func(app *fakeApp) { app.now = time.Now })
	names := []string{"STANDIN_GITHUB=" + github.Public.Git, "HTTPS_PROXY=" + asGitHub(t, r.hub.url)}
	r.env = append(r.env, names...)
	r.systemctl(append([]string{"set-environment"}, names...)...)
	t.Cleanup(func() { r.systemctl("unset-environment", "HTTPS_PROXY") })

	// Everything that the release before installs is its own.
	cook := filepath.Join(r.madeUpServer.dir, "bin/cook")
	if err := os.Remove(cook); err != nil { // a link to this program
		t.Fatal(err)
	}
	if err := os.WriteFile(cook, before, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		units.Lock()
		defer units.Unlock()
		units.installed = false
	})
	i := installation{r.clone, r.hub}
	if out, err := i.install("y\n"); err != nil {
		t.Fatalf("cook install of the release before: %v\n%s", err, out)
	}
	r.must("apply")
	r.mustResume()
	u := updatable{r, filepath.Join(r.madeUpServer.dir, "plugin")}
	u.env = append(u.env, "STANDIN_PLUGIN="+u.plugin)
	old := u.version()
	if old == this.Version {
		t.Fatalf("the release before has version %s, as this one", old)
	}
	u.offer(old, strings.Repeat("0", 64))
	u.updatePlugin()
	oldParts := rootParts(t)
	build := func(issue int, by string) {
		t.Helper()
		u.hub.addIssue(issue, "An issue for version "+by, "")
		u.startTime()
		eventually(t, "version "+by+" opens a pull request", func() bool { return slices.Contains(u.built(), issue) })
		u.quiet()
	}
	build(12, old)

	u.publish(release{Version: this.Version})
	out := u.mustUpdate()
	inOrder(t, out, "Version "+this.Version+" tests the job unit", "cook is version "+this.Version+" now.")
	u.wantVersion(this.Version)
	for _, unit := range jobunit.UnitFiles(os.Getuid()) {
		if text, err := os.ReadFile(filepath.Join(jobunit.UnitFolder, unit.Name)); err != nil || string(text) != unit.Text {
			t.Errorf("%s isn't that of this version (%v):\n%s", unit.Name, err, text)
		}
	}
	contains(t, u.must("status", "12"), "It opened a pull request")
	build(13, this.Version)

	inOrder(t, u.mustUpdate("--undo"), "Version "+old+" tests the job unit", "cook is version "+old+" now.")
	u.wantVersion(old)
	if now, err := os.ReadFile(cook); err != nil || string(now) != string(before) {
		t.Errorf("cook isn't the download of the release before (%v)", err)
	}
	if now := rootParts(t); now != oldParts {
		t.Errorf("the parts that need root aren't those of the release before:\n%s\nwant:\n%s", now, oldParts)
	}
	if state, _ := u.trySystemctl("is-active", targetUnit); state != "active" {
		t.Errorf("the schedule is %s", state)
	}
	contains(t, u.must("status", "13"), "It opened a pull request")
	build(14, old)
}

// rootParts returns the job units and the root rule that are installed.
func rootParts(t *testing.T) string {
	t.Helper()
	script := `cat "$1"/let-him-cook-*@.service "$2"`
	out, err := exec.CommandContext(t.Context(), "sudo", "sh", "-euc", script, "sh", jobunit.UnitFolder, jobunit.RulePath).Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// asGitHub starts a proxy that has the fake GitHub at the names of the real one and
// reaches nothing else. The machine trusts its certificate until the test ends.
func asGitHub(t *testing.T, hub string) (address string) {
	t.Helper()
	hosts := map[string]string{"api.github.com": "/api", "github.com": ""} // as in gitHubAt
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	about := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "let-him-cook tests"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{"api.github.com", "github.com"},
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	certificate, err := x509.CreateCertificate(rand.Reader, about, about, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	const trusted = "/usr/local/share/ca-certificates/let-him-cook-tests.crt"
	text := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate})
	sudo(t, string(text), "install", "-m", "0644", "/dev/stdin", trusted)
	sudo(t, "", "update-ca-certificates")
	t.Cleanup(func() { // where the context of the test has ended
		if out, err := exec.Command("sudo", "sh", "-c", "rm "+trusted+" && update-ca-certificates --fresh").CombinedOutput(); err != nil {
			t.Errorf("removing the certificate: %v\n%s", err, out)
		}
	})

	targets := map[string]*url.URL{}
	for host, path := range hosts {
		if targets[host], err = url.Parse(hub + path); err != nil {
			t.Fatal(err)
		}
	}
	behind := httptest.NewUnstartedServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(targets[r.In.Host])
	}})
	behind.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{certificate}, PrivateKey: key}}}
	behind.StartTLS()
	t.Cleanup(behind.Close)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.Host)
		if _, known := hosts[host]; r.Method != http.MethodConnect || !known {
			http.Error(w, "the tests have only GitHub", http.StatusForbidden)
			return
		}
		to, err := net.Dial("tcp", behind.Listener.Addr().String())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer to.Close()
		from, buffered, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer from.Close()
		if _, err := from.Write([]byte("HTTP/1.1 200 OK\r\n\r\n")); err != nil {
			return
		}
		go func() {
			_, _ = bufio.NewReader(buffered).WriteTo(to)
			to.Close()
		}()
		_, _ = bufio.NewReader(to).WriteTo(from)
	}))
	t.Cleanup(proxy.Close)
	return proxy.URL
}
