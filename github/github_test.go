package github

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/limit"
	"github.com/dsrosen6/let-him-cook/run"
)

// Every request goes through call, so what the runner can't send yet, such as a new
// issue, is tried there.
func TestNoRequestCarriesTheToken(t *testing.T) {
	t.Parallel()
	const token = "sk-ant-oat01-made-up_token"
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	check, err := limit.NewCheck(file)
	if err != nil {
		t.Fatal(err)
	}
	var received []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = append(received, r.Method+" "+r.URL.Path)
		w.Write([]byte("{}"))
	}))
	defer server.Close()
	r := Server{API: server.URL}.Repo("owner/repo", check, "", time.Now)
	r.have[false] = signIn{token: "ghs_made-up", ends: time.Now().Add(time.Hour)}

	send := func(method, path string, body any) error {
		return r.call(t.Context(), method, path, body, new(struct{}))
	}
	for name, err := range map[string]error{
		"a comment":            r.Comment(t.Context(), 12, "It is\n"+token+"."),
		"an issue's text":      send(http.MethodPost, "/issues", map[string]string{"title": "Broken", "body": "<b>" + token + "</b>"}),
		"an issue's title":     send(http.MethodPatch, "/issues/12", map[string]string{"title": token}),
		"a pull request's end": send(http.MethodPatch, "/pulls/100", map[string]any{"body": "Closes #12\n\n" + token}),
		"the name of a label":  send(http.MethodDelete, "/issues/12/labels/"+token, nil),
	} {
		if err != (error)(check.Texts(token)) {
			t.Errorf("%s with the token ended with: %v", name, err)
		}
	}
	if _, err := r.OpenPullRequest(t.Context(), run.PullRequest{Title: "Add it", Body: token}); err == nil {
		t.Error("a pull request with the token was opened")
	}
	if len(received) > 0 {
		t.Errorf("GitHub received %q", received)
	}
	if err := r.Comment(t.Context(), 12, "Without it."); err != nil || len(received) != 1 {
		t.Errorf("GitHub received %q, and a comment without the token ended with: %v", received, err)
	}
}
