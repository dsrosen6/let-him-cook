package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/jobunit"
)

// release is a stand-in for a published cook. It is the test program with this written
// after its end, where Linux ignores it.
type release struct {
	Version string `json:"version"`
	Added   string `json:"added"`   // to each job unit
	Unknown string `json:"unknown"` // a setting that it doesn't know
	Open    bool   `json:"open"`    // its test of the job unit fails, on a made-up server
}

const releaseMark = "\nthis is the release "

// thisRelease makes this process the release that its program is, if it is one.
func thisRelease() release {
	file, err := os.Open("/proc/self/exe")
	if err != nil {
		panic(err)
	}
	defer file.Close()
	const most = 1024
	if _, err := file.Seek(-most, io.SeekEnd); err != nil {
		panic(err)
	}
	end, err := io.ReadAll(file)
	if err != nil {
		panic(err)
	}
	_, text, found := bytes.CutLast(end, []byte(releaseMark))
	if !found {
		return release{}
	}
	var r release
	if err := json.Unmarshal(text, &r); err != nil {
		panic(err)
	}
	manifest = fmt.Appendf(nil, `{"version":%q}`, r.Version)
	jobunit.Added = r.Added
	if r.Unknown != "" {
		job.Unknown = []string{r.Unknown}
	}
	return r
}

// build writes the program of a release and returns its checksum.
func (r release) build(t *testing.T, path string) string {
	t.Helper()
	program, err := standInProgram()
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(program)
	if err != nil {
		t.Fatal(err)
	}
	about, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	content = append(append(content, releaseMark...), about...)
	// Whatever runs from the old file goes on with that.
	if err := os.WriteFile(path+".new", content, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// published is a release on the fake GitHub.
type published struct {
	version, program string
}

func (g *fakeGitHub) downloadRelease(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	i := slices.IndexFunc(g.releases, func(p published) bool { return "v"+p.version == r.PathValue("tag") })
	if i < 0 || r.PathValue("name") != "cook-linux-"+runtime.GOARCH {
		respond(w, http.StatusNotFound, "Not Found")
		return
	}
	http.ServeFile(w, r, g.releases[i].program)
}

func (g *fakeGitHub) listReleases(w http.ResponseWriter, _ *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.failing(w, "releases") {
		return
	}
	all := []any{map[string]any{"tag_name": "v99.0.0", "body": "* a draft", "draft": true}}
	for _, p := range slices.Backward(g.releases) {
		all = append(all, map[string]any{"tag_name": "v" + p.version, "draft": false,
			"body": "## What's Changed\r\n* feat: all of " + p.version + " by @a-person"})
	}
	respond(w, http.StatusOK, all)
}

// fakePlugin stands in for claude plugin, with the answers of Claude Code 2.1.358. The
// folder in $STANDIN_PLUGIN has the versions that are installed and newest, and a folder
// for each version. Without it, the plugin isn't installed.
func fakePlugin(args []string) int {
	dir := os.Getenv("STANDIN_PLUGIN")
	read := func(name string) string {
		text, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			panic(err)
		}
		return string(text)
	}
	switch command := strings.Join(args, " "); {
	case command == "list --json" && dir == "":
		fmt.Println(`[{"id":"other@built-in","version":"unknown","scope":"user","enabled":true}]`)
	case command == "list --json":
		version := read("installed")
		fmt.Printf(`[{"id":"other@built-in","version":"unknown","scope":"user","enabled":true},`+
			`{"id":"let-him-cook@dsrosen6","version":%q,"scope":"user","enabled":true,"installPath":%q,"projectEnabled":false}]`+"\n",
			version, filepath.Join(dir, version))
	case command == "update let-him-cook@dsrosen6 --scope user --json":
		if os.Getenv("STANDIN_MARKETPLACE") == "offline" {
			fmt.Println(`{"command":"update","outcome":"failed","message":"Failed to refresh marketplace","failureCode":"network"}`)
			fmt.Fprintln(os.Stderr, "Failed to refresh marketplace")
			return 1
		}
		if err := os.WriteFile(filepath.Join(dir, "installed"), []byte(read("newest")), 0o600); err != nil {
			panic(err)
		}
		fmt.Println(`{"command":"update","outcome":"ok","message":"Restart to apply changes.","updateOutcome":"updated"}`)
	default:
		panic("the fake claude has no plugin command " + command)
	}
	return 0
}

// updatable is a server on which a release of cook is installed.
type updatable struct {
	runnable
	plugin string // the folder of fakePlugin
}

// updatableAt makes the server's cook the release, and the plugin too.
func updatableAt(r runnable, now release) updatable {
	r.t.Helper()
	u := updatable{r, filepath.Join(r.madeUpServer.dir, "plugin")}
	if err := os.Mkdir(u.plugin, 0o755); err != nil {
		r.t.Fatal(err)
	}
	u.env = append(u.env, "STANDIN_PLUGIN="+u.plugin)
	cook := filepath.Join(r.madeUpServer.dir, "bin/cook")
	u.offer(now.Version, now.build(r.t, cook))
	u.updatePlugin()
	return u
}

// offer has the marketplace offer a version of the plugin with a checksum.
func (u updatable) offer(version, sum string) {
	u.t.Helper()
	folder := filepath.Join(u.plugin, version)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		u.t.Fatal(err)
	}
	// As scripts/release.sh writes it.
	sums := fmt.Sprintf("%s  cook-linux-%s\n%s  cook-linux-other\n", sum, runtime.GOARCH, strings.Repeat("0", 64))
	for path, text := range map[string]string{filepath.Join(folder, "checksums.txt"): sums, filepath.Join(u.plugin, "newest"): version} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			u.t.Fatal(err)
		}
	}
}

// updatePlugin does what Claude Code can do by itself at any time.
func (u updatable) updatePlugin() {
	u.t.Helper()
	version, err := os.ReadFile(filepath.Join(u.plugin, "newest"))
	if err == nil {
		err = os.WriteFile(filepath.Join(u.plugin, "installed"), version, 0o600)
	}
	if err != nil {
		u.t.Fatal(err)
	}
}

// publish releases a version, and the marketplace has it.
func (u updatable) publish(r release) {
	u.t.Helper()
	program := filepath.Join(u.plugin, "cook-"+r.Version)
	u.offer(r.Version, r.build(u.t, program))
	u.hub.mu.Lock()
	defer u.hub.mu.Unlock()
	u.hub.releases = append(u.hub.releases, published{r.Version, program})
}
