package main

import (
	"cmp"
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
	if len(args) == 1 && args[0] == "--version" {
		fmt.Println(cmp.Or(os.Getenv("STANDIN_CLAUDE_VERSION"), "2.1.358 (Claude Code)"))
		return 0
	}
	if len(args) > 0 && args[0] == "plugin" {
		return fakePlugin(args[1:])
	}
	if !slices.Contains(args, "--json-schema") && slices.Contains(args, "stream-json") {
		return fakeReading(args)
	}
	if !slices.Contains(args, "--json-schema") {
		return fakeTokenCheck(args)
	}
	if i := slices.Index(args, "--json-schema"); i >= 0 && strings.Contains(args[i+1], `"asked"`) {
		return fakeReviewer(args)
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
	if len(message) == 0 {
		panic("Input must be provided") // as the real one says
	}
	write("claude.message", string(message))
	if log := regexp.MustCompile("is in `(/[^`]*)`").FindStringSubmatch(string(message)); log != nil {
		content, err := os.ReadFile(log[1])
		if err != nil {
			panic(err)
		}
		write("claude.log", string(content))
	}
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
		before, err := os.ReadFile("built.txt") // there is one in a pull request
		if err != nil && !os.IsNotExist(err) {
			panic(err)
		}
		if err := os.WriteFile("built.txt", append(before, "built\n"...), 0o644); err != nil {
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
	// Only a stand-in session has an API of its own.
	kind, does := "real", os.Getenv("STANDIN_CLAUDE")
	if api := os.Getenv("ANTHROPIC_BASE_URL"); api != "" {
		kind, does = "stand-in", cmp.Or(os.Getenv("STANDIN_CLAUDE_STANDIN"), "builds")
		write("stand-in.env", strings.Join(os.Environ(), "\n"))
		write("stand-in.json", string(asked))
		if response, err := http.Head(api); err != nil || response.StatusCode != http.StatusNotFound {
			panic(fmt.Sprint("the stand-in API answered ", response, err))
		}
	}
	appendTo("claude.sessions", kind+"\n")
	if kind == "real" && strings.HasSuffix(os.Getenv("CLAUDE_CODE_OAUTH_TOKEN"), "oat01-ended") {
		return fakeTokenCheck(args) // it ends the same way
	}
	if kind == "real" {
		if text, err := os.ReadFile(server("usage.session")); err == nil {
			fmt.Println(string(text))
		}
	}
	undo := func() { fakeClaudeGit("revert", "--no-edit", "HEAD") }
	token := func() string {
		return os.Getenv("CLAUDE_CODE_OAUTH_TOKEN")
	}
	const (
		rest  = `"decisions":[],"choices":[],"how_to_try":"","missing":[],"skipped":[]}`
		built = `{"outcome":"built","title":"Add an export",` + rest
	)
	// What a session does only the first time is after "at first, ".
	if first, found := strings.CutPrefix(does, "at first, "); found {
		does = "builds"
		if strings.Count(readServer("claude.sessions"), "real") == 1 {
			does = first
		}
	}
	// What each session does, also over several runs, is after "in turn, ".
	if each, found := strings.CutPrefix(does, "in turn, "); found {
		does = strings.Split(each, ", ")[strings.Count(readServer("claude.sessions"), "real")-1]
	}
	// The first of these has "continues" or "merges" in front, and each is for one session or turn.
	if strings.HasPrefix(does, "continues, ") || strings.HasPrefix(does, "merges, ") {
		appendTo("turns", "x")
		does = strings.Split(does, ", ")[len(readServer("turns"))-1]
	}
	// merge finishes the merge that the runner started, with both sides of a conflict in
	// a CI workflow file excepted, where the base branch's stays.
	merge := func(more ...string) {
		files := gitSays("diff", "--name-only", "--diff-filter=U")
		write("merge", fmt.Sprintf("%s\n%s\n%s\n%s", gitSays("rev-parse", "MERGE_HEAD"), gitSays("rev-parse", "origin/main"),
			files, gitSays("log", "--merge", "--format=%s")))
		for _, file := range strings.Fields(files) {
			both := gitSays("show", ":2:"+file) + "\n" + gitSays("show", ":3:"+file) + "\n"
			if strings.HasPrefix(file, ".github") {
				both = gitSays("show", ":3:"+file) + "\n"
			}
			if err := os.WriteFile(file, []byte(both), 0o644); err != nil {
				panic(err)
			}
		}
		if len(more) > 0 {
			fakeClaudeGit(more...)
		}
		fakeClaudeGit("add", "-A")
		fakeClaudeGit("commit", "-q", "--no-edit")
	}
	switch does {
	case "merges alone": // where the server has no answer for it
		merge()
		answer(built)
	case "merges":
		merge()
		answer(readServer("answer"))
	case "merges and does more":
		merge()
		put("more.txt", "more\n", "do more")
		answer(readServer("answer"))
	case "merges and keeps the old workflow":
		merge("checkout", "HEAD", "--", ".github/workflows/ci.yml")
		answer(readServer("answer"))
	case "merges and renumbers":
		merge("mv", "migrations/12_users.sql", "migrations/13_users.sql")
		answer(readServer("answer"))
	case "merges and asks":
		merge()
		answer(`{"outcome":"question","title":"","question":"Which of both?",` + rest)
	case "drops the merge":
		fakeClaudeGit("merge", "--abort")
		put("more.txt", "more\n", "do more")
		answer(readServer("answer"))
	case "builds":
		commit()
		answer(built)
	case "says":
		put("built.txt", "built\n", os.Getenv("STANDIN_MESSAGE"))
		answer(readServer("answer"))
	case "continues":
		put("more.txt", "more\n", "do more")
		answer(readServer("answer"))
	case "continues and undoes it":
		put("more.txt", "more\n", "do more")
		undo()
		answer(readServer("answer"))
	case "continues and asks":
		put("more.txt", "more\n", "do more")
		answer(`{"outcome":"question","title":"","question":"Which list?",` + rest)
	case "fixes":
		put("more.txt", "fixed\n", "fix it")
		// It says nothing again about the comments.
		var form map[string]any
		if err := json.Unmarshal([]byte(readServer("answer")), &form); err != nil {
			panic(err)
		}
		delete(form, "reply")
		delete(form, "settled")
		again, err := json.Marshal(form)
		if err != nil {
			panic(err)
		}
		answer(string(again))
	case "replies":
		answer(readServer("answer"))
	case "replies and leaves a change":
		if err := os.WriteFile("more.txt", []byte("not finished\n"), 0o644); err != nil {
			panic(err)
		}
		answer(readServer("answer"))
	case "builds and names no title":
		commit()
		answer(`{"outcome":"built","title":"","reply":"Done.",` + rest)
	case "replies with the token":
		answer(`{"outcome":"built","title":"","reply":"It is ` + token() + `",` + rest)
	case "builds a merge":
		for _, variable := range []string{"GIT_AUTHOR_DATE", "GIT_COMMITTER_DATE"} {
			if err := os.Setenv(variable, "2026-12-01T10:00:00+02:00"); err != nil {
				panic(err)
			}
		}
		put("a.txt", "a\n", "one side")
		fakeClaudeGit("checkout", "-q", "-b", "other", "HEAD^")
		put("b.txt", "b\n", "the other side")
		fakeClaudeGit("merge", "-q", "--no-edit", "work")
		put("c.txt", "c\n", "after the merge")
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
		answer(`{"outcome":"built","title":"Add an export with ` + token() + `",` + rest)
	case "leaks a token that was replaced since":
		put("notes.txt", token(), "add notes")
		write("state/claude-token", "sk-ant-oat01-another_made-up-token\n")
		answer(built)
	case "commits what becomes the token":
		put("notes.txt", laterToken+"\n", "add notes")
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
		answer(`{"outcome":"question","title":"","question":"Which list?",` + rest)
	case "asks with the token":
		answer(`{"outcome":"question","title":"","question":"Is it ` + token() + `?",` + rest)
	case "asks too much":
		answer(`{"outcome":"question","title":"","question":"` + strings.Repeat("x", 4001) + `",` + rest)
	case "asks and names much":
		if err := os.WriteFile("notes.txt", []byte("not finished\n"), 0o644); err != nil {
			panic(err)
		}
		form, err := json.Marshal("Which of @alice's lists in /workspace/repo/docs/a.md\nand " + server("home") + "/x?\n\n```\n<!-- never closed")
		if err != nil {
			panic(err)
		}
		answer(`{"outcome":"question","title":"","question":` + string(form) + `,` + rest)
	case "asks nothing":
		commit()
		answer(`{"outcome":"question","title":"",` + rest)
	case "fills in another form":
		commit()
		answer(`{"outcome":"built","title":"Add an export"}`)
	case "builds and ends badly":
		commit()
		answer(built)
		return 1
	case "runs out of budget":
		commit()
		// As Claude Code 2.1.358 ends.
		fmt.Println(`{"is_error":true,"subtype":"error_max_budget_usd","errors":["Reached maximum budget ($25)"],"type":"result"}`)
		return 1
	case "hangs":
		commit()
		fmt.Println(`{"type":"assistant","message":"I hang."}`)
		write("hanging", "")
		time.Sleep(time.Hour)
	case "loses the network":
		commit()
		return offline("null", "Connection refused — a firewall or proxy may be blocking it (ECONNREFUSED)")
	case "finds the API down":
		commit()
		return offline("529", "529 Overloaded")
	case "reaches the limit":
		commit()
		return atTheLimit()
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
		if number, ok := strings.CutPrefix(does, "waits for "); ok {
			answer(`{"outcome":"blocked","title":"","blocked_by":` + number + `,` + rest)
			return 0
		}
		if states, ok := strings.CutPrefix(does, "leaves "); ok {
			switch leaveStates(args, strings.Split(states, ", ")) {
			case "asks":
				answer(`{"outcome":"question","title":"","question":"Which list?",` + rest)
				return 0
			case "blocked":
				answer(`{"outcome":"blocked","title":"","blocked_by":5,` + rest)
				return 0
			}
			answer(`{"outcome":"built","title":"Add an export","decisions":[],"choices":["Named it so"],"how_to_try":"","missing":[],"skipped":[],"findings":` +
				replies(string(message)) + `}`)
			return 0
		}
		panic("the fake claude can't do this: " + does)
	}
	return 0
}

// laterToken is no token yet when a session writes it.
const laterToken = "sk-ant-oat01-a-made-up-token-for-later"

// offline ends a session the way Claude Code 2.1.358 did without a network and with a
// made-up API that has a fault.
func offline(status, said string) int {
	fmt.Println(`{"type":"assistant","message":"API Error","error":"server_error","is_api_error_message":true}`)
	fmt.Printf(`{"type":"result","subtype":"success","is_error":true,"api_error_status":%s,"terminal_reason":"api_error","result":"API Error: %s"}`+"\n",
		status, said)
	return 1
}

func appendTo(name, text string) {
	file, err := os.OpenFile(server(name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	defer file.Close()
	if _, err := file.WriteString(text); err != nil {
		panic(err)
	}
}

func readServer(name string) string {
	text, err := os.ReadFile(server(name))
	if err != nil {
		panic(err)
	}
	return string(text)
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

// answer ends a session the way Claude Code does with --output-format stream-json.
func answer(form string) {
	fmt.Println(`{"type":"assistant","message":"I am at work."}`)
	fmt.Printf(`{"type":"result","subtype":"success","is_error":false,"structured_output":%s}`+"\n", form)
}

func fakeClaudeGit(args ...string) {
	cmd := exec.Command("git", append([]string{"-c", "user.name=Session", "-c", "user.email=session@example.com"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		panic(fmt.Sprintf("git %s: %v\n%s", args[0], err, out))
	}
}
