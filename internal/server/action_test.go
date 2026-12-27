package server

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rosskukulinski/tspages/internal/store"
)

// TestActionScript runs scripts/action.sh (the GitHub Action) against a
// stand-in control plane backed by a real store, without tsnet or auth.
func TestActionScript(t *testing.T) {
	for _, bin := range []string{"bash", "curl", "jq", "tar"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}
	script, _ := filepath.Abs("../../scripts/action.sh")
	st := &store.Store{Root: t.TempDir()}
	srv := New(Config{Store: st, ManagedBy: func(site string) string {
		if site == "managed" {
			return "repo octo/site, branch gh-pages"
		}
		return ""
	}})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/sites", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, []any{}) })
	mux.HandleFunc("POST /api/sites/{name}/deploy", func(w http.ResponseWriter, r *http.Request) {
		if srv.refuseManaged(w, r.PathValue("name"), "deployed") {
			return
		}
		id, err := st.Deploy(r.PathValue("name"), r.Body, metaFromHeaders(r.Header))
		if err != nil {
			writeError(w, 400, err)
			return
		}
		writeJSON(w, 200, deployResponse{Site: r.PathValue("name"), Deployment: id, URL: "https://" + r.PathValue("name") + ".example.ts.net"})
	})
	mux.HandleFunc("DELETE /api/sites/{name}", func(w http.ResponseWriter, r *http.Request) {
		if srv.refuseManaged(w, r.PathValue("name"), "deleted") {
			return
		}
		if err := st.Delete(r.PathValue("name")); err != nil {
			writeError(w, 404, err)
			return
		}
		w.WriteHeader(204)
	})

	// Stand-in GitHub REST API for marking the PR's deployments inactive.
	var (
		ghMu    sync.Mutex
		ghCalls []string
	)
	record := func(call string) { ghMu.Lock(); ghCalls = append(ghCalls, call); ghMu.Unlock() }
	calls := func() string { ghMu.Lock(); defer ghMu.Unlock(); return strings.Join(ghCalls, "\n") }
	mux.HandleFunc("GET /repos/octo/My_Docs.site/deployments", func(w http.ResponseWriter, r *http.Request) {
		record("list " + r.URL.Query().Get("environment") + " " + r.URL.Query().Get("ref") + " " + r.Header.Get("Authorization"))
		writeJSON(w, 200, []map[string]int{{"id": 7}, {"id": 8}})
	})
	mux.HandleFunc("POST /repos/octo/My_Docs.site/deployments/{id}/statuses", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ State string }
		json.NewDecoder(r.Body).Decode(&body)
		record("status " + r.PathValue("id") + " " + body.State + " " + r.Header.Get("Authorization"))
		writeJSON(w, 201, map[string]string{"state": body.State})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	site := t.TempDir()
	os.WriteFile(filepath.Join(site, "index.html"), []byte("hi"), 0o644)
	os.MkdirAll(filepath.Join(site, "assets"), 0o755)
	os.WriteFile(filepath.Join(site, "assets/app.css"), []byte("body{}"), 0o644)

	event := filepath.Join(t.TempDir(), "event.json")
	os.WriteFile(event, []byte(`{"pull_request":{"number":42,"head":{"sha":"abcdef1234567890","ref":"feature/x"}}}`), 0o644)

	exec1 := func(eventName, command, siteInput, path string) (map[string]string, []byte, error) {
		dir := t.TempDir()
		out, summary := filepath.Join(dir, "out"), filepath.Join(dir, "summary")
		cmd := exec.Command("bash", script)
		cmd.Env = append(os.Environ(),
			"INPUT_SERVER="+ts.URL, "INPUT_PATH="+path, "INPUT_SITE="+siteInput, "INPUT_PREVIEW=auto", "INPUT_COMMAND="+command,
			"GITHUB_REPOSITORY=octo/My_Docs.site", "GITHUB_SERVER_URL=https://github.com",
			"GITHUB_SHA=1111111111111111", "GITHUB_REF=refs/heads/main", "GITHUB_RUN_ID=99",
			"GITHUB_EVENT_NAME="+eventName, "GITHUB_EVENT_PATH="+event,
			"GITHUB_OUTPUT="+out, "GITHUB_STEP_SUMMARY="+summary,
			"GITHUB_API_URL="+ts.URL, "INPUT_GITHUB_TOKEN=gh-token", "INPUT_ENVIRONMENT=preview",
		)
		combined, err := cmd.CombinedOutput()
		b, _ := os.ReadFile(out)
		kv := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			k, v, _ := strings.Cut(line, "=")
			kv[k] = v
		}
		return kv, combined, err
	}
	run := func(eventName, command string) map[string]string {
		t.Helper()
		kv, out, err := exec1(eventName, command, "", site)
		if err != nil {
			t.Fatalf("action.sh %s/%s: %v\n%s", eventName, command, err, out)
		}
		return kv
	}

	// A site managed by sites.yaml: deploy and delete fail with the reason.
	// The server refuses before reading the upload, so with a site too big for
	// the socket buffers curl can't send it all; the reason must still show.
	big := t.TempDir()
	os.WriteFile(filepath.Join(big, "index.html"), []byte("hi"), 0o644)
	data := make([]byte, 2<<20) // random, so gzip can't shrink it
	rand.Read(data)
	os.WriteFile(filepath.Join(big, "data.bin"), data, 0o644)
	for _, tc := range []struct{ command, path string }{{"deploy", site}, {"deploy", big}, {"delete", site}} {
		_, out, err := exec1("push", tc.command, "managed", tc.path)
		if err == nil || !strings.Contains(string(out), tc.command+" failed (HTTP 409): ") || !strings.Contains(string(out), "managed by sites.yaml (repo octo/site, branch gh-pages)") {
			t.Fatalf("action.sh %s of a managed site from %s: err=%v\n%s", tc.command, tc.path, err, out)
		}
	}

	// push → production site named after the repo, normalized
	got := run("push", "deploy")
	if got["site"] != "my-docs-site" || got["page_url"] != "https://my-docs-site.example.ts.net" || got["deployment"] == "" {
		t.Fatalf("push outputs = %v", got)
	}
	sites, _ := st.Sites()
	if len(sites) != 1 || sites[0].Meta.Commit != "1111111111111111" || sites[0].Meta.RunURL != "https://github.com/octo/My_Docs.site/actions/runs/99" {
		b, _ := json.Marshal(sites)
		t.Fatalf("sites after push = %s", b)
	}
	cur, _ := st.Current("my-docs-site")
	if _, err := os.Stat(filepath.Join(cur, "assets/app.css")); err != nil {
		t.Fatal("nested file missing from deployment")
	}

	// pull_request → preview site, head commit recorded
	if got := run("pull_request", "deploy"); got["site"] != "my-docs-site-pr-42" {
		t.Fatalf("PR outputs = %v", got)
	}
	sites, _ = st.Sites()
	if len(sites) != 2 || sites[1].Meta.Commit != "abcdef1234567890" || sites[1].Meta.Ref != "feature/x" {
		b, _ := json.Marshal(sites)
		t.Fatalf("sites after PR = %s", b)
	}

	if c := calls(); c != "" {
		t.Fatalf("deploys called the GitHub API: %q", c)
	}

	// PR closed → preview deleted and its deployments marked inactive
	run("pull_request", "delete")
	if sites, _ = st.Sites(); len(sites) != 1 {
		t.Fatalf("preview not deleted: %v", sites)
	}
	want := []string{
		"list preview feature/x Bearer gh-token",
		"status 7 inactive Bearer gh-token",
		"status 8 inactive Bearer gh-token",
	}
	if c := calls(); c != strings.Join(want, "\n") {
		t.Fatalf("GitHub API calls = %q, want %q", c, want)
	}

	// deleting again is a no-op for the site
	run("pull_request", "delete")
	if sites, _ = st.Sites(); len(sites) != 1 {
		t.Fatalf("sites after second delete: %v", sites)
	}

	// tar can't read a file: the action fails and publishes nothing, neither a
	// new site nor a new deployment of a live one. Root reads everything, so it
	// can't exercise this.
	if os.Getuid() != 0 {
		partial := t.TempDir()
		os.WriteFile(filepath.Join(partial, "index.html"), []byte("hi"), 0o644)
		os.WriteFile(filepath.Join(partial, "secret.txt"), []byte("x"), 0o000)
		for _, name := range []string{"partial", "my-docs-site"} {
			kv, out, err := exec1("push", "deploy", name, partial)
			if err == nil || !strings.Contains(string(out), "packing "+partial+" failed") {
				t.Fatalf("action.sh deploy to %s with an unreadable file: err=%v\n%s", name, err, out)
			}
			if kv["deployment"] != "" || kv["page_url"] != "" {
				t.Fatalf("outputs of a failed deploy to %s = %v", name, kv)
			}
		}
		if sites, _ = st.Sites(); len(sites) != 1 || sites[0].Name != "my-docs-site" {
			t.Fatalf("sites after failed deploys: %v", sites)
		}
		if now, _ := st.Current("my-docs-site"); now != cur {
			t.Fatalf("live deployment changed from %s to %s", cur, now)
		}
	}
}
