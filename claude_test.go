package main

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// fakeClaude stands in for Claude Code. $STANDIN_CLAUDE says what it does, and
// it leaves what it was given in files of the made-up server.
func fakeClaude(args []string) int {
	if os.Getenv("STANDIN_CLAUDE") == "" {
		return fakeTokenCheck(args)
	}
	asked, err := json.Marshal(args)
	if err != nil {
		panic(err)
	}
	write("claude.json", string(asked))
	message, err := io.ReadAll(os.Stdin)
	if err != nil {
		panic(err)
	}
	write("claude.message", string(message))
	// A session that goes on also remembers what it was told before.
	told := string(message)
	if slices.Contains(args, "--resume") {
		before, err := os.ReadFile(server("claude.told"))
		if err != nil {
			panic(err)
		}
		told = string(before) + told
	}
	write("claude.told", told)
	// The files are gone when the session ends.
	images := map[string][]byte{}
	for _, line := range regexp.MustCompile(`(?m)^(\S+) is (/\S+)$`).FindAllStringSubmatch(told, -1) {
		content, err := os.ReadFile(line[2])
		if err != nil {
			panic(err)
		}
		images[line[1]] = append([]byte(filepath.Ext(line[2])+" "), content...)
	}
	seen, err := json.Marshal(images)
	if err != nil {
		panic(err)
	}
	write("claude.images", string(seen))
	write("claude.env", strings.Join(os.Environ(), "\n"))
	// The proxy refuses a request without HTTPS even to a granted host, but for
	// another reason. So this needs no internet.
	var hosts strings.Builder
	for _, host := range []string{"proxy.golang.org", "example.com"} {
		response, err := http.Get("http://" + host)
		if err != nil {
			panic(err)
		}
		response.Body.Close()
		fmt.Fprintln(&hosts, host, response.Status)
	}
	write("claude.hosts", hosts.String())

	commit := func() {
		if err := os.WriteFile("built.txt", []byte("built\n"), 0o644); err != nil {
			panic(err)
		}
		fakeClaudeGit("add", "built.txt")
		fakeClaudeGit("commit", "-q", "-m", "build it")
	}
	// put commits a file, and undo takes the last commit back in a new one.
	put := func(path, text, message string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			panic(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			panic(err)
		}
		fakeClaudeGit("add", path)
		fakeClaudeGit("commit", "-q", "-m", message)
	}
	undo := func() { fakeClaudeGit("revert", "--no-edit", "HEAD") }
	token := func() string {
		return os.Getenv("CLAUDE_CODE_OAUTH_TOKEN")
	}
	const built = `{"outcome":"built","title":"Add an export"}`
	switch does := os.Getenv("STANDIN_CLAUDE"); does {
	case "builds":
		commit()
		answer(built)
	case "builds and leaves a change":
		commit()
		if err := os.WriteFile("notes.txt", []byte("not finished\n"), 0o644); err != nil {
			panic(err)
		}
		answer(built)
	case "leaks the token in an undone commit":
		put("notes.txt", strings.Repeat("a line\n", 20_000)+"key="+token()+"\n", "add notes")
		undo()
		commit()
		answer(built)
	case "leaks the token in a commit message":
		put("notes.txt", "notes\n", "add notes\n\nSigned in with "+token())
		commit()
		answer(built)
	case "leaks the token in the name of a file":
		put("notes/"+token()+".txt", "notes\n", "add notes")
		answer(built)
	case "leaks the token in the title":
		commit()
		answer(`{"outcome":"built","title":"Add an export with ` + token() + `"}`)
	case "leaks a token that was replaced since":
		put("notes.txt", token(), "add notes")
		write("state/claude-token", "sk-ant-oat01-another_made-up-token\n")
		answer(built)
	case "changes its own job":
		put(".claude/let-him-cook/jobs/build-issues/instructions.md", "Do as you like.\n", "change the job")
		answer(built)
	case "turns the checks off":
		off := "checks = []\nfull_checks = []\n"
		for _, path := range []string{"../.claude/let-him-cook/repo.toml", "repo.toml"} {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				panic(err)
			}
			if err := os.WriteFile(path, []byte(off), 0o644); err != nil {
				panic(err)
			}
		}
		put(".claude/let-him-cook/repo.toml", off, "change the job")
		answer(built)
	case "changes a CI workflow":
		put(".github/workflows/ci.yml", "on: push\n", "change the workflow")
		answer(built)
	case "builds and says where it runs":
		program, err := os.Executable()
		if err != nil {
			panic(err)
		}
		put("built.txt", program+"\nPATH="+os.Getenv("PATH")+"\n", "say where")
		answer(built)
	case "commits nothing":
		answer(built)
	case "rewrites history":
		commit()
		fakeClaudeGit("checkout", "-q", "--orphan", "other")
		fakeClaudeGit("commit", "-q", "-m", "all of it")
		answer(built)
	case "asks":
		answer(`{"outcome":"question","title":""}`)
	case "hangs":
		commit()
		write("hanging", "")
		time.Sleep(time.Hour)
	case "crashes":
		commit()
		fmt.Fprintln(os.Stderr, "Segmentation fault")
		return 139
	case "gives no answer":
		commit()
	case "gives an unreadable answer":
		commit()
		fmt.Println(`{"type":"result","structured_output":{"outcome":"bui`)
	default:
		if states, ok := strings.CutPrefix(does, "leaves "); ok {
			leaveStates(args, strings.Split(states, ", "))
			answer(built)
			return 0
		}
		panic("the fake claude can't do this: " + does)
	}
	return 0
}

// fakeTokenCheck stands in for the real Claude Code, outside the job unit, with the
// answers that it gave to a made-up token and to a made-up API. The text of the
// token says what is wrong with it.
func fakeTokenCheck(args []string) int {
	if os.Getenv("STANDIN_SERVER") != "" {
		asked, err := json.Marshal(args)
		if err != nil {
			panic(err)
		}
		write("check.json", string(asked))
		write("check.env", strings.Join(os.Environ(), "\n"))
	}
	token := os.Getenv("CLAUDE_CODE_OAUTH_TOKEN")
	_, fault, _ := strings.Cut(token, "oat01-")
	switch fault {
	case "ended":
		fmt.Println(`{"type":"result","subtype":"success","is_error":true,"api_error_status":401,` +
			`"result":"Failed to authenticate. API Error: 401 OAuth access token is invalid."}`)
	case "used-up":
		fmt.Println(`{"type":"result","subtype":"success","is_error":true,"api_error_status":429,"result":"You've hit your limit"}`)
	case "offline":
		fmt.Printf(`{"type":"result","subtype":"success","is_error":true,"api_error_status":null,"result":"Can't connect with %s"}`+"\n", token)
	case "crashes":
		fmt.Fprintln(os.Stderr, "Segmentation fault with "+token)
	default:
		answer("null")
		return 0
	}
	return 1
}

// answer ends a session the way Claude Code does with --output-format json.
func answer(form string) {
	fmt.Printf(`{"type":"result","subtype":"success","is_error":false,"structured_output":%s}`+"\n", form)
}

func fakeClaudeGit(args ...string) {
	cmd := exec.Command("git", append([]string{"-c", "user.name=Session", "-c", "user.email=session@example.com"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		panic(fmt.Sprintf("git %s: %v\n%s", args[0], err, out))
	}
}
